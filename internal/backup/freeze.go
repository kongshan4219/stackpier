package backup

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/kongshan4219/stackpier/internal/apperr"
)

const (
	BackupModeV2Active          = "v2_active"
	BackupModeFrozenLegacy      = "frozen_legacy"
	SwitchV2ConfirmPhrase       = "SWITCH_TO_V2"
	ErrReasonBackupLegacyFrozen = "backup_legacy_frozen"
	backupFormatVersionV2       = 2
	backupFormatVersionV1       = 1
)

type SystemStatus struct {
	Mode             string         `json:"mode"`
	SchemaGeneration int            `json:"schema_generation"`
	LegacyDetectedAt string         `json:"legacy_detected_at,omitempty"`
	LegacySummary    map[string]int `json:"legacy_summary,omitempty"`
	SwitchedAt       string         `json:"switched_at,omitempty"`
}

type SwitchV2Input struct {
	ConfirmExported bool   `json:"confirm_exported"`
	ConfirmPhrase   string `json:"confirm_phrase"`
	ConfirmToken    string `json:"confirm_token"`
}

type SwitchV2Result struct {
	Mode                  string         `json:"mode"`
	SwitchedAt            string         `json:"switched_at"`
	ClearedMetadata       map[string]int `json:"cleared_metadata"`
	PreservedArchivePaths []string       `json:"preserved_archive_paths"`
	Notice                string         `json:"notice"`
}

// ReadSystemStatus returns the persisted M7 backup system mode.
func ReadSystemStatus(ctx context.Context, db *sql.DB) (SystemStatus, error) {
	var st SystemStatus
	var summaryRaw string
	err := db.QueryRowContext(ctx, `SELECT mode, schema_generation, legacy_detected_at, legacy_summary_json, switched_at
		FROM backup_system_state WHERE id=1`).Scan(
		&st.Mode, &st.SchemaGeneration, &st.LegacyDetectedAt, &summaryRaw, &st.SwitchedAt,
	)
	if err != nil {
		return st, err
	}
	if summaryRaw != "" && summaryRaw != "{}" {
		_ = json.Unmarshal([]byte(summaryRaw), &st.LegacySummary)
	}
	return st, nil
}

// EnsureActiveV2 blocks all mutating and scheduling backup operations while in
// read-only frozen_legacy mode.
func EnsureActiveV2(ctx context.Context, db *sql.DB) error {
	var mode string
	err := db.QueryRowContext(ctx, `SELECT mode FROM backup_system_state WHERE id=1`).Scan(&mode)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	if mode == BackupModeFrozenLegacy {
		return apperr.New(409, apperr.CodeConflict, "旧版 M7 备份数据已进入只读冻结态，请先导出并显式确认切换到新版备份模型", map[string]any{"reason": ErrReasonBackupLegacyFrozen})
	}
	return nil
}

func (l *Library) ensureActiveV2(ctx context.Context) error {
	if l == nil || l.db == nil {
		return nil
	}
	return EnsureActiveV2(ctx, l.db)
}

func (l *Library) SystemStatus(ctx context.Context) (SystemStatus, error) {
	return ReadSystemStatus(ctx, l.db)
}

func (l *Library) preservedArchivePaths(ctx context.Context) ([]string, error) {
	seen := map[string]bool{}
	var paths []string
	add := func(p string) {
		p = strings.TrimSpace(p)
		if p == "" {
			return
		}
		clean := filepath.Clean(p)
		if !seen[clean] {
			seen[clean] = true
			paths = append(paths, clean)
		}
	}
	add(l.cfg.WorkloadBackupDir)
	for _, d := range l.cfg.BackupDestinations {
		add(d.Path)
	}
	rows, err := l.db.QueryContext(ctx, `SELECT root FROM backup_stores ORDER BY root`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var root string
		if err = rows.Scan(&root); err != nil {
			return nil, err
		}
		add(root)
	}
	if err = rows.Err(); err != nil {
		return nil, err
	}
	slices.Sort(paths)
	return paths, nil
}

var legacyMetadataTables = []string{
	"backup_refs",
	"backup_object_members",
	"backup_objects",
	"backup_import_entries",
	"backup_operations",
	"backup_events",
	"backup_notifications",
	"backup_abandonments",
	"backup_claims",
	"backup_attempts",
	"backup_items",
	"backup_batches",
	"backup_triggers",
	"backup_rules",
	"backup_members",
	"backup_plans",
	"backup_restores",
	"workload_backups",
	"backup_publications",
}

func (l *Library) switchV2Scope(ctx context.Context) (map[string]any, []map[string]any, []string, map[string]int, error) {
	st, err := ReadSystemStatus(ctx, l.db)
	if err != nil {
		return nil, nil, nil, nil, err
	}
	paths, err := l.preservedArchivePaths(ctx)
	if err != nil {
		return nil, nil, nil, nil, err
	}
	counts := map[string]int{}
	for _, table := range legacyMetadataTables {
		var n int
		if err = l.db.QueryRowContext(ctx, "SELECT count(*) FROM "+table).Scan(&n); err != nil {
			return nil, nil, nil, nil, err
		}
		if n > 0 {
			counts[table] = n
		}
	}
	var blockers []map[string]any
	if st.Mode != BackupModeFrozenLegacy {
		blockers = append(blockers, map[string]any{"reason": "not_frozen"})
	}
	var activeOps int
	if err = l.db.QueryRowContext(ctx, `SELECT count(*) FROM backup_operations WHERE status IN ('queued','running')`).Scan(&activeOps); err != nil {
		return nil, nil, nil, nil, err
	}
	if activeOps > 0 {
		blockers = append(blockers, map[string]any{"reason": "backup_in_use"})
	}
	scope := map[string]any{
		"mode":                    st.Mode,
		"legacy_detected_at":      st.LegacyDetectedAt,
		"cleared_metadata":        counts,
		"preserved_archive_paths": paths,
		"store_id":                l.StoreID(),
	}
	return scope, blockers, paths, counts, nil
}

