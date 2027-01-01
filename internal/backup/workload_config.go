package backup

import (
	"context"
	"database/sql"
	"errors"
	"time"

	"github.com/kongshan4219/stackpier/internal/apperr"
	"github.com/kongshan4219/stackpier/internal/config"
)

// MaxWorkloadBackupBytes caps explicit per-workload backup size overrides at
// 64 TiB so very large workloads (e.g. 200+ GiB SeaweedFS) are supported while
// guarding against integer overflows.
const MaxWorkloadBackupBytes int64 = 64 << 40

// WorkloadBackupConfig holds per-workload backup settings persisted in
// workload_backup_configs. Zero values inherit template/global defaults.
type WorkloadBackupConfig struct {
	WorkloadID        string `json:"workload_id"`
	Revision          int    `json:"revision"`
	Compression       string `json:"compression"` // "gzip" (default) | "none"
	CacheEnabled      bool   `json:"cache_enabled"`
	MaxBytes          int64  `json:"max_bytes"`           // 0 = inherit template/global default
	ExportTimeoutSec  int    `json:"export_timeout_sec"`  // 0 = inherit template/global default
	ArchiveTimeoutSec int    `json:"archive_timeout_sec"` // 0 = inherit global default
	UpdatedAt         string `json:"updated_at,omitempty"`
}

// WorkloadBackupConfigInput is the write payload for updating workload backup config.
type WorkloadBackupConfigInput struct {
	Revision          int    `json:"revision"`
	Compression       string `json:"compression"`
	CacheEnabled      bool   `json:"cache_enabled"`
	MaxBytes          int64  `json:"max_bytes"`
	ExportTimeoutSec  int    `json:"export_timeout_sec"`
	ArchiveTimeoutSec int    `json:"archive_timeout_sec"`
}

// EffectiveWorkloadBackupConfig holds resolved runtime limits after applying
// workload overrides on top of template and global defaults.
type EffectiveWorkloadBackupConfig struct {
	Compression       string `json:"compression"`
	CacheEnabled      bool   `json:"cache_enabled"`
	MaxBytes          int64  `json:"max_bytes"`
	ExportTimeoutSec  int    `json:"export_timeout_sec"`
	ArchiveTimeoutSec int    `json:"archive_timeout_sec"`
}

// LoadWorkloadBackupConfig returns the persisted per-workload backup settings,
// or defaults (compression=gzip, cache_enabled=false, overrides=0) if unset.
func LoadWorkloadBackupConfig(ctx context.Context, db *sql.DB, workloadID string) (WorkloadBackupConfig, error) {
	cfg := WorkloadBackupConfig{
		WorkloadID:  workloadID,
		Revision:    1,
		Compression: "gzip",
	}
	var cacheInt int
	err := db.QueryRowContext(ctx, `SELECT revision,compression,cache_enabled,max_bytes,export_timeout_sec,archive_timeout_sec,updated_at FROM workload_backup_configs WHERE workload_id=?`, workloadID).
		Scan(&cfg.Revision, &cfg.Compression, &cacheInt, &cfg.MaxBytes, &cfg.ExportTimeoutSec, &cfg.ArchiveTimeoutSec, &cfg.UpdatedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return cfg, nil
	}
	if err != nil {
		return cfg, err
	}
	cfg.CacheEnabled = cacheInt != 0
	return cfg, nil
}

