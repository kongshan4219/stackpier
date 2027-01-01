package backup

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/gofrs/flock"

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
	rows, err := l.db.QueryContext(ctx, `
		SELECT p.id
		FROM backup_plans p
		JOIN backup_rules r ON r.plan_id = p.id
		WHERE p.deleted_at IS NULL
		GROUP BY p.id
		HAVING count(*) > 1
		ORDER BY p.id`)
	if err != nil {
		return nil, plan, err
	}
	defer rows.Close()
	for rows.Next() {
		var pid string
		if err := rows.Scan(&pid); err != nil {
			return nil, plan, err
		}
		plan.MultiRulePlans = append(plan.MultiRulePlans, pid)
	}
	if err := rows.Err(); err != nil {
		return nil, plan, err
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

func (l *Library) hasActiveBackupActivity(ctx context.Context, excludeOpID string) (bool, error) {
	// In-memory reservations, uploads, and active fetch slots.
	l.space.Lock()
	for _, n := range l.reserved {
		if n > 0 {
			l.space.Unlock()
			return true, nil
		}
	}
	l.space.Unlock()
	hasUpload := false
	l.uploads.Range(func(_, _ any) bool {
		hasUpload = true
		return false
	})
	if hasUpload || len(l.fetching) > 0 {
		return true, nil
	}

	var count int
	if err := l.db.QueryRowContext(ctx, `SELECT count(*) FROM backup_batches WHERE status IN ('queued','running','needs_review')`).Scan(&count); err != nil {
		return false, err
	}
	if count > 0 {
		return true, nil
	}
	if err := l.db.QueryRowContext(ctx, `SELECT count(*) FROM backup_claims`).Scan(&count); err != nil {
		return false, err
	}
	if count > 0 {
		return true, nil
	}
	if err := l.db.QueryRowContext(ctx, `SELECT count(*) FROM backup_operations WHERE status IN ('uploading','queued','running') AND id!=?`, excludeOpID).Scan(&count); err != nil {
		return false, err
	}
	if count > 0 {
		return true, nil
	}
	if err := l.db.QueryRowContext(ctx, `SELECT count(*) FROM backup_restores WHERE phase NOT IN ('consumed','abandoned')`).Scan(&count); err != nil {
		return false, err
	}
	return count > 0, nil
}

// PreviewStorageMigration runs non-destructive preflight checks before
// migrating a backup storage root.
func (l *Library) PreviewStorageMigration(ctx context.Context, in StorageMigrationInput) map[string]any {
	scope, _, blockers, _ := l.storageMigrationScope(in)
	if scope == nil {
		scope = map[string]any{"target_role": in.TargetRole, "new_path": in.NewPath}
	}
	if l.migrating.Load() {
		blockers = append(blockers, "storage_migration_in_progress")
	} else if active, err := l.hasActiveBackupActivity(ctx, ""); err != nil {
		blockers = append(blockers, "backup_activity_check_failed")
	} else if active {
		blockers = append(blockers, "backup_active")
	}
	var items []map[string]any
	for _, b := range blockers {
		items = append(items, map[string]any{"code": b})
	}
	return Preview("migrate_storage", scope, items, nil)
}

func fileSHA256Verified(ctx context.Context, p string, buf []byte) (int64, string, error) {
	f, err := os.Open(p)
	if err != nil {
		return 0, "", err
	}
	defer f.Close()
	h := sha256.New()
	n, err := io.CopyBuffer(h, &contextReader{ctx: ctx, r: f}, buf)
	if err != nil {
		return 0, "", err
	}
	return n, hex.EncodeToString(h.Sum(nil)), nil
}

// StartStorageMigration copies all files from the source root into an empty
// target directory with SHA-256 verification and never deletes or overwrites
// existing data. Concurrent backup activity is blocked while migrating, and
// switching config.json + in-memory roots happens only after verification.
func (l *Library) StartStorageMigration(ctx context.Context, in StorageMigrationInput) (string, error) {
	if !l.migrating.CompareAndSwap(false, true) {
		return "", conflictLibrary("storage_migration_in_progress")
	}
	started := false
	defer func() {
		if !started {
			l.migrating.Store(false)
		}
	}()
	if active, err := l.hasActiveBackupActivity(ctx, ""); err != nil {
		return "", err
	} else if active {
		return "", conflictLibrary("backup_active")
	}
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
	opID, err := l.StartOperation(ctx, "migrate_storage", srcRoot.ID, func(ctx context.Context) (string, error) {
		defer l.migrating.Store(false)

		var selfOpID string
		_ = l.db.QueryRowContext(ctx, `SELECT id FROM backup_operations WHERE kind='migrate_storage' AND target_id=? AND status='running' ORDER BY created_at DESC LIMIT 1`, srcRoot.ID).Scan(&selfOpID)
		if active, err := l.hasActiveBackupActivity(ctx, selfOpID); err != nil {
			return "", err
		} else if active {
			return "", conflictLibrary("backup_active")
		}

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
			relSlash := filepath.ToSlash(rel)
			if filepath.Base(rel) == ".lock" || relSlash == ".staging" || strings.HasPrefix(relSlash, ".staging/") {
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

		// Re-check right before switching.
		if active, err := l.hasActiveBackupActivity(ctx, selfOpID); err != nil {
			return "", err
		} else if active {
			return "", conflictLibrary("backup_active")
		}

		// Ensure runtime dirs exist on destination before locking & switching.
		if _, err := makePrivateDir(targetPath, ".staging"); err != nil {
			return "", err
		}
		if in.TargetRole == "primary" {
			if _, err := makePrivateDir(targetPath, "journal"); err != nil {
				return "", err
			}
		}

		// Acquire lock on target before switching.
		newLock := flock.New(filepath.Join(targetPath, ".lock"), flock.SetPermissions(0600))
		ok, lockErr := newLock.TryLock()
		if lockErr != nil || !ok {
			return "", unavailableLibrary("store_unavailable")
		}
		unlockNew := true
		defer func() {
			if unlockNew {
				_ = newLock.Close()
			}
		}()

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
		prevIdentity := srcRoot.Identity
		prevDigest := srcRoot.digest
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

		// Rebind in-memory root and config under l.serial.Lock().
		l.serial.Lock()
		migratedSeq := l.sequence
		oldLock := srcRoot.lock
		srcRoot.lock = newLock
		srcRoot.path = targetPath
		srcRoot.rootIdentity = newID
		srcRoot.digest = libraryDigest(rawID)
		if in.TargetRole == "primary" {
			l.cfg.WorkloadBackupDir = targetPath
		} else {
			l.cfg.BackupIndependentDir = targetPath
			l.cfg.BackupIndependentMountPoint = v.Mount
			l.cfg.BackupIndependentExpectedDevice = v.Device
		}
		l.serial.Unlock()
		unlockNew = false
		if oldLock != nil {
			_ = oldLock.Close()
		}

		// Record rollback metadata on the operation row (source dir is never deleted).
		meta, _ := json.Marshal(map[string]any{
			"target_role":       in.TargetRole,
			"store_id":          srcRoot.ID,
			"previous_path":     prevPath,
			"previous_dev":      prevDev,
			"previous_mount":    prevMnt,
			"previous_identity": prevIdentity,
			"previous_digest":   prevDigest,
			"new_path":          targetPath,
			"migrated_at":       time.Now().UTC().Format(time.RFC3339Nano),
			"migrated_sequence": migratedSeq,
			"rollback_ready":    true,
		})
		_, _ = l.db.ExecContext(context.WithoutCancel(ctx), `UPDATE backup_operations SET metadata_json=? WHERE id=?`, string(meta), selfOpID)
		return targetPath, nil
	})
	if err == nil {
		started = true
	}
	return opID, err
}

// verifyPostMigrationSynced checks that every non-deleted backup object for
// storeID and every regular file under newPath exists in prevPath with matching
// size and SHA-256 before allowing rollback.
func (l *Library) verifyPostMigrationSynced(ctx context.Context, storeID, newPath, prevPath string) error {
	rows, err := l.db.QueryContext(ctx, `SELECT relative_path, digest FROM backup_objects WHERE store_id=? AND status!='deleted'`, storeID)
	if err != nil {
		return err
	}
	type objCheck struct {
		rel    string
		digest string
	}
	var objs []objCheck
	for rows.Next() {
		var c objCheck
		if err := rows.Scan(&c.rel, &c.digest); err != nil {
			rows.Close()
			return err
		}
		objs = append(objs, c)
	}
	rowsErr := rows.Err()
	rows.Close()
	if rowsErr != nil {
		return rowsErr
	}
	for _, o := range objs {
		manifestPath := filepath.Join(prevPath, filepath.FromSlash(o.rel), "manifest.json")
		raw, err := os.ReadFile(manifestPath)
		if err != nil || libraryDigest(raw) != o.digest {
			return conflictLibrary("post_migration_backups_unsynced")
		}
	}

	buf := make([]byte, streamBufSize)
	return filepath.WalkDir(newPath, func(p string, d fs.DirEntry, e error) error {
		if e != nil {
			return e
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		rel, err := filepath.Rel(newPath, p)
		if err != nil || rel == "." {
			return err
		}
		relSlash := filepath.ToSlash(rel)
		if filepath.Base(rel) == ".lock" || relSlash == ".staging" || strings.HasPrefix(relSlash, ".staging/") || relSlash == "store.json" {
			if d.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}
		if d.IsDir() {
			return nil
		}
		if !d.Type().IsRegular() {
			return conflictLibrary("post_migration_backups_unsynced")
		}
		oldFile := filepath.Join(prevPath, rel)
		oldInfo, err := os.Lstat(oldFile)
		if err != nil || !oldInfo.Mode().IsRegular() {
			return conflictLibrary("post_migration_backups_unsynced")
		}
		newInfo, err := d.Info()
		if err != nil || oldInfo.Size() != newInfo.Size() {
			return conflictLibrary("post_migration_backups_unsynced")
		}
		_, newSHA, err := fileSHA256Verified(ctx, p, buf)
		if err != nil {
			return err
		}
		_, oldSHA, err := fileSHA256Verified(ctx, oldFile, buf)
		if err != nil {
			return err
		}
		if newSHA != oldSHA {
			return conflictLibrary("post_migration_backups_unsynced")
		}
		return nil
	})
}

// RollbackStorageMigration reverts backup_stores, config.json, and the
// in-memory root back to the source directory only after confirming there is
// no active backup activity and all post-migration data is synced to the old
// directory.
func (l *Library) RollbackStorageMigration(ctx context.Context, operationID string) error {
	if !l.migrating.CompareAndSwap(false, true) {
		return conflictLibrary("storage_migration_in_progress")
	}
	defer l.migrating.Store(false)

	if active, err := l.hasActiveBackupActivity(ctx, ""); err != nil {
		return err
	} else if active {
		return conflictLibrary("backup_active")
	}

	var raw, kind, status string
	if err := l.db.QueryRowContext(ctx, `SELECT kind,status,metadata_json FROM backup_operations WHERE id=?`, operationID).Scan(&kind, &status, &raw); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return missingLibrary()
		}
		return err
	}
	if kind != "migrate_storage" {
		return invalidLibrary("operation_id")
	}
	if status != "succeeded" {
		return conflictLibrary("rollback_unavailable")
	}
	var meta struct {
		TargetRole       string `json:"target_role"`
		StoreID          string `json:"store_id"`
		PreviousPath     string `json:"previous_path"`
		PreviousDev      string `json:"previous_dev"`
		PreviousMount    string `json:"previous_mount"`
		PreviousIdentity string `json:"previous_identity"`
		PreviousDigest   string `json:"previous_digest"`
		NewPath          string `json:"new_path"`
		RollbackReady    bool   `json:"rollback_ready"`
	}
	if json.Unmarshal([]byte(raw), &meta) != nil || !meta.RollbackReady || meta.PreviousPath == "" || meta.NewPath == "" {
		return conflictLibrary("rollback_unavailable")
	}

	// Verify previous directory identity matches meta.StoreID.
	rawOldID, err := readPrivate(meta.PreviousPath, "store.json", 4096)
	if err != nil {
		return conflictLibrary("rollback_unavailable")
	}
	var oldID rootIdentity
	if json.Unmarshal(rawOldID, &oldID) != nil || oldID.ID != meta.StoreID {
		return conflictLibrary("rollback_unavailable")
	}
	prevDigest := meta.PreviousDigest
	if prevDigest == "" {
		prevDigest = libraryDigest(rawOldID)
	}

	// Verify all post-migration objects and files exist and match in old dir.
	if err := l.verifyPostMigrationSynced(ctx, meta.StoreID, meta.NewPath, meta.PreviousPath); err != nil {
		return err
	}

	// Inspect previous volume & acquire lock before switching back.
	v, err := inspectVolume(meta.PreviousPath)
	if err != nil {
		return unavailableLibrary("store_unavailable")
	}
	prevLock := flock.New(filepath.Join(meta.PreviousPath, ".lock"), flock.SetPermissions(0600))
	ok, lockErr := prevLock.TryLock()
	if lockErr != nil || !ok {
		return unavailableLibrary("store_unavailable")
	}
	unlockPrev := true
	defer func() {
		if unlockPrev {
			_ = prevLock.Close()
		}
	}()

	var srcRoot *libraryRoot
	switch meta.TargetRole {
	case "primary":
		srcRoot = l.primary
	case "independent":
		srcRoot = l.independent
	default:
		return conflictLibrary("rollback_unavailable")
	}

	curPath, curDev, curMnt := "", "", ""
	if srcRoot != nil {
		curPath, curDev, curMnt = srcRoot.path, srcRoot.Device, srcRoot.MountPoint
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
			if curPath != "" {
				_, _ = l.db.ExecContext(context.WithoutCancel(ctx), `UPDATE backup_stores SET root=?,device=?,mount_point=? WHERE id=?`, curPath, curDev, curMnt, meta.StoreID)
			}
			return err
		}
	}

	if srcRoot != nil {
		l.serial.Lock()
		oldLock := srcRoot.lock
		srcRoot.lock = prevLock
		srcRoot.path = meta.PreviousPath
		srcRoot.rootIdentity = oldID
		srcRoot.Device = meta.PreviousDev
		srcRoot.MountPoint = meta.PreviousMount
		if meta.PreviousIdentity != "" {
			srcRoot.Identity = meta.PreviousIdentity
		} else {
			srcRoot.Identity = v.Identity
		}
		srcRoot.digest = prevDigest
		if meta.TargetRole == "primary" {
			l.cfg.WorkloadBackupDir = meta.PreviousPath
		} else {
			l.cfg.BackupIndependentDir = meta.PreviousPath
			l.cfg.BackupIndependentMountPoint = meta.PreviousMount
			l.cfg.BackupIndependentExpectedDevice = meta.PreviousDev
		}
		l.serial.Unlock()
		unlockPrev = false
		if oldLock != nil {
			_ = oldLock.Close()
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

func finalizeVerifiedWrite(dst string, copyErr, syncErr, closeErr error) error {
	if err := errors.Join(copyErr, syncErr, closeErr); err != nil {
		_ = os.Remove(dst)
		return err
	}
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
	if err := finalizeVerifiedWrite(dst, copyErr, syncErr, closeErr); err != nil {
		return err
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
	if err := syncPrivateDir(filepath.Dir(dst)); err != nil {
		_ = os.Remove(dst)
		return err
	}
	return nil
}
