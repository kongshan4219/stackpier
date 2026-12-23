package backup

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/kongshan4219/stackpier/internal/apperr"
	"github.com/kongshan4219/stackpier/internal/artifact"
	"github.com/kongshan4219/stackpier/internal/config"
)

const (
	BackupScriptFile          = "backup.sh"
	RestoreScriptFile         = "restore.sh"
	DefaultTemplateRunAs      = "root"
	DefaultTemplateTimeoutSec = 600
	DefaultTemplateMaxBytes   = int64(1 << 30) // 1 GiB
)

var (
	ownerNamePattern = regexp.MustCompile(`^[a-z_][a-z0-9_-]{0,31}$`)
	envNamePattern   = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)

	forbiddenEnvPrefixes = []string{
		"STACKPIER_",
		"LD_",
		"DOCKER_",
		"COMPOSE_",
		"PYTHON",
		"PERL",
		"RUBY",
	}
	forbiddenEnvNames = []string{
		"PATH",
		"HOME",
		"USER",
		"LOGNAME",
		"ENV",
		"BASH_ENV",
		"SHELL",
		"IFS",
		"CDPATH",
		"TMPDIR",
		"GCONV_PATH",
		"SHELLOPTS",
		"PS4",
		"NODE_OPTIONS",
	}
)

// IsForbiddenEnvName reports whether key matches the high-risk environment
// variable blacklist (case-insensitive for prefixes and reserved names).
func IsForbiddenEnvName(key string) bool {
	upper := strings.ToUpper(key)
	for _, prefix := range forbiddenEnvPrefixes {
		if strings.HasPrefix(upper, prefix) {
			return true
		}
	}
	return slices.Contains(forbiddenEnvNames, upper)
}

func validateEnvNames(names []string) ([]string, error) {
	if names == nil {
		return []string{}, nil
	}
	seen := make(map[string]bool, len(names))
	out := make([]string, 0, len(names))
	for _, raw := range names {
		key := strings.TrimSpace(raw)
		if key == "" || !envNamePattern.MatchString(key) {
			return nil, apperr.New(400, apperr.CodeValidationError, "环境变量名不合法", map[string]any{
				"field":  "env_names",
				"reason": "invalid_env_name",
				"name":   raw,
			})
		}
		if IsForbiddenEnvName(key) {
			return nil, apperr.New(400, apperr.CodeValidationError, "禁止透传高危环境变量", map[string]any{
				"field":  "env_names",
				"reason": "env_forbidden",
				"name":   key,
			})
		}
		if seen[key] {
			return nil, apperr.New(400, apperr.CodeValidationError, "环境变量名重复", map[string]any{
				"field":  "env_names",
				"reason": "duplicate_env_name",
				"name":   key,
			})
		}
		seen[key] = true
		out = append(out, key)
	}
	slices.Sort(out)
	return out, nil
}

type TemplateBackupConfig struct {
	TemplateID      string   `json:"template_id"`
	Revision        int      `json:"revision"`
	Enabled         bool     `json:"enabled"`
	RunAs           string   `json:"run_as"`
	RequiresRunning bool     `json:"requires_running"`
	ContainerAccess bool     `json:"container_access"`
	EnvNames        []string `json:"env_names"`
	TimeoutSec      int      `json:"timeout_sec"`
	MaxBytes        int64    `json:"max_bytes"`
	UpdatedAt       string   `json:"updated_at,omitempty"`
}

type TemplateBackupConfigInput struct {
	Revision        int      `json:"revision"`
	Enabled         bool     `json:"enabled"`
	RunAs           string   `json:"run_as"`
	RequiresRunning bool     `json:"requires_running"`
	ContainerAccess bool     `json:"container_access"`
	EnvNames        []string `json:"env_names"`
	TimeoutSec      int      `json:"timeout_sec"`
	MaxBytes        int64    `json:"max_bytes"`
}

