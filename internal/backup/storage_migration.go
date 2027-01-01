package backup

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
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
		return targetPath, nil
	})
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
