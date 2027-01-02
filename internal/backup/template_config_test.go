package backup

import (
	"bytes"
	"errors"
	"mime/multipart"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/kongshan4219/stackpier/internal/apperr"
	"github.com/kongshan4219/stackpier/internal/artifact"
	"github.com/kongshan4219/stackpier/internal/config"
	"github.com/kongshan4219/stackpier/internal/store"
)

func uploadTemplateFiles(t *testing.T, templates *artifact.Projects, name string, files map[string]string, mode uint32) (string, int64) {
	t.Helper()
	prev, err := templates.PreviewUpload(t.Context(), name)
	if err != nil {
		t.Fatal(err)
	}
	var buf bytes.Buffer
	mw := multipart.NewWriter(&buf)
	manifest := `{"template_name":"` + name + `","upload_token":"` + prev.Token + `","confirm_overwrite":`
	if prev.Confirm {
		manifest += "true"
	} else {
		manifest += "false"
	}
	manifest += `,"entries":[`
	idx := 0
	names := make([]string, 0, len(files))
	for k := range files {
		names = append(names, k)
	}
	slices.Sort(names)
	for i, k := range names {
		if i > 0 {
			manifest += ","
		}
		manifest += `{"path":"` + k + `","type":"file","file_index":` + string(rune('0'+idx)) + `}`
		idx++
	}
	manifest += `]}`
	_ = mw.WriteField("manifest", manifest)
	for i, k := range names {
		part, err := mw.CreateFormFile("file_"+string(rune('0'+i)), k)
		if err != nil {
			t.Fatal(err)
		}
		_, _ = part.Write([]byte(files[k]))
	}
	_ = mw.Close()
	mr := multipart.NewReader(&buf, mw.Boundary())
	item, err := templates.Upload(t.Context(), mr)
	if err != nil {
		t.Fatal(err)
	}
	op, err := templates.Scan(t.Context(), item.Name)
	if err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(8 * time.Second)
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
				if p.Name == name {
					if p.Latest == nil {
						t.Fatalf("template %q scanned without version: op=%+v project=%+v", name, s, p)
					}
					return p.ID, *p.Latest
				}
			}
			t.Fatalf("template %q not found after scan: op=%+v", name, s)
		}
		if s.Status == "failed" {
			t.Fatalf("scan failed: %+v", s)
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("scan timed out for %q", name)
	return "", 0
}

func TestForbiddenEnvNamesBlacklist(t *testing.T) {
	forbidden := []string{
		"STACKPIER_PROJECT_DIR", "stackpier_custom", "LD_PRELOAD", "LD_LIBRARY_PATH",
		"DOCKER_HOST", "COMPOSE_FILE", "PYTHONHOME", "PYTHONPATH", "PERL5LIB", "RUBYOPT",
		"PATH", "HOME", "USER", "LOGNAME", "ENV", "BASH_ENV", "SHELL", "IFS", "CDPATH",
		"TMPDIR", "GCONV_PATH", "SHELLOPTS", "PS4", "NODE_OPTIONS",
	}
	for _, key := range forbidden {
		if !IsForbiddenEnvName(key) {
			t.Errorf("expected %q to be forbidden", key)
		}
	}
	allowed := []string{"MYSQL_PWD", "APP_DB_URL", "PGPASSWORD", "CUSTOM_TOKEN"}
	for _, key := range allowed {
		if IsForbiddenEnvName(key) {
			t.Errorf("expected %q to be allowed", key)
		}
	}
}

func TestSnapshotScriptsAndDigestRejectsUnsafeScripts(t *testing.T) {
	validSHA := strings.Repeat("a", 64)
	cases := []struct {
		name    string
		entries []artifact.Entry
	}{
		{
			name:    "backup_sh_is_directory",
			entries: []artifact.Entry{{Path: "backup.sh", Type: "directory", Mode: 0755}},
		},
		{
			name:    "backup_sh_world_writable",
			entries: []artifact.Entry{{Path: "backup.sh", Type: "file", Mode: 0666, SHA: validSHA}},
		},
		{
			name: "restore_sh_group_other_writable",
			entries: []artifact.Entry{
				{Path: "backup.sh", Type: "file", Mode: 0755, SHA: validSHA},
				{Path: "restore.sh", Type: "file", Mode: 0622, SHA: validSHA},
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, _, _, reason := snapshotScriptsAndDigest(tc.entries)
			if reason != "unsafe_script" {
				t.Fatalf("expected unsafe_script, got %q", reason)
			}
		})
	}
}