type TemplateApprovalRecord struct {
	TemplateID           string   `json:"template_id"`
	TemplateVersion      int64    `json:"template_version"`
	SecurityConfigDigest string   `json:"security_config_digest"`
	HasBackupScript      bool     `json:"has_backup_script"`
	HasRestoreScript     bool     `json:"has_restore_script"`
	RunAs                string   `json:"run_as"`
	ContainerAccess      bool     `json:"container_access"`
	EnvNames             []string `json:"env_names"`
	ApprovedAt           string   `json:"approved_at"`
}

type TemplateApprovalStatus struct {
	TemplateID           string   `json:"template_id"`
	TemplateVersion      int64    `json:"template_version"`
	Status               string   `json:"status"` // approved | required | stale | unavailable
	HasBackupScript      bool     `json:"has_backup_script"`
	HasRestoreScript     bool     `json:"has_restore_script"`
	SecurityConfigDigest string   `json:"security_config_digest,omitempty"`
	ApprovedDigest       string   `json:"approved_digest,omitempty"`
	ApprovedAt           string   `json:"approved_at,omitempty"`
	Reasons              []string `json:"reasons,omitempty"`
}

type TemplateBackupConfigView struct {
	Config   TemplateBackupConfig     `json:"config"`
	Limits   config.BackupLimits      `json:"limits"`
	Versions []TemplateApprovalStatus `json:"versions"`
}

type securityDigestPayload struct {
	TemplateID      string   `json:"template_id"`
	TemplateVersion int64    `json:"template_version"`
	SnapshotDigest  string   `json:"snapshot_digest"`
	RunAs           string   `json:"run_as"`
	ContainerAccess bool     `json:"container_access"`
	EnvNames        []string `json:"env_names"`
}

// SecurityConfigDigest binds approval strictly to template_id, template_version,
// all snapshot file entries (covering backup.sh, restore.sh, and all template
// files), run_as, container_access, and sorted env_names. Operational tuning
// fields (timeout_sec, max_bytes, requires_running, enabled) are excluded.
func SecurityConfigDigest(templateID string, version int64, snapshotDigest string, cfg TemplateBackupConfig) string {
	env := slices.Clone(cfg.EnvNames)
	if env == nil {
		env = []string{}
	}
	slices.Sort(env)
	payload := securityDigestPayload{
		TemplateID:      templateID,
		TemplateVersion: version,
		SnapshotDigest:  snapshotDigest,
		RunAs:           cfg.RunAs,
		ContainerAccess: cfg.ContainerAccess,
		EnvNames:        env,
	}
	raw, _ := json.Marshal(payload)
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:])
}

func snapshotScriptsAndDigest(entries []artifact.Entry) (hasBackup, hasRestore bool, digest string, reason string) {
	sorted := slices.Clone(entries)
	slices.SortFunc(sorted, func(a, b artifact.Entry) int {
		return strings.Compare(a.Path, b.Path)
	})
	for _, e := range sorted {
		if e.Path == BackupScriptFile {
			if e.Type != "file" || e.SHA == "" || e.Mode&0022 != 0 {
				return false, false, "", "unsafe_script"
			}
			hasBackup = true
		}
		if e.Path == RestoreScriptFile {
			if e.Type != "file" || e.SHA == "" || e.Mode&0022 != 0 {
				return hasBackup, false, "", "unsafe_script"
			}
			hasRestore = true
		}
	}
	raw, _ := json.Marshal(sorted)
	sum := sha256.Sum256(raw)
	return hasBackup, hasRestore, hex.EncodeToString(sum[:]), ""
}

func defaultTemplateBackupConfig(templateID string, limits config.BackupLimits) TemplateBackupConfig {
	timeout := DefaultTemplateTimeoutSec
	if limits.ExportTimeoutSec > 0 && timeout > limits.ExportTimeoutSec {
		timeout = limits.ExportTimeoutSec
	}
	maxBytes := DefaultTemplateMaxBytes
	if limits.MaxItemBytes > 0 && maxBytes > limits.MaxItemBytes {
		maxBytes = limits.MaxItemBytes
	}
	return TemplateBackupConfig{
		TemplateID: templateID,
		RunAs:      DefaultTemplateRunAs,
		EnvNames:   []string{},
		TimeoutSec: timeout,
		MaxBytes:   maxBytes,
	}
}