// SaveWorkloadBackupConfig validates and saves per-workload backup settings
// with optimistic revision checking.
func SaveWorkloadBackupConfig(ctx context.Context, db *sql.DB, workloadID string, in WorkloadBackupConfigInput) (WorkloadBackupConfig, error) {
	if workloadID == "" {
		return WorkloadBackupConfig{}, invalidLibrary("workload_id")
	}
	comp, err := normalizeCompression(in.Compression)
	if err != nil {
		return WorkloadBackupConfig{}, err
	}
	if in.MaxBytes < 0 || in.MaxBytes > MaxWorkloadBackupBytes {
		return WorkloadBackupConfig{}, invalidLibrary("max_bytes")
	}
	if in.ExportTimeoutSec < 0 || int64(in.ExportTimeoutSec) > 9223372036 {
		return WorkloadBackupConfig{}, invalidLibrary("export_timeout_sec")
	}
	if in.ArchiveTimeoutSec < 0 || int64(in.ArchiveTimeoutSec) > 9223372036 {
		return WorkloadBackupConfig{}, invalidLibrary("archive_timeout_sec")
	}
	now := time.Now().UTC().Format(time.RFC3339)
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return WorkloadBackupConfig{}, err
	}
	defer tx.Rollback()
	var exists bool
	if err := tx.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM workloads WHERE id=?)", workloadID).Scan(&exists); err != nil {
		return WorkloadBackupConfig{}, err
	}
	if !exists {
		return WorkloadBackupConfig{}, missingLibrary()
	}
	var currentRev int
	err = tx.QueryRowContext(ctx, "SELECT revision FROM workload_backup_configs WHERE workload_id=?", workloadID).Scan(&currentRev)
	cacheInt := 0
	if in.CacheEnabled {
		cacheInt = 1
	}
	nextRev := 1
	if errors.Is(err, sql.ErrNoRows) {
		if in.Revision != 0 && in.Revision != 1 {
			return WorkloadBackupConfig{}, apperr.New(409, apperr.CodeConflict, "工作负载备份配置修订已变更", map[string]any{"reason": "revision_changed"})
		}
		nextRev = 2
		_, err = tx.ExecContext(ctx, `INSERT INTO workload_backup_configs(workload_id,revision,compression,cache_enabled,max_bytes,export_timeout_sec,archive_timeout_sec,updated_at) VALUES(?,?,?,?,?,?,?,?)`,
			workloadID, nextRev, comp, cacheInt, in.MaxBytes, in.ExportTimeoutSec, in.ArchiveTimeoutSec, now)
	} else if err == nil {
		if in.Revision != currentRev {
			return WorkloadBackupConfig{}, apperr.New(409, apperr.CodeConflict, "工作负载备份配置修订已变更", map[string]any{"reason": "revision_changed"})
		}
		nextRev = currentRev + 1
		_, err = tx.ExecContext(ctx, `UPDATE workload_backup_configs SET revision=?,compression=?,cache_enabled=?,max_bytes=?,export_timeout_sec=?,archive_timeout_sec=?,updated_at=? WHERE workload_id=? AND revision=?`,
			nextRev, comp, cacheInt, in.MaxBytes, in.ExportTimeoutSec, in.ArchiveTimeoutSec, now, workloadID, currentRev)
	}
	if err != nil {
		return WorkloadBackupConfig{}, err
	}
	if err := tx.Commit(); err != nil {
		return WorkloadBackupConfig{}, err
	}
	return WorkloadBackupConfig{
		WorkloadID:        workloadID,
		Revision:          nextRev,
		Compression:       comp,
		CacheEnabled:      in.CacheEnabled,
		MaxBytes:          in.MaxBytes,
		ExportTimeoutSec:  in.ExportTimeoutSec,
		ArchiveTimeoutSec: in.ArchiveTimeoutSec,
		UpdatedAt:         now,
	}, nil
}

// ResolveEffectiveWorkloadBackupConfig combines workload overrides with
// template defaults and global host limits.
func ResolveEffectiveWorkloadBackupConfig(wl WorkloadBackupConfig, tpl TemplateBackupConfig, limits config.BackupLimits) EffectiveWorkloadBackupConfig {
	eff := EffectiveWorkloadBackupConfig{
		Compression:       wl.Compression,
		CacheEnabled:      wl.CacheEnabled,
		MaxBytes:          tpl.MaxBytes,
		ExportTimeoutSec:  tpl.TimeoutSec,
		ArchiveTimeoutSec: limits.ArchiveTimeoutSec,
	}
	if eff.Compression == "" {
		eff.Compression = "gzip"
	}
	if limits.MaxItemBytes > 0 && eff.MaxBytes > limits.MaxItemBytes {
		eff.MaxBytes = limits.MaxItemBytes
	}
	if wl.MaxBytes > 0 {
		eff.MaxBytes = wl.MaxBytes
	}
	if limits.ExportTimeoutSec > 0 && eff.ExportTimeoutSec > limits.ExportTimeoutSec {
		eff.ExportTimeoutSec = limits.ExportTimeoutSec
	}
	if wl.ExportTimeoutSec > 0 {
		eff.ExportTimeoutSec = wl.ExportTimeoutSec
	}
	if eff.ArchiveTimeoutSec <= 0 {
		eff.ArchiveTimeoutSec = config.DefaultBackupLimits().ArchiveTimeoutSec
	}
	if wl.ArchiveTimeoutSec > 0 {
		eff.ArchiveTimeoutSec = wl.ArchiveTimeoutSec
	}
	return eff
}
