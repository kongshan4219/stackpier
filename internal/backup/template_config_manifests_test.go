package backup

import (
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"testing"
	"time"

	"github.com/kongshan4219/stackpier/internal/artifact"
	"github.com/kongshan4219/stackpier/internal/config"
	"github.com/kongshan4219/stackpier/internal/store"
)

func setupTemplateConfigTestEnv(t *testing.T) (*Library, *artifact.Projects, string) {
	t.Helper()
	root := t.TempDir()
	dataDir := filepath.Join(root, "data")
	artifactDir := filepath.Join(root, "artifacts")
	backupDir := filepath.Join(root, "backups")
	for _, dir := range []string{dataDir, artifactDir, backupDir} {
		if err := os.MkdirAll(dir, 0700); err != nil {
			t.Fatal(err)
		}
	}
	dbPath := filepath.Join(dataDir, "stackpier.db")
	db, err := store.Open(t.Context(), dbPath)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })

	cfg := config.Config{
		DataDir:           dataDir,
		DBPath:            dbPath,
		ArtifactDir:       artifactDir,
		WorkloadBackupDir: backupDir,
		BackupLimits:      config.DefaultBackupLimits(),
	}
	templates := artifact.NewProjects(db, cfg.ArtifactDir, 64<<20)
	if err := templates.Start(t.Context()); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(templates.Close)
	lib, err := OpenLibrary(t.Context(), db, cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = lib.Close() })
	lib.SetTemplates(templates)
	return lib, templates, artifactDir
}