func LoadTemplateBackupConfig(ctx context.Context, db *sql.DB, templateID string, limits config.BackupLimits) (TemplateBackupConfig, error) {
	cfg := defaultTemplateBackupConfig(templateID, limits)
	var envRaw string
	err := db.QueryRowContext(ctx, `SELECT revision, enabled, run_as, requires_running, container_access, env_names_json, timeout_sec, max_bytes, updated_at
		FROM backup_template_configs WHERE template_id=?`, templateID).Scan(
		&cfg.Revision, &cfg.Enabled, &cfg.RunAs, &cfg.RequiresRunning, &cfg.ContainerAccess,
		&envRaw, &cfg.TimeoutSec, &cfg.MaxBytes, &cfg.UpdatedAt,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return cfg, nil
	}
	if err != nil {
		return cfg, err
	}
	if err = json.Unmarshal([]byte(envRaw), &cfg.EnvNames); err != nil {
		return cfg, err
	}
	if cfg.EnvNames == nil {
		cfg.EnvNames = []string{}
	}
	return cfg, nil
}

func loadTemplateApproval(ctx context.Context, db *sql.DB, templateID string, version int64) (*TemplateApprovalRecord, error) {
	var rec TemplateApprovalRecord
	var cfgRaw string
	err := db.QueryRowContext(ctx, `SELECT template_id, template_version, security_config_digest, has_backup_script, has_restore_script, approved_config_json, approved_at
		FROM backup_template_approvals WHERE template_id=? AND template_version=?`, templateID, version).Scan(
		&rec.TemplateID, &rec.TemplateVersion, &rec.SecurityConfigDigest, &rec.HasBackupScript, &rec.HasRestoreScript, &cfgRaw, &rec.ApprovedAt,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var approved struct {
		RunAs           string   `json:"run_as"`
		ContainerAccess bool     `json:"container_access"`
		EnvNames        []string `json:"env_names"`
	}
	if err = json.Unmarshal([]byte(cfgRaw), &approved); err != nil {
		return nil, err
	}
	rec.RunAs = approved.RunAs
	rec.ContainerAccess = approved.ContainerAccess
	rec.EnvNames = approved.EnvNames
	if rec.EnvNames == nil {
		rec.EnvNames = []string{}
	}
	return &rec, nil
}

func (l *Library) effectiveLimits() config.BackupLimits {
	if l != nil && l.cfg.BackupLimits.MaxEntries > 0 {
		return l.cfg.BackupLimits
	}
	return config.DefaultBackupLimits()
}

func loadTemplateApprovals(ctx context.Context, db *sql.DB, templateID string) (map[int64]*TemplateApprovalRecord, error) {
	rows, err := db.QueryContext(ctx, `SELECT template_id, template_version, security_config_digest, has_backup_script, has_restore_script, approved_config_json, approved_at
		FROM backup_template_approvals WHERE template_id=?`, templateID)
	if err != nil {
		return nil, err
	}
	approvals := make(map[int64]*TemplateApprovalRecord)
	for rows.Next() {
		var rec TemplateApprovalRecord
		var cfgRaw string
		if err = rows.Scan(&rec.TemplateID, &rec.TemplateVersion, &rec.SecurityConfigDigest, &rec.HasBackupScript, &rec.HasRestoreScript, &cfgRaw, &rec.ApprovedAt); err != nil {
			rows.Close()
			return nil, err
		}
		var approved struct {
			RunAs           string   `json:"run_as"`
			ContainerAccess bool     `json:"container_access"`
			EnvNames        []string `json:"env_names"`
		}
		if err = json.Unmarshal([]byte(cfgRaw), &approved); err != nil {
			rows.Close()
			return nil, err
		}
		rec.RunAs = approved.RunAs
		rec.ContainerAccess = approved.ContainerAccess
		rec.EnvNames = approved.EnvNames
		if rec.EnvNames == nil {
			rec.EnvNames = []string{}
		}
		recCopy := rec
		approvals[rec.TemplateVersion] = &recCopy
	}
	rows.Close()
	if err = rows.Err(); err != nil {
		return nil, err
	}
	return approvals, nil
}

func evaluateTemplateApproval(templateID string, version int64, entries []artifact.Entry, cfg TemplateBackupConfig, rec *TemplateApprovalRecord) TemplateApprovalStatus {
	st := TemplateApprovalStatus{TemplateID: templateID, TemplateVersion: version, Status: "unavailable"}
	hasBackup, hasRestore, snapDigest, scriptErr := snapshotScriptsAndDigest(entries)
	st.HasBackupScript = hasBackup
	st.HasRestoreScript = hasRestore
	if scriptErr != "" {
		st.Reasons = []string{scriptErr}
		return st
	}
	if !hasBackup {
		st.Reasons = []string{"script_missing"}
		return st
	}
	st.SecurityConfigDigest = SecurityConfigDigest(templateID, version, snapDigest, cfg)
	if !cfg.Enabled {
		st.Status = "required"
		st.Reasons = []string{"config_disabled"}
		return st
	}
	if rec == nil {
		st.Status = "required"
		st.Reasons = []string{"approval_required"}
		return st
	}
	st.ApprovedDigest = rec.SecurityConfigDigest
	st.ApprovedAt = rec.ApprovedAt
	if rec.SecurityConfigDigest == st.SecurityConfigDigest {
		st.Status = "approved"
		return st
	}
	st.Status = "stale"
	var reasons []string
	if rec.RunAs != cfg.RunAs {
		reasons = append(reasons, "run_as")
	}
	if rec.ContainerAccess != cfg.ContainerAccess {
		reasons = append(reasons, "container_access")
	}
	if !slices.Equal(rec.EnvNames, cfg.EnvNames) {
		reasons = append(reasons, "env_names")
	}
	if len(reasons) == 0 {
		reasons = append(reasons, "template_version")
	}
	st.Reasons = reasons
	return st
}

func (l *Library) CheckTemplateApproval(ctx context.Context, templateID string, version int64) (TemplateApprovalStatus, error) {
	st := TemplateApprovalStatus{TemplateID: templateID, TemplateVersion: version, Status: "unavailable"}
	if !libraryUUID(templateID) || version < 1 {
		st.Reasons = []string{"snapshot_missing"}
		return st, nil
	}
	if l.templates == nil {
		st.Reasons = []string{"snapshot_missing"}
		return st, nil
	}
	chain, err := l.templates.Chain(ctx, templateID, version, version)
	if err != nil || len(chain) == 0 {
		st.Reasons = []string{"snapshot_missing"}
		return st, nil
	}
	snap := chain[len(chain)-1]
	cfg, err := LoadTemplateBackupConfig(ctx, l.db, templateID, l.effectiveLimits())
	if err != nil {
		return st, err
	}
	rec, err := loadTemplateApproval(ctx, l.db, templateID, version)
	if err != nil {
		return st, err
	}
	return evaluateTemplateApproval(templateID, version, snap.Entries, cfg, rec), nil
}

func (l *Library) TemplateBackupConfig(ctx context.Context, templateID string) (TemplateBackupConfigView, error) {
	if !libraryUUID(templateID) {
		return TemplateBackupConfigView{}, invalidLibrary("template_id")
	}
	var exists bool
	if err := l.db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM project_templates WHERE template_id=?)`, templateID).Scan(&exists); err != nil {
		return TemplateBackupConfigView{}, err
	}
	if !exists {
		return TemplateBackupConfigView{}, missingLibrary()
	}
	limits := l.effectiveLimits()
	cfg, err := LoadTemplateBackupConfig(ctx, l.db, templateID, limits)
	if err != nil {
		return TemplateBackupConfigView{}, err
	}
	approvals, err := loadTemplateApprovals(ctx, l.db, templateID)
	if err != nil {
		return TemplateBackupConfigView{}, err
	}
	if l.templates == nil {
		rows, err := l.db.QueryContext(ctx, `SELECT version FROM template_versions WHERE template_id=? ORDER BY version DESC`, templateID)
		if err != nil {
			return TemplateBackupConfigView{}, err
		}
		var statuses []TemplateApprovalStatus
		for rows.Next() {
			var v int64
			if err = rows.Scan(&v); err != nil {
				rows.Close()
				return TemplateBackupConfigView{}, err
			}
			statuses = append(statuses, TemplateApprovalStatus{
				TemplateID:      templateID,
				TemplateVersion: v,
				Status:          "unavailable",
				Reasons:         []string{"snapshot_missing"},
			})
		}
		rows.Close()
		if err = rows.Err(); err != nil {
			return TemplateBackupConfigView{}, err
		}
		if statuses == nil {
			statuses = []TemplateApprovalStatus{}
		}
		return TemplateBackupConfigView{Config: cfg, Limits: limits, Versions: statuses}, nil
	}
	manifests, err := l.templates.RegisteredManifests(ctx, templateID)
	if err != nil {
		return TemplateBackupConfigView{}, err
	}
	statuses := make([]TemplateApprovalStatus, 0, len(manifests))
	for _, m := range manifests {
		if m.Reason != "" || m.Manifest == nil {
			reason := m.Reason
			if reason == "" {
				reason = "snapshot_missing"
			}
			statuses = append(statuses, TemplateApprovalStatus{
				TemplateID:      templateID,
				TemplateVersion: m.Version,
				Status:          "unavailable",
				Reasons:         []string{reason},
			})
			continue
		}
		statuses = append(statuses, evaluateTemplateApproval(templateID, m.Version, m.Manifest.Entries, cfg, approvals[m.Version]))
	}
	return TemplateBackupConfigView{Config: cfg, Limits: limits, Versions: statuses}, nil
}

func (l *Library) SaveTemplateBackupConfig(ctx context.Context, templateID string, in TemplateBackupConfigInput) (TemplateBackupConfig, error) {
	if err := l.ensureActiveV2(ctx); err != nil {
		return TemplateBackupConfig{}, err
	}
	if !libraryUUID(templateID) {
		return TemplateBackupConfig{}, invalidLibrary("template_id")
	}
	runAs := strings.TrimSpace(in.RunAs)
	if runAs == "" {
		runAs = DefaultTemplateRunAs
	}
	if !ownerNamePattern.MatchString(runAs) {
		return TemplateBackupConfig{}, invalidLibrary("run_as")
	}
	envNames, err := validateEnvNames(in.EnvNames)
	if err != nil {
		return TemplateBackupConfig{}, err
	}
	limits := l.effectiveLimits()
	timeoutSec := in.TimeoutSec
	if timeoutSec == 0 {
		timeoutSec = DefaultTemplateTimeoutSec
	}
	if timeoutSec < 1 || (limits.ExportTimeoutSec > 0 && timeoutSec > limits.ExportTimeoutSec) {
		return TemplateBackupConfig{}, apperr.New(400, apperr.CodeValidationError, "备份超时超出管理机全局上限", map[string]any{"field": "timeout_sec", "max": limits.ExportTimeoutSec})
	}
	maxBytes := in.MaxBytes
	if maxBytes == 0 {
		maxBytes = DefaultTemplateMaxBytes
	}
	if maxBytes < 1 || (limits.MaxItemBytes > 0 && maxBytes > limits.MaxItemBytes) {
		return TemplateBackupConfig{}, apperr.New(400, apperr.CodeValidationError, "备份体积上限超出管理机全局上限", map[string]any{"field": "max_bytes", "max": limits.MaxItemBytes})
	}
	var exists bool
	if err = l.db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM project_templates WHERE template_id=?)`, templateID).Scan(&exists); err != nil {
		return TemplateBackupConfig{}, err
	}
	if !exists {
		return TemplateBackupConfig{}, missingLibrary()
	}
	envJSON, _ := json.Marshal(envNames)
	now := time.Now().UTC().Format(time.RFC3339Nano)
	tx, err := l.db.BeginTx(ctx, nil)
	if err != nil {
		return TemplateBackupConfig{}, err
	}
	defer tx.Rollback()

	var currentRev int
	err = tx.QueryRowContext(ctx, `SELECT revision FROM backup_template_configs WHERE template_id=?`, templateID).Scan(&currentRev)
	if errors.Is(err, sql.ErrNoRows) {
		if in.Revision != 0 {
			return TemplateBackupConfig{}, libraryRevision(0)
		}
		_, err = tx.ExecContext(ctx, `INSERT INTO backup_template_configs(template_id,revision,enabled,run_as,requires_running,container_access,env_names_json,timeout_sec,max_bytes,updated_at)
			VALUES(?,1,?,?,?,?,?,?,?,?)`, templateID, in.Enabled, runAs, in.RequiresRunning, in.ContainerAccess, string(envJSON), timeoutSec, maxBytes, now)
		currentRev = 1
	} else if err == nil {
		if in.Revision != currentRev {
			return TemplateBackupConfig{}, libraryRevision(currentRev)
		}
		currentRev++
		_, err = tx.ExecContext(ctx, `UPDATE backup_template_configs SET revision=?,enabled=?,run_as=?,requires_running=?,container_access=?,env_names_json=?,timeout_sec=?,max_bytes=?,updated_at=?
			WHERE template_id=? AND revision=?`, currentRev, in.Enabled, runAs, in.RequiresRunning, in.ContainerAccess, string(envJSON), timeoutSec, maxBytes, now, templateID, in.Revision)
	}
	if err != nil {
		return TemplateBackupConfig{}, err
	}
	if err = RecordRequestTx(ctx, tx, "template_backup_config", templateID); err != nil {
		return TemplateBackupConfig{}, err
	}
	if err = tx.Commit(); err != nil {
		return TemplateBackupConfig{}, err
	}
	return TemplateBackupConfig{
		TemplateID:      templateID,
		Revision:        currentRev,
		Enabled:         in.Enabled,
		RunAs:           runAs,
		RequiresRunning: in.RequiresRunning,
		ContainerAccess: in.ContainerAccess,
		EnvNames:        envNames,
		TimeoutSec:      timeoutSec,
		MaxBytes:        maxBytes,
		UpdatedAt:       now,
	}, nil
}

