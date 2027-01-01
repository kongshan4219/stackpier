package backup

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"

	"github.com/kongshan4219/stackpier/internal/config"
)

// LegacyConversionPlan classifies existing backup_destinations and plan rules
// so administrators can explicitly upgrade to the single-independent-disk model.
type LegacyConversionPlan struct {
	Mode                 string                     `json:"mode"` // "none" | "auto_single" | "manual_select"
	Destinations         []config.BackupDestination `json:"destinations"`
	MultiRulePlans       []string                   `json:"multi_rule_plans"`
	SuggestedDestination string                     `json:"suggested_destination_id,omitempty"`
	Warnings             []string                   `json:"warnings"`
}

// PreviewLegacyConversion inspects existing config destinations and active
// plans without mutating configuration or deleting historical archives.
func (l *Library) PreviewLegacyConversion(ctx context.Context) (map[string]any, LegacyConversionPlan, error) {
	plan := LegacyConversionPlan{
		Mode:           "none",
		Destinations:   append([]config.BackupDestination{}, l.cfg.BackupDestinations...),
		MultiRulePlans: []string{},
		Warnings:       []string{},
	}
	rows, err := l.db.QueryContext(ctx, "SELECT id FROM backup_plans WHERE deleted_at IS NULL ORDER BY id")
	if err == nil {
		defer rows.Close()
		for rows.Next() {
			var pid string
			if rows.Scan(&pid) == nil {
				var ruleCount int
				_ = l.db.QueryRowContext(ctx, "SELECT count(*) FROM backup_rules WHERE plan_id=?", pid).Scan(&ruleCount)
				if ruleCount > 1 {
					plan.MultiRulePlans = append(plan.MultiRulePlans, pid)
				}
			}
		}
	}
	switch {
	case len(plan.Destinations) == 0:
		plan.Mode = "none"
	case len(plan.Destinations) == 1 && len(plan.MultiRulePlans) == 0:
		plan.Mode = "auto_single"
		plan.SuggestedDestination = plan.Destinations[0].ID
	default:
		plan.Mode = "manual_select"
		plan.Warnings = append(plan.Warnings, "multiple_destinations_or_rules")
	}
	scope := map[string]any{
		"mode":                  plan.Mode,
		"destination_count":     len(plan.Destinations),
		"multi_rule_plan_count": len(plan.MultiRulePlans),
		"suggested":             plan.SuggestedDestination,
	}
	var warnings []map[string]any
	for _, w := range plan.Warnings {
		warnings = append(warnings, map[string]any{"code": w})
	}
	return Preview("legacy_convert", scope, nil, warnings), plan, nil
}

// LegacyConversionInput specifies how to convert legacy backup_destinations.
type LegacyConversionInput struct {
	ConfirmToken          string `json:"confirm_token"`
	SelectedDestinationID string `json:"selected_destination_id,omitempty"`
	SimplifyPlans         bool   `json:"simplify_plans,omitempty"`
}

// LegacyConversionResult summarizes the completed conversion.
type LegacyConversionResult struct {
	StorageMode       string   `json:"storage_mode"` // "single" | "dual"
	IndependentDir    string   `json:"backup_independent_dir,omitempty"`
	ReadOnlyLegacyIDs []string `json:"readonly_legacy_ids"`
	SimplifiedPlans   int      `json:"simplified_plans"`
}

