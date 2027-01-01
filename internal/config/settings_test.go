package config_test

import (
	"errors"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/kongshan4219/stackpier/internal/config"
)

func TestLoadSnapshotAndBuildUpdatedConfig(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.json")
	running, created, err := config.LoadOrCreate(path)
	if err != nil || !created {
		t.Fatalf("LoadOrCreate: created=%v err=%v", created, err)
	}

	snap, err := config.LoadSnapshot(path)
	if err != nil {
		t.Fatalf("LoadSnapshot: %v", err)
	}
	if len(snap.Revision) != 32 {
		t.Fatalf("revision len = %d, want 32", len(snap.Revision))
	}
	if snap.Raw.DataDir != config.DefaultDataDir || snap.Raw.DBPath != config.DefaultDBPath {
		t.Fatalf("raw paths not preserved: data=%q db=%q", snap.Raw.DataDir, snap.Raw.DBPath)
	}

	edit := snap.Editable()
	edit.ListenAddr = "127.0.0.1:9090"
	edit.MonitorDefaultIntervalSec = 60
	edit.MonitorRetentionDays = 14
	edit.ProbeTimeoutSec = 15
	edit.DeployTimeoutSec = 2400
	edit.ComposeWaitTimeoutSec = 180
	edit.TaskMaxConcurrency = 6
	edit.TaskOutputMaxBytes = 1024 * 1024
	edit.MaxArtifactSizeBytes = 2 << 30
	edit.BackupLimits.FetchConcurrency = 3
	edit.BackupLimits.ArchiveTimeoutSec = 5400
	edit.BackupIndependentDir = filepath.Join(t.TempDir(), "indep")
	edit.BackupIndependentMinFreeBytes = 256 << 20
	destPath := filepath.Join(t.TempDir(), "mirror")
	edit.BackupDestinations = []config.BackupDestination{{
		ID:           "local-mirror",
		Kind:         "directory",
		Path:         destPath,
		MinFreeBytes: 512 << 20,
	}}
	edit.BackupWebhooks = []config.BackupWebhook{{
		ID:           "ops-hook",
		URL:          "https://hooks.example.com/stackpier",
		AllowedCIDRs: []string{"198.51.100.0/24"},
	}}

	updated, encoded, err := config.BuildUpdatedConfig(snap, edit, dir, true)
	if err != nil {
		t.Fatalf("BuildUpdatedConfig: %v", err)
	}
	if updated.Raw.DataDir != snap.Raw.DataDir || updated.Raw.DBPath != snap.Raw.DBPath || updated.Raw.MasterKey != snap.Raw.MasterKey {
		t.Fatalf("immutable fields modified")
	}
	if updated.Revision == snap.Revision {
		t.Fatalf("revision did not change")
	}

	if err := config.ReplaceConfigAtomic(path, encoded); err != nil {
		t.Fatalf("ReplaceConfigAtomic: %v", err)
	}
	reloaded, _, err := config.LoadOrCreate(path)
	if err != nil {
		t.Fatalf("LoadOrCreate after replace: %v", err)
	}
	if reloaded.ListenAddr != "127.0.0.1:9090" || reloaded.MonitorRetentionDays != 14 || len(reloaded.BackupWebhooks) != 1 {
		t.Fatalf("unexpected reloaded config: %+v", reloaded)
	}

	pending, keyChanged := config.PendingFields(running, reloaded)
	if keyChanged {
		t.Fatalf("expected masterKeyChanged=false")
	}
	for _, field := range []string{
		"listen_addr", "monitor_default_interval_sec", "monitor_retention_days",
		"probe_timeout_sec", "deploy_timeout_sec", "compose_wait_timeout_sec",
		"task_max_concurrency", "task_output_max_bytes", "max_artifact_size_bytes",
		"backup_limits", "backup_independent_dir", "backup_independent_min_free_bytes", "backup_destinations", "backup_webhooks",
	} {
		if !slices.Contains(pending, field) {
			t.Fatalf("pending fields %v missing %q", pending, field)
		}
	}
}