func TestTemplateBackupConfigWithoutApproval(t *testing.T) {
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
	defer db.Close()

	cfg := config.Config{
		DataDir:           dataDir,
		DBPath:            dbPath,
		ArtifactDir:       artifactDir,
		WorkloadBackupDir: backupDir,
		BackupLimits:      config.DefaultBackupLimits(),
	}
	templates := artifact.NewProjects(db, cfg.ArtifactDir, 10<<20)
	if err := templates.Start(t.Context()); err != nil {
		t.Fatal(err)
	}
	defer templates.Close()
	lib, err := OpenLibrary(t.Context(), db, cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer lib.Close()
	lib.SetTemplates(templates)

	// 1. Template without backup.sh is detected as script_missing.
	noScriptID, noScriptVer := uploadTemplateFiles(t, templates, "no-script", map[string]string{"app.conf": "ok"}, 0644)
	if _, err := templates.Chain(t.Context(), noScriptID, noScriptVer, noScriptVer); err != nil {
		var appErr *apperr.AppError
		errors.As(err, &appErr)
		t.Fatalf("Chain(noScriptID, %d, %d) failed: %v details=%+v", noScriptVer, noScriptVer, err, appErr.Details)
	}
	st, err := lib.CheckTemplateVersion(t.Context(), noScriptID, noScriptVer)
	if err != nil || st.HasBackupScript || st.Status != "unavailable" || !slices.Contains(st.Reasons, "script_missing") {
		t.Fatalf("expected script_missing, got %+v %v", st, err)
	}

	// 2. Template with backup.sh and optional restore.sh.
	tmplID, v1 := uploadTemplateFiles(t, templates, "with-scripts", map[string]string{
		"backup.sh":  "#!/bin/sh\necho ok > \"$STACKPIER_BACKUP_DIR/data.txt\"\n",
		"restore.sh": "#!/bin/sh\ncp \"$STACKPIER_BACKUP_DIR/data.txt\" \"$STACKPIER_PROJECT_DIR/data.txt\"\n",
		"app.conf":   "v1",
	}, 0644)

	// A valid backup.sh is sufficient without manual configuration.
	st, err = lib.CheckTemplateVersion(t.Context(), tmplID, v1)
	if err != nil || st.Status != "available" || !st.HasBackupScript {
		t.Fatalf("script alone must enable backup: %+v %v", st, err)
	}
	legacy := EffectiveTemplateExecution(TemplateBackupConfig{
		Enabled: false, RunAs: "app", RequiresRunning: true, ContainerAccess: true,
		EnvNames: []string{"MYSQL_PWD"}, TimeoutSec: 500, MaxBytes: 100,
	})
	if !legacy.Enabled || legacy.RunAs != "root" || legacy.RequiresRunning || legacy.ContainerAccess ||
		!slices.Equal(legacy.EnvNames, []string{"MYSQL_PWD"}) || legacy.TimeoutSec != 500 || legacy.MaxBytes != 100 {
		t.Fatalf("legacy execution policy not normalized: %+v", legacy)
	}

	// Reject forbidden env var.
	_, err = lib.SaveTemplateBackupConfig(t.Context(), tmplID, TemplateBackupConfigInput{
		Enabled: true, RunAs: "app", EnvNames: []string{"LD_PRELOAD"},
	})
	var appErr *apperr.AppError
	if !errors.As(err, &appErr) || appErr.Status != 400 {
		t.Fatalf("expected 400 env_forbidden, got %v", err)
	}
	details, _ := appErr.Details.(map[string]any)
	if details["reason"] != "env_forbidden" {
		t.Fatalf("expected env_forbidden, got %+v", details)
	}

	// Reject timeout_sec / max_bytes exceeding global limits.
	if _, err = lib.SaveTemplateBackupConfig(t.Context(), tmplID, TemplateBackupConfigInput{
		Enabled: true, RunAs: "app", TimeoutSec: cfg.BackupLimits.ExportTimeoutSec + 1,
	}); err == nil {
		t.Fatal("accepted timeout_sec above global limit")
	}
	if _, err = lib.SaveTemplateBackupConfig(t.Context(), tmplID, TemplateBackupConfigInput{
		Enabled: true, RunAs: "app", MaxBytes: cfg.BackupLimits.MaxItemBytes + 1,
	}); err == nil {
		t.Fatal("accepted max_bytes above global limit")
	}

	// Save valid config and approve version 1.
	saved, err := lib.SaveTemplateBackupConfig(t.Context(), tmplID, TemplateBackupConfigInput{
		Enabled:         true,
		RunAs:           "app",
		RequiresRunning: true,
		ContainerAccess: false,
		EnvNames:        []string{"MYSQL_PWD"},
		TimeoutSec:      600,
		MaxBytes:        1 << 30,
	})
	if err != nil {
		t.Fatal(err)
	}
	st, err = lib.CheckTemplateVersion(t.Context(), tmplID, v1)
	if err != nil || st.Status != "available" {
		t.Fatalf("expected approved, got %+v %v", st, err)
	}

	// 3. Operational tuning (timeout_sec, max_bytes, requires_running) MUST NOT require re-approval.
	saved, err = lib.SaveTemplateBackupConfig(t.Context(), tmplID, TemplateBackupConfigInput{
		Revision:        saved.Revision,
		Enabled:         true,
		RunAs:           "app",
		RequiresRunning: false,
		ContainerAccess: false,
		EnvNames:        []string{"MYSQL_PWD"},
		TimeoutSec:      900,
		MaxBytes:        2 << 30,
	})
	if err != nil {
		t.Fatal(err)
	}
	st, err = lib.CheckTemplateVersion(t.Context(), tmplID, v1)
	if err != nil || st.Status != "available" {
		t.Fatalf("operational tuning unexpectedly invalidated approval: %+v %v", st, err)
	}

	// Security-sensitive config changes change the execution binding but require no approval.
	beforeDigest := st.SecurityConfigDigest
	saved, err = lib.SaveTemplateBackupConfig(t.Context(), tmplID, TemplateBackupConfigInput{
		Revision:        saved.Revision,
		Enabled:         true,
		RunAs:           "root",
		RequiresRunning: false,
		ContainerAccess: true,
		EnvNames:        []string{"MYSQL_PWD", "EXTRA_VAR"},
		TimeoutSec:      900,
		MaxBytes:        2 << 30,
	})
	if err != nil {
		t.Fatal(err)
	}
	st, err = lib.CheckTemplateVersion(t.Context(), tmplID, v1)
	if err != nil || st.Status != "available" || st.SecurityConfigDigest == beforeDigest {
		t.Fatalf("security change must update binding without approval: %+v %v", st, err)
	}

	// New template version is immediately available.
	_, v2 := uploadTemplateFiles(t, templates, "with-scripts", map[string]string{
		"backup.sh":  "#!/bin/sh\necho v2 > \"$STACKPIER_BACKUP_DIR/data.txt\"\n",
		"restore.sh": "#!/bin/sh\ncp \"$STACKPIER_BACKUP_DIR/data.txt\" \"$STACKPIER_PROJECT_DIR/data.txt\"\n",
		"app.conf":   "v2",
	}, 0644)
	if v2 == v1 {
		t.Fatalf("expected new template version > %d, got %d", v1, v2)
	}
	stV2, err := lib.CheckTemplateVersion(t.Context(), tmplID, v2)
	if err != nil || stV2.Status != "available" {
		t.Fatalf("new template version should be available without approval, got %+v %v", stV2, err)
	}

	// 6. In frozen_legacy mode, config save and approval must return 409 backup_legacy_frozen.
	if _, err = db.Exec(`UPDATE backup_system_state SET mode='frozen_legacy' WHERE id=1`); err != nil {
		t.Fatal(err)
	}
	_, err = lib.SaveTemplateBackupConfig(t.Context(), tmplID, TemplateBackupConfigInput{
		Revision: saved.Revision, Enabled: true, RunAs: "root",
	})
	assertFrozenError(t, err, "SaveTemplateBackupConfig")
	var approvals int
	if err := db.QueryRow("SELECT count(*) FROM backup_template_approvals").Scan(&approvals); err != nil || approvals != 0 {
		t.Fatalf("must not create approval records: count=%d err=%v", approvals, err)
	}
}