func (l *Library) templateApprovalScope(ctx context.Context, templateID string, version int64) (map[string]any, TemplateBackupConfig, TemplateApprovalStatus, []map[string]any, error) {
	if !libraryUUID(templateID) || version < 1 {
		return nil, TemplateBackupConfig{}, TemplateApprovalStatus{}, nil, invalidLibrary("template_id")
	}
	cfg, err := LoadTemplateBackupConfig(ctx, l.db, templateID, l.effectiveLimits())
	if err != nil {
		return nil, cfg, TemplateApprovalStatus{}, nil, err
	}
	st, err := l.CheckTemplateApproval(ctx, templateID, version)
	if err != nil {
		return nil, cfg, st, nil, err
	}
	var blockers []map[string]any
	if !st.HasBackupScript {
		reason := "script_missing"
		if len(st.Reasons) > 0 {
			reason = st.Reasons[0]
		}
		blockers = append(blockers, map[string]any{"reason": reason})
	}
	if !cfg.Enabled {
		blockers = append(blockers, map[string]any{"reason": "config_disabled"})
	}
	scope := map[string]any{
		"template_id":            templateID,
		"template_version":       version,
		"security_config_digest": st.SecurityConfigDigest,
		"has_backup_script":      st.HasBackupScript,
		"has_restore_script":     st.HasRestoreScript,
		"run_as":                 cfg.RunAs,
		"container_access":       cfg.ContainerAccess,
		"env_names":              cfg.EnvNames,
		"config_revision":        cfg.Revision,
		"previous_digest":        st.ApprovedDigest,
		"stale_reasons":          st.Reasons,
	}
	return scope, cfg, st, blockers, nil
}