func scanDirectTemplateVersion(t *testing.T, templates *artifact.Projects, artifactDir, name string, files map[string]string) (string, int64) {
	t.Helper()
	dir := filepath.Join(artifactDir, name)
	// After initial scan, the template directory is migrated to its UUID path.
	if list, err := templates.List(t.Context()); err == nil {
		for _, p := range list {
			if p.Name == name && p.ID != "" {
				dir = filepath.Join(artifactDir, p.ID)
				break
			}
		}
	}
	if err := os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	// Clean working files (preserve .history).
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		if e.Name() == ".history" {
			continue
		}
		if err := os.RemoveAll(filepath.Join(dir, e.Name())); err != nil {
			t.Fatal(err)
		}
	}
	for rel, content := range files {
		full := filepath.Join(dir, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(full), 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte(content), 0644); err != nil {
			t.Fatal(err)
		}
	}
	op, err := templates.Scan(t.Context(), name)
	if err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(15 * time.Second)
	for time.Now().Before(deadline) {
		s, err := templates.Operation(t.Context(), op)
		if err != nil {
			t.Fatal(err)
		}
		if s.Status == "completed" {
			list, err := templates.List(t.Context())
			if err != nil {
				t.Fatal(err)
			}
			for _, p := range list {
				if p.Name == name && p.Latest != nil {
					return p.ID, *p.Latest
				}
			}
			t.Fatalf("template %q not indexed after scan", name)
		}
		if s.Status == "failed" {
			t.Fatalf("scan failed: %+v", s)
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("scan timed out for %q", name)
	return "", 0
}

func findVersionStatus(t *testing.T, view TemplateBackupConfigView, version int64) TemplateApprovalStatus {
	t.Helper()
	for _, st := range view.Versions {
		if st.TemplateVersion == version {
			return st
		}
	}
	t.Fatalf("version %d not found in %+v", version, view.Versions)
	return TemplateApprovalStatus{}
}

func TestTemplateBackupConfigSkipsSnapshotBodyReads(t *testing.T) {
	lib, templates, artifactDir := setupTemplateConfigTestEnv(t)
	ctx := t.Context()

	// Create 3 historical versions with many files each, then a tiny latest version.
	var versions []int64
	var tmplID string
	for round := 1; round <= 3; round++ {
		files := map[string]string{
			"compose.yaml": fmt.Sprintf("services:\n  app:\n    image: nginx:1.%d\n", round),
			"backup.sh":    fmt.Sprintf("#!/bin/sh\necho v%d > \"$STACKPIER_BACKUP_DIR/out.txt\"\n", round),
		}
		for i := range 80 {
			files[fmt.Sprintf("assets/dir_%02d/file_%03d.dat", i%8, i)] = fmt.Sprintf("payload-round-%d-file-%d", round, i)
		}
		var v int64
		tmplID, v = scanDirectTemplateVersion(t, templates, artifactDir, "heavy-history", files)
		versions = append(versions, v)
	}
	_, latest := scanDirectTemplateVersion(t, templates, artifactDir, "heavy-history", map[string]string{
		"compose.yaml": "services:\n  app:\n    image: nginx:latest\n",
		"backup.sh":    "#!/bin/sh\necho latest > \"$STACKPIER_BACKUP_DIR/out.txt\"\n",
		"restore.sh":   "#!/bin/sh\ncp \"$STACKPIER_BACKUP_DIR/out.txt\" \"$STACKPIER_PROJECT_DIR/out.txt\"\n",
	})
	versions = append(versions, latest)

	if _, err := lib.SaveTemplateBackupConfig(ctx, tmplID, TemplateBackupConfigInput{
		Enabled: true, RunAs: "root", TimeoutSec: 300, MaxBytes: 1 << 20,
	}); err != nil {
		t.Fatal(err)
	}
	prev, err := lib.PreviewTemplateApproval(ctx, tmplID, latest)
	if err != nil {
		t.Fatal(err)
	}
	tok, _ := prev["confirm_token"].(string)
	if _, err := lib.ApproveTemplateVersion(ctx, tmplID, latest, tok); err != nil {
		t.Fatal(err)
	}

	// Make a historical body file unreadable on Linux (non-root) to prove list
	// queries never open snapshot body files.
	if runtime.GOOS == "linux" && os.Geteuid() != 0 {
		histFile := filepath.Join(artifactDir, tmplID, ".history", strconv.FormatInt(versions[0], 10), "assets", "dir_00", "file_000.dat")
		if err := os.Chmod(histFile, 0000); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.Chmod(histFile, 0644) })
	}

	before := templates.ReadStats()
	view, err := lib.TemplateBackupConfig(ctx, tmplID)
	if err != nil {
		t.Fatalf("TemplateBackupConfig failed: %v", err)
	}
	after := templates.ReadStats()

	if got := after.TreeWalks - before.TreeWalks; got != 0 {
		t.Fatalf("expected 0 tree walks during TemplateBackupConfig, got %d", got)
	}
	if got := after.SnapshotBodyReads - before.SnapshotBodyReads; got != 0 {
		t.Fatalf("expected 0 snapshot body file reads during TemplateBackupConfig, got %d", got)
	}
	if got := after.ManifestReads - before.ManifestReads; got != int64(len(versions)) {
		t.Fatalf("expected %d manifest reads, got %d", len(versions), got)
	}

	if len(view.Versions) != len(versions) {
		t.Fatalf("expected %d versions, got %d", len(versions), len(view.Versions))
	}
	// Versions must be returned in descending order.
	if view.Versions[0].TemplateVersion != latest {
		t.Fatalf("expected latest version %d first, got %d", latest, view.Versions[0].TemplateVersion)
	}
	if st := findVersionStatus(t, view, latest); st.Status != "approved" || !st.HasBackupScript || !st.HasRestoreScript {
		t.Fatalf("unexpected latest status: %+v", st)
	}
	if st := findVersionStatus(t, view, versions[0]); st.Status != "required" || !st.HasBackupScript || st.HasRestoreScript {
		t.Fatalf("unexpected historical status: %+v", st)
	}
}