func TestBuildUpdatedConfigValidationErrors(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.json")
	if _, _, err := config.LoadOrCreate(path); err != nil {
		t.Fatal(err)
	}
	snap, err := config.LoadSnapshot(path)
	if err != nil {
		t.Fatal(err)
	}

	cases := []struct {
		name      string
		managed   bool
		mutate    func(*config.EditableSettings)
		wantField string
	}{
		{
			name:      "managed mode rejects ephemeral port 0",
			managed:   true,
			mutate:    func(e *config.EditableSettings) { e.ListenAddr = "127.0.0.1:0" },
			wantField: "listen_addr",
		},
		{
			name:      "monitor interval below minimum",
			mutate:    func(e *config.EditableSettings) { e.MonitorDefaultIntervalSec = 4 },
			wantField: "monitor_default_interval_sec",
		},
		{
			name:      "artifact dir overlaps cert dir",
			mutate:    func(e *config.EditableSettings) { e.ArtifactDir = "./data/cert/nested" },
			wantField: "artifact_dir",
		},
		{
			name: "webhook rejects http scheme",
			mutate: func(e *config.EditableSettings) {
				e.BackupWebhooks = []config.BackupWebhook{{ID: "h1", URL: "http://example.com", AllowedCIDRs: []string{"1.1.1.0/24"}}}
			},
			wantField: "backup_webhooks[0].url",
		},
		{
			name: "mount destination requires expected_device",
			mutate: func(e *config.EditableSettings) {
				e.BackupDestinations = []config.BackupDestination{{ID: "d1", Kind: "mount", Path: filepath.Join(t.TempDir(), "sub"), MinFreeBytes: 1024}}
			},
			wantField: "backup_destinations[0].expected_device",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			edit := snap.Editable()
			tc.mutate(&edit)
			_, _, err := config.BuildUpdatedConfig(snap, edit, dir, tc.managed)
			if err == nil {
				t.Fatalf("expected validation error")
			}
			var vErr *config.ValidationError
			if !errors.As(err, &vErr) {
				t.Fatalf("expected *ValidationError, got %T: %v", err, err)
			}
			if vErr.Field != tc.wantField {
				t.Fatalf("field = %q, want %q (msg=%q)", vErr.Field, tc.wantField, vErr.Message)
			}
		})
	}
}

func TestBuildUpdatedMasterKeyValidationAndDiff(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.json")
	running, _, err := config.LoadOrCreate(path)
	if err != nil {
		t.Fatal(err)
	}
	snap, err := config.LoadSnapshot(path)
	if err != nil {
		t.Fatal(err)
	}

	if _, _, err := config.BuildUpdatedMasterKey(snap, strings.Repeat("密", 15), dir, false); err == nil {
		t.Fatal("accepted fewer than 16 Unicode characters")
	}
	if _, _, err := config.BuildUpdatedMasterKey(snap, strings.Repeat("密", 16), dir, false); err != nil {
		t.Fatal(err)
	}
	if _, _, err := config.BuildUpdatedMasterKey(snap, "short", dir, false); err == nil {
		t.Fatalf("expected short key error")
	}
	if _, _, err := config.BuildUpdatedMasterKey(snap, "has whitespace in secret key", dir, false); err == nil {
		t.Fatalf("expected whitespace key error")
	}

	newKey := strings.Repeat("ab", 32)
	next, encoded, err := config.BuildUpdatedMasterKey(snap, newKey, dir, true)
	if err != nil {
		t.Fatalf("BuildUpdatedMasterKey: %v", err)
	}
	if next.Resolved.MasterKey != newKey {
		t.Fatalf("master_key not updated")
	}
	if err := config.ReplaceConfigAtomic(path, encoded); err != nil {
		t.Fatalf("ReplaceConfigAtomic: %v", err)
	}
	pending, keyChanged := config.PendingFields(running, next.Resolved)
	if !keyChanged || !slices.Contains(pending, "master_key") {
		t.Fatalf("expected master_key in pending fields, got %v keyChanged=%v", pending, keyChanged)
	}
}