// ExecuteLegacyConversion promotes an optional selected legacy destination to
// backup_independent_dir, marks remaining destinations as legacy_readonly (never
// deleting historical archives), and optionally simplifies multi-rule plans.
func (l *Library) ExecuteLegacyConversion(ctx context.Context, in LegacyConversionInput) (LegacyConversionResult, error) {
	var res LegacyConversionResult
	res.ReadOnlyLegacyIDs = []string{}
	prev, plan, err := l.PreviewLegacyConversion(ctx)
	if err != nil {
		return res, err
	}
	if err = Confirm("legacy_convert", prev["scope"], in.ConfirmToken); err != nil {
		return res, err
	}
	if l.configUpdater == nil {
		return res, unavailableLibrary("config_updater_unavailable")
	}
	var chosen *config.BackupDestination
	if in.SelectedDestinationID != "" {
		for i := range plan.Destinations {
			if plan.Destinations[i].ID == in.SelectedDestinationID {
				d := plan.Destinations[i]
				chosen = &d
				break
			}
		}
		if chosen == nil {
			return res, invalidLibrary("selected_destination_id")
		}
	}
	// Persist config.json change first.
	if err := l.configUpdater(ctx, func(edit *config.EditableSettings) error {
		remaining := make([]config.BackupDestination, 0, len(edit.BackupDestinations))
		for _, d := range edit.BackupDestinations {
			if chosen != nil && d.ID == chosen.ID {
				continue
			}
			remaining = append(remaining, d)
		}
		edit.BackupDestinations = remaining
		if chosen != nil {
			edit.BackupIndependentDir = chosen.Path
			edit.BackupIndependentMountPoint = chosen.MountPoint
			edit.BackupIndependentExpectedDevice = chosen.ExpectedDevice
			edit.BackupIndependentMinFreeBytes = chosen.MinFreeBytes
		}
		return nil
	}); err != nil {
		return res, err
	}

	tx, err := l.db.BeginTx(ctx, nil)
	if err != nil {
		return res, err
	}
	defer tx.Rollback()
	for _, d := range plan.Destinations {
		if chosen != nil && d.ID == chosen.ID {
			if _, err = tx.ExecContext(ctx, `UPDATE backup_stores SET role='independent',destination_id=? WHERE destination_id=?`, IndependentDestinationID, d.ID); err != nil {
				return res, err
			}
			res.StorageMode = "dual"
			res.IndependentDir = d.Path
		} else {
			if _, err = tx.ExecContext(ctx, `UPDATE backup_stores SET role='legacy_readonly' WHERE destination_id=?`, d.ID); err != nil {
				return res, err
			}
			res.ReadOnlyLegacyIDs = append(res.ReadOnlyLegacyIDs, d.ID)
		}
	}
	if res.StorageMode == "" {
		res.StorageMode = "single"
	}
	if in.SimplifyPlans {
		rows, qErr := tx.QueryContext(ctx, `SELECT id,revision,plan_json FROM backup_plans WHERE deleted_at IS NULL`)
		if qErr != nil {
			return res, qErr
		}
		type planRow struct {
			id   string
			rev  int
			data string
		}
		var list []planRow
		for rows.Next() {
			var pr planRow
			if rows.Scan(&pr.id, &pr.rev, &pr.data) == nil {
				list = append(list, pr)
			}
		}
		rows.Close()
		for _, pr := range list {
			var p Plan
			if json.Unmarshal([]byte(pr.data), &p) == nil && len(p.Rules) > 0 {
				p.Rules = []Rule{}
				p.Revision = pr.rev + 1
				raw, mErr := json.Marshal(p)
				if mErr != nil {
					return res, mErr
				}
				if _, err = tx.ExecContext(ctx, `DELETE FROM backup_rules WHERE plan_id=?`, pr.id); err != nil {
					return res, err
				}
				if _, err = tx.ExecContext(ctx, `UPDATE backup_plans SET revision=?,plan_json=? WHERE id=?`, p.Revision, string(raw), pr.id); err != nil {
					return res, err
				}
				res.SimplifiedPlans++
			}
		}
	}
	if err = tx.Commit(); err != nil {
		return res, err
	}
	return res, nil
}

// StorageMigrationInput describes a controlled, non-destructive migration of
// either the primary or independent backup storage directory.
type StorageMigrationInput struct {
	TargetRole  string `json:"target_role"` // "primary" | "independent"
	NewPath     string `json:"new_path"`
	ConfirmToken string `json:"confirm_token,omitempty"`
}

func (l *Library) storageMigrationScope(in StorageMigrationInput) (map[string]any, *libraryRoot, []string, error) {
	var blockers []string
	var srcRoot *libraryRoot
	switch in.TargetRole {
	case "primary":
		srcRoot = l.primary
	case "independent":
		if l.independent == nil {
			return nil, nil, []string{"independent_not_configured"}, unavailableLibrary("independent_store_unavailable")
		}
		srcRoot = l.independent
	default:
		return nil, nil, []string{"invalid_target_role"}, invalidLibrary("target_role")
	}
	newPath := strings.TrimSpace(in.NewPath)
	if !filepath.IsAbs(newPath) {
		blockers = append(blockers, "invalid_path")
	} else {
		cleaned := filepath.Clean(newPath)
		if filepath.Dir(cleaned) == cleaned {
			blockers = append(blockers, "root_forbidden")
		}
		if cleaned == srcRoot.path || strings.HasPrefix(cleaned, srcRoot.path+string(os.PathSeparator)) || strings.HasPrefix(srcRoot.path, cleaned+string(os.PathSeparator)) {
			blockers = append(blockers, "path_overlap")
		}
		if entries, err := os.ReadDir(cleaned); err == nil && len(entries) > 0 {
			blockers = append(blockers, "target_not_empty")
		}
		insp := inspectPathInfo(cleaned)
		if insp.Error != "" {
			blockers = append(blockers, "target_unavailable")
		}
	}
	scope := map[string]any{
		"target_role": in.TargetRole,
		"source_path": srcRoot.path,
		"source_id":   srcRoot.ID,
		"new_path":    filepath.Clean(newPath),
	}
	return scope, srcRoot, blockers, nil
}