func TestTemplateBackupConfigHandlesMissingDamagedAndMismatchedManifests(t *testing.T) {
	lib, templates, artifactDir := setupTemplateConfigTestEnv(t)
	ctx := t.Context()

	tmplID, v1 := scanDirectTemplateVersion(t, templates, artifactDir, "mixed-manifests", map[string]string{
		"compose.yaml": "services:\n  app:\n    image: alpine:1\n",
	})
	_, v2 := scanDirectTemplateVersion(t, templates, artifactDir, "mixed-manifests", map[string]string{
		"compose.yaml": "services:\n  app:\n    image: alpine:2\n",
		"backup.sh":    "#!/bin/sh\necho v2\n",
	})
	_, v3 := scanDirectTemplateVersion(t, templates, artifactDir, "mixed-manifests", map[string]string{
		"compose.yaml": "services:\n  app:\n    image: alpine:3\n",
		"backup.sh":    "#!/bin/sh\necho v3\n",
	})
	_, v4 := scanDirectTemplateVersion(t, templates, artifactDir, "mixed-manifests", map[string]string{
		"compose.yaml": "services:\n  app:\n    image: alpine:4\n",
		"backup.sh":    "#!/bin/sh\necho v4\n",
	})
	_, v5 := scanDirectTemplateVersion(t, templates, artifactDir, "mixed-manifests", map[string]string{
		"compose.yaml": "services:\n  app:\n    image: alpine:5\n",
		"backup.sh":    "#!/bin/sh\necho v5\n",
		"restore.sh":   "#!/bin/sh\necho restore\n",
	})

	saved, err := lib.SaveTemplateBackupConfig(ctx, tmplID, TemplateBackupConfigInput{
		Enabled: true, RunAs: "root", TimeoutSec: 300, MaxBytes: 1 << 20,
	})
	if err != nil {
		t.Fatal(err)
	}
	prev, err := lib.PreviewTemplateApproval(ctx, tmplID, v5)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := lib.ApproveTemplateVersion(ctx, tmplID, v5, prev["confirm_token"].(string)); err != nil {
		t.Fatal(err)
	}

	// Verify v1 (no backup.sh) -> unavailable/script_missing, v5 -> approved.
	view, err := lib.TemplateBackupConfig(ctx, tmplID)
	if err != nil {
		t.Fatal(err)
	}
	if st := findVersionStatus(t, view, v1); st.Status != "unavailable" || !slices.Contains(st.Reasons, "script_missing") {
		t.Fatalf("expected v1 script_missing, got %+v", st)
	}
	if st := findVersionStatus(t, view, v5); st.Status != "approved" {
		t.Fatalf("expected v5 approved, got %+v", st)
	}

	// Introduce distinct historical manifest faults without breaking v5:
	// - v1: mark state='pruned' in index -> snapshot_unavailable
	// - v2: remove version.json -> manifest_missing
	// - v3: corrupt version.json with invalid JSON -> manifest_damaged
	// - v4: replace version.json with valid JSON whose digest mismatches index -> manifest_digest_mismatch
	if _, err := lib.db.ExecContext(ctx, `UPDATE template_versions SET state='pruned' WHERE template_id=? AND version=?`, tmplID, v1); err != nil {
		t.Fatal(err)
	}
	v2Manifest := filepath.Join(artifactDir, tmplID, ".history", strconv.FormatInt(v2, 10), "version.json")
	if err := os.Remove(v2Manifest); err != nil {
		t.Fatal(err)
	}
	v3Manifest := filepath.Join(artifactDir, tmplID, ".history", strconv.FormatInt(v3, 10), "version.json")
	if err := os.WriteFile(v3Manifest, []byte("{not-json"), 0644); err != nil {
		t.Fatal(err)
	}
	v4Manifest := filepath.Join(artifactDir, tmplID, ".history", strconv.FormatInt(v4, 10), "version.json")
	rawV4, err := os.ReadFile(v4Manifest)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(v4Manifest, append(rawV4, '\n', ' '), 0644); err != nil {
		t.Fatal(err)
	}

	view, err = lib.TemplateBackupConfig(ctx, tmplID)
	if err != nil {
		t.Fatalf("TemplateBackupConfig should not fail on damaged historical manifests: %v", err)
	}
	assertUnavailableReason := func(v int64, want string) {
		t.Helper()
		st := findVersionStatus(t, view, v)
		if st.Status != "unavailable" || !slices.Contains(st.Reasons, want) {
			t.Fatalf("version %d: expected unavailable with %q, got %+v", v, want, st)
		}
	}
	assertUnavailableReason(v1, "snapshot_unavailable")
	assertUnavailableReason(v2, "manifest_missing")
	assertUnavailableReason(v3, "manifest_damaged")
	assertUnavailableReason(v4, "manifest_digest_mismatch")

	// Latest version v5 must remain unaffected and approved.
	if st := findVersionStatus(t, view, v5); st.Status != "approved" {
		t.Fatalf("expected v5 to remain approved, got %+v", st)
	}

	// Security config change makes v5 stale with exact reasons.
	if _, err := lib.SaveTemplateBackupConfig(ctx, tmplID, TemplateBackupConfigInput{
		Revision: saved.Revision, Enabled: true, RunAs: "app", ContainerAccess: true,
		EnvNames: []string{"APP_SECRET"}, TimeoutSec: 300, MaxBytes: 1 << 20,
	}); err != nil {
		t.Fatal(err)
	}
	view, err = lib.TemplateBackupConfig(ctx, tmplID)
	if err != nil {
		t.Fatal(err)
	}
	st5 := findVersionStatus(t, view, v5)
	if st5.Status != "stale" {
		t.Fatalf("expected v5 stale after security config change, got %+v", st5)
	}
	for _, r := range []string{"run_as", "container_access", "env_names"} {
		if !slices.Contains(st5.Reasons, r) {
			t.Fatalf("expected stale reason %q in %+v", r, st5.Reasons)
		}
	}
}