func (l *Library) PreviewTemplateApproval(ctx context.Context, templateID string, version int64) (map[string]any, error) {
	scope, _, _, blockers, err := l.templateApprovalScope(ctx, templateID, version)
	if err != nil {
		return nil, err
	}
	return Preview("approve_template_backup", scope, blockers, plainWarnings(false)), nil
}

func (l *Library) ApproveTemplateVersion(ctx context.Context, templateID string, version int64, token string) (TemplateApprovalRecord, error) {
	if err := l.ensureActiveV2(ctx); err != nil {
		return TemplateApprovalRecord{}, err
	}
	scope, cfg, st, blockers, err := l.templateApprovalScope(ctx, templateID, version)
	if err != nil {
		return TemplateApprovalRecord{}, err
	}
	if len(blockers) > 0 {
		reason, _ := blockers[0]["reason"].(string)
		if reason == "script_missing" || reason == "unsafe_script" {
			return TemplateApprovalRecord{}, incompatibleLibrary(reason)
		}
		return TemplateApprovalRecord{}, conflictLibrary(reason)
	}
	if err = Confirm("approve_template_backup", scope, token); err != nil {
		return TemplateApprovalRecord{}, err
	}
	if l.StoreID() != "" {
		if err = l.cfg.MarkBackupUsed(l.StoreID()); err != nil {
			return TemplateApprovalRecord{}, unavailableLibrary("store_unavailable")
		}
	}
	approvedCfg, _ := json.Marshal(map[string]any{
		"run_as":           cfg.RunAs,
		"container_access": cfg.ContainerAccess,
		"env_names":        cfg.EnvNames,
	})
	now := time.Now().UTC().Format(time.RFC3339Nano)
	tx, err := l.db.BeginTx(ctx, nil)
	if err != nil {
		return TemplateApprovalRecord{}, err
	}
	defer tx.Rollback()
	if _, err = tx.ExecContext(ctx, `INSERT INTO backup_template_approvals(template_id,template_version,security_config_digest,has_backup_script,has_restore_script,approved_config_json,approved_at)
		VALUES(?,?,?,?,?,?,?)
		ON CONFLICT(template_id,template_version) DO UPDATE SET
		 security_config_digest=excluded.security_config_digest,
		 has_backup_script=excluded.has_backup_script,
		 has_restore_script=excluded.has_restore_script,
		 approved_config_json=excluded.approved_config_json,
		 approved_at=excluded.approved_at`,
		templateID, version, st.SecurityConfigDigest, st.HasBackupScript, st.HasRestoreScript, string(approvedCfg), now); err != nil {
		return TemplateApprovalRecord{}, err
	}
	if err = RecordRequestTx(ctx, tx, "template_backup_approval", templateID); err != nil {
		return TemplateApprovalRecord{}, err
	}
	if err = tx.Commit(); err != nil {
		return TemplateApprovalRecord{}, err
	}
	return TemplateApprovalRecord{
		TemplateID:           templateID,
		TemplateVersion:      version,
		SecurityConfigDigest: st.SecurityConfigDigest,
		HasBackupScript:      st.HasBackupScript,
		HasRestoreScript:     st.HasRestoreScript,
		RunAs:                cfg.RunAs,
		ContainerAccess:      cfg.ContainerAccess,
		EnvNames:             cfg.EnvNames,
		ApprovedAt:           now,
	}, nil
}