// PreviewStorageMigration runs non-destructive preflight checks before
// migrating a backup storage root.
func (l *Library) PreviewStorageMigration(in StorageMigrationInput) map[string]any {
	scope, _, blockers, _ := l.storageMigrationScope(in)
	if scope == nil {
		scope = map[string]any{"target_role": in.TargetRole, "new_path": in.NewPath}
	}
	var items []map[string]any
	for _, b := range blockers {
		items = append(items, map[string]any{"code": b})
	}
	return Preview("migrate_storage", scope, items, nil)
}

// StartStorageMigration copies all files from the source root into an empty
// target directory with SHA-256 verification and never deletes or overwrites
// existing data. Switching config.json to the new path happens only after
// verification succeeds.
func (l *Library) StartStorageMigration(ctx context.Context, in StorageMigrationInput) (string, error) {
	scope, srcRoot, blockers, err := l.storageMigrationScope(in)
	if err != nil {
		return "", err
	}
	if len(blockers) > 0 {
		return "", conflictLibrary(blockers[0])
	}
	if err = Confirm("migrate_storage", scope, in.ConfirmToken); err != nil {
		return "", err
	}
	targetPath := scope["new_path"].(string)
	return l.StartOperation(ctx, "migrate_storage", srcRoot.ID, func(ctx context.Context) (string, error) {
		if err := os.MkdirAll(targetPath, 0o700); err != nil {
			return "", err
		}
		buf := make([]byte, streamBufSize)
		walkErr := filepath.WalkDir(srcRoot.path, func(p string, d fs.DirEntry, e error) error {
			if e != nil {
				return e
			}
			if err := ctx.Err(); err != nil {
				return err
			}
			rel, err := filepath.Rel(srcRoot.path, p)
			if err != nil || rel == "." {
				return err
			}
			if filepath.Base(rel) == ".lock" || strings.HasPrefix(filepath.ToSlash(rel), ".staging/") {
				if d.IsDir() {
					return filepath.SkipDir
				}
				return nil
			}
			dst := filepath.Join(targetPath, rel)
			if d.IsDir() {
				return os.MkdirAll(dst, 0o700)
			}
			if !d.Type().IsRegular() {
				return incompatibleLibrary("unsafe_entry")
			}
			if _, statErr := os.Lstat(dst); statErr == nil {
				return conflictLibrary("target_exists")
			}
			if err := copyFileVerified(ctx, p, dst, buf); err != nil {
				return err
			}
			return nil
		})
		if walkErr != nil {
			return "", walkErr
		}
		// Inspect the destination volume and update its store.json identity
		// (preserving the store UUID) before switching DB & config.json.
		v, vErr := inspectVolume(targetPath)
		if vErr != nil {
			return "", vErr
		}
		newID := srcRoot.rootIdentity
		newID.Device = v.Device
		newID.MountPoint = v.Mount
		newID.Identity = v.Identity
		rawID, mErr := json.Marshal(newID)
		if mErr != nil {
			return "", mErr
		}
		if _, stErr := os.Lstat(filepath.Join(targetPath, "store.json")); stErr == nil {
			if err := replacePrivate(targetPath, "store.json", rawID); err != nil {
				return "", err
			}
		} else if err := writePrivate(targetPath, "store.json", rawID); err != nil {
			return "", err
		}

		prevPath, prevDev, prevMnt := srcRoot.path, srcRoot.Device, srcRoot.MountPoint
		tx, err := l.db.BeginTx(ctx, nil)
		if err != nil {
			return "", err
		}
		defer tx.Rollback()
		if _, err = tx.ExecContext(ctx, `UPDATE backup_stores SET root=?,device=?,mount_point=? WHERE id=?`, targetPath, v.Device, v.Mount, srcRoot.ID); err != nil {
			return "", err
		}
		if err = tx.Commit(); err != nil {
			return "", err
		}

		if l.configUpdater != nil {
			cfgErr := l.configUpdater(ctx, func(edit *config.EditableSettings) error {
				if in.TargetRole == "primary" {
					edit.WorkloadBackupDir = targetPath
				} else {
					edit.BackupIndependentDir = targetPath
					edit.BackupIndependentMountPoint = v.Mount
					edit.BackupIndependentExpectedDevice = v.Device
				}
				return nil
			})
			if cfgErr != nil {
				// Roll back backup_stores immediately; source directory is untouched.
				_, _ = l.db.ExecContext(context.WithoutCancel(ctx), `UPDATE backup_stores SET root=?,device=?,mount_point=? WHERE id=?`, prevPath, prevDev, prevMnt, srcRoot.ID)
				return "", cfgErr
			}
		}

		// Record rollback metadata on the operation row (source dir is never deleted).
		meta, _ := json.Marshal(map[string]any{
			"target_role":    in.TargetRole,
			"store_id":       srcRoot.ID,
			"previous_path":  prevPath,
			"previous_dev":   prevDev,
			"previous_mount": prevMnt,
			"new_path":       targetPath,
			"rollback_ready": true,
		})
		_, _ = l.db.ExecContext(context.WithoutCancel(ctx), `UPDATE backup_operations SET metadata_json=? WHERE kind='migrate_storage' AND target_id=? AND status='running'`, string(meta), srcRoot.ID)
		return targetPath, nil
	})
}