func TestSecurityPathsRejectTamperedSnapshotBodyFiles(t *testing.T) {
	cases := []struct {
		name       string
		tamperFile string
	}{
		{name: "tamper_backup_sh", tamperFile: "backup.sh"},
		{name: "tamper_restore_sh", tamperFile: "restore.sh"},
		{name: "tamper_auxiliary_file", tamperFile: "app.conf"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			lib, templates, artifactDir := setupTemplateConfigTestEnv(t)
			ctx := t.Context()

			tmplID, ver := scanDirectTemplateVersion(t, templates, artifactDir, "tamper-check", map[string]string{
				"backup.sh":  "#!/bin/sh\necho clean > \"$STACKPIER_BACKUP_DIR/data.txt\"\n",
				"restore.sh": "#!/bin/sh\ncp \"$STACKPIER_BACKUP_DIR/data.txt\" \"$STACKPIER_PROJECT_DIR/data.txt\"\n",
				"app.conf":   "safe=true\n",
			})

			if _, err := lib.SaveTemplateBackupConfig(ctx, tmplID, TemplateBackupConfigInput{
				Enabled: true, RunAs: "root", TimeoutSec: 300, MaxBytes: 1 << 20,
			}); err != nil {
				t.Fatal(err)
			}
			prev, err := lib.PreviewTemplateApproval(ctx, tmplID, ver)
			if err != nil {
				t.Fatal(err)
			}
			tok := prev["confirm_token"].(string)
			if _, err := lib.ApproveTemplateVersion(ctx, tmplID, ver, tok); err != nil {
				t.Fatal(err)
			}

			// Tamper the real snapshot body file on disk without changing version.json.
			target := filepath.Join(artifactDir, tmplID, ".history", strconv.FormatInt(ver, 10), tc.tamperFile)
			if err := os.WriteFile(target, []byte("TAMPERED!\n"), 0644); err != nil {
				t.Fatal(err)
			}

			// 1. Chain (used by deploy, backup, restore) MUST reject with error.
			before := templates.ReadStats()
			if _, err := templates.Chain(ctx, tmplID, ver, ver); err == nil {
				t.Fatalf("Chain unexpectedly accepted tampered %s", tc.tamperFile)
			}
			if templates.ReadStats().SnapshotBodyReads <= before.SnapshotBodyReads {
				t.Fatalf("expected Chain to read snapshot body files")
			}

			// 2. CheckTemplateApproval (used by backup/restore/approval execution) MUST NOT return approved.
			st, err := lib.CheckTemplateApproval(ctx, tmplID, ver)
			if err != nil {
				t.Fatal(err)
			}
			if st.Status != "unavailable" || !slices.Contains(st.Reasons, "snapshot_missing") {
				t.Fatalf("CheckTemplateApproval must reject tampered %s, got %+v", tc.tamperFile, st)
			}

			// 3. PreviewTemplateApproval MUST block approval.
			tamperedPrev, err := lib.PreviewTemplateApproval(ctx, tmplID, ver)
			if err != nil {
				t.Fatal(err)
			}
			blockers, _ := tamperedPrev["blockers"].([]map[string]any)
			if len(blockers) == 0 {
				t.Fatalf("PreviewTemplateApproval must block tampered %s, got %+v", tc.tamperFile, tamperedPrev)
			}

			// 4. ApproveTemplateVersion MUST reject.
			if _, err := lib.ApproveTemplateVersion(ctx, tmplID, ver, tok); err == nil {
				t.Fatalf("ApproveTemplateVersion unexpectedly accepted tampered %s", tc.tamperFile)
			}
		})
	}
}