func (l *Library) PreviewSwitchV2(ctx context.Context) (map[string]any, error) {
	l.serial.Lock()
	defer l.serial.Unlock()
	scope, blockers, paths, _, err := l.switchV2Scope(ctx)
	if err != nil {
		return nil, err
	}
	warnings := []map[string]any{
		{
			"reason":  "legacy_archives_preserved",
			"message": fmt.Sprintf("切换仅清理旧版 SQLite 索引元数据，绝不会删除磁盘上已有的旧归档文件；请妥善保管并自行归档以下路径：%s", strings.Join(paths, "、")),
		},
	}
	return Preview("switch_v2", scope, blockers, warnings), nil
}

// SwitchV2 clears legacy M7 index metadata and activates v2_active mode.
// It NEVER deletes legacy archive files on disk.
func (l *Library) SwitchV2(ctx context.Context, in SwitchV2Input) (SwitchV2Result, error) {
	if !in.ConfirmExported {
		return SwitchV2Result{}, apperr.New(400, apperr.CodeValidationError, "请确认已导出所需旧版备份数据", map[string]any{"field": "confirm_exported"})
	}
	if in.ConfirmPhrase != SwitchV2ConfirmPhrase {
		return SwitchV2Result{}, apperr.New(400, apperr.CodeValidationError, "确认短语不匹配", map[string]any{"field": "confirm_phrase"})
	}
	l.serial.Lock()
	defer l.serial.Unlock()
	scope, blockers, paths, counts, err := l.switchV2Scope(ctx)
	if err != nil {
		return SwitchV2Result{}, err
	}
	if len(blockers) > 0 {
		reason, _ := blockers[0]["reason"].(string)
		return SwitchV2Result{}, conflictLibrary(reason)
	}
	if err = Confirm("switch_v2", scope, in.ConfirmToken); err != nil {
		return SwitchV2Result{}, err
	}

	now := time.Now().UTC().Format(time.RFC3339Nano)
	var nextSeq int64
	var nextDigest string
	hasPrimary := l.primary != nil && l.primary.err == nil
	if hasPrimary {
		if _, err = l.primary.check(); err != nil {
			return SwitchV2Result{}, err
		}
		j := journalEntry{
			StoreID:     l.primary.ID,
			Sequence:    l.sequence + 1,
			Previous:    l.head,
			OperationID: uuid.NewString(),
			Stage:       "switched_v2",
			CreatedAt:   now,
		}
		raw, err := json.Marshal(j)
		if err != nil {
			return SwitchV2Result{}, err
		}
		if err = writePrivate(l.primary.path, "journal/"+j.file(), raw); err != nil {
			l.review.Store(true)
			return SwitchV2Result{}, err
		}
		nextSeq = j.Sequence
		nextDigest = libraryDigest(raw)
	}

	tx, err := l.db.BeginTx(ctx, nil)
	if err != nil {
		return SwitchV2Result{}, err
	}
	defer tx.Rollback()

	for _, table := range legacyMetadataTables {
		if _, err = tx.ExecContext(ctx, "DELETE FROM "+table); err != nil {
			return SwitchV2Result{}, err
		}
	}
	if hasPrimary {
		if _, err = tx.ExecContext(ctx, `UPDATE backup_stores SET format_version=?, applied_sequence=?, applied_digest=?, status='ready' WHERE id=?`,
			backupFormatVersionV2, nextSeq, nextDigest, l.primary.ID); err != nil {
			return SwitchV2Result{}, err
		}
	}
	if _, err = tx.ExecContext(ctx, `UPDATE backup_stores SET format_version=?`, backupFormatVersionV2); err != nil {
		return SwitchV2Result{}, err
	}
	if _, err = tx.ExecContext(ctx, `UPDATE backup_system_state SET mode=?, switched_at=? WHERE id=1`, BackupModeV2Active, now); err != nil {
		return SwitchV2Result{}, err
	}
	if err = RecordRequestTx(ctx, tx, "switch_v2", "system"); err != nil {
		return SwitchV2Result{}, err
	}
	if err = tx.Commit(); err != nil {
		return SwitchV2Result{}, err
	}

	// Update store.json format_version to 2 on primary and bound destinations
	// without deleting or altering any archive files on disk.
	for _, r := range l.roots {
		if r == nil || r.err != nil || r.ID == "" {
			continue
		}
		r.FormatVersion = backupFormatVersionV2
		raw, err := json.Marshal(r.rootIdentity)
		if err != nil {
			return SwitchV2Result{}, err
		}
		if err = replacePrivate(r.path, "store.json", raw); err != nil {
			l.review.Store(true)
			return SwitchV2Result{}, err
		}
		r.digest = libraryDigest(raw)
	}
	if hasPrimary {
		l.sequence = nextSeq
		l.head = nextDigest
		l.review.Store(false)
	}

	notice := "已清理旧版索引元数据并切换到新版备份模型；磁盘上已有的旧归档文件未被删除，保留路径：" + strings.Join(paths, "、")
	return SwitchV2Result{
		Mode:                  BackupModeV2Active,
		SwitchedAt:            now,
		ClearedMetadata:       counts,
		PreservedArchivePaths: paths,
		Notice:                notice,
	}, nil
}