// RollbackStorageMigration reverts backup_stores and config.json back to the
// untouched source directory recorded by StartStorageMigration.
func (l *Library) RollbackStorageMigration(ctx context.Context, operationID string) error {
	var raw, kind string
	if err := l.db.QueryRowContext(ctx, `SELECT kind,metadata_json FROM backup_operations WHERE id=?`, operationID).Scan(&kind, &raw); err != nil {
		return missingLibrary()
	}
	if kind != "migrate_storage" {
		return invalidLibrary("operation_id")
	}
	var meta struct {
		TargetRole    string `json:"target_role"`
		StoreID       string `json:"store_id"`
		PreviousPath  string `json:"previous_path"`
		PreviousDev   string `json:"previous_dev"`
		PreviousMount string `json:"previous_mount"`
		RollbackReady bool   `json:"rollback_ready"`
	}
	if json.Unmarshal([]byte(raw), &meta) != nil || !meta.RollbackReady || meta.PreviousPath == "" {
		return conflictLibrary("rollback_unavailable")
	}
	if _, err := l.db.ExecContext(ctx, `UPDATE backup_stores SET root=?,device=?,mount_point=? WHERE id=?`, meta.PreviousPath, meta.PreviousDev, meta.PreviousMount, meta.StoreID); err != nil {
		return err
	}
	if l.configUpdater != nil {
		if err := l.configUpdater(ctx, func(edit *config.EditableSettings) error {
			if meta.TargetRole == "primary" {
				edit.WorkloadBackupDir = meta.PreviousPath
			} else {
				edit.BackupIndependentDir = meta.PreviousPath
				edit.BackupIndependentMountPoint = meta.PreviousMount
				edit.BackupIndependentExpectedDevice = meta.PreviousDev
			}
			return nil
		}); err != nil {
			return err
		}
	}
	updated, _ := json.Marshal(map[string]any{
		"target_role":    meta.TargetRole,
		"store_id":       meta.StoreID,
		"previous_path":  meta.PreviousPath,
		"rollback_ready": false,
		"rolled_back":    true,
	})
	_, _ = l.db.ExecContext(ctx, `UPDATE backup_operations SET metadata_json=? WHERE id=?`, string(updated), operationID)
	return nil
}

func copyFileVerified(ctx context.Context, src, dst string, buf []byte) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	if err = os.MkdirAll(filepath.Dir(dst), 0o700); err != nil {
		return err
	}
	out, err := os.OpenFile(dst, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	srcHash := sha256.New()
	_, copyErr := io.CopyBuffer(io.MultiWriter(out, srcHash), &contextReader{ctx: ctx, r: in}, buf)
	syncErr := out.Sync()
	closeErr := out.Close()
	if copyErr != nil || syncErr != nil || closeErr != nil {
		_ = os.Remove(dst)
		return copyErr
	}
	want := hex.EncodeToString(srcHash.Sum(nil))
	check, err := os.Open(dst)
	if err != nil {
		return err
	}
	defer check.Close()
	dstHash := sha256.New()
	if _, err = io.CopyBuffer(dstHash, &contextReader{ctx: ctx, r: check}, buf); err != nil {
		_ = os.Remove(dst)
		return err
	}
	if hex.EncodeToString(dstHash.Sum(nil)) != want {
		_ = os.Remove(dst)
		return incompatibleLibrary("copy_checksum_mismatch")
	}
	return nil
}
