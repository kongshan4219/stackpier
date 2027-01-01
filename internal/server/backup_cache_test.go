package server_test

import (
	"path/filepath"
	"testing"

	"github.com/kongshan4219/stackpier/internal/remote"
	"github.com/kongshan4219/stackpier/internal/server"
	"github.com/kongshan4219/stackpier/internal/store"
)

func TestServerBackupCacheRootAndLocalStream(t *testing.T) {
	db, err := store.Open(t.Context(), filepath.Join(t.TempDir(), "v12.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	svc := server.NewService(server.NewRepository(db), nil, 30, 10, nil)

	// Invalid cache roots rejected.
	for _, bad := range []string{"/", "/etc/cache", "/opt/stackpier", "/opt/stackpier/cache", "relative/path"} {
		_, err := svc.Create(t.Context(), server.CreateInput{
			Name:            "bad",
			Host:            "192.0.2.10",
			Username:        "root",
			AuthType:        remote.AuthTypePassword,
			SSHSecret:       "pw",
			BackupCacheRoot: strPtr(bad),
		})
		if err == nil {
			t.Fatalf("expected error for invalid backup_cache_root %q", bad)
		}
	}

	// Valid cache root + local stream persisted and patchable.
	srv, err := svc.Create(t.Context(), server.CreateInput{
		Name:              "ok",
		Host:              "192.0.2.11",
		Username:          "root",
		AuthType:          remote.AuthTypePassword,
		SSHSecret:         "pw",
		BackupCacheRoot:   strPtr("/data/stackpier-cache"),
		BackupLocalStream: boolPtr(true),
	})
	if err != nil {
		t.Fatalf("create failed: %v", err)
	}
	if srv.BackupCacheRoot != "/data/stackpier-cache" || !srv.BackupLocalStream {
		t.Fatalf("unexpected server fields: %+v", srv)
	}

	// Clearing cache root and disabling local stream must succeed.
	patched, err := svc.Patch(t.Context(), srv.ID, server.PatchInput{
		BackupCacheRoot:   strPtr(""),
		BackupLocalStream: boolPtr(false),
	})
	if err != nil {
		t.Fatalf("patch failed: %v", err)
	}
	if patched.BackupCacheRoot != "" || patched.BackupLocalStream {
		t.Fatalf("expected cleared fields: %+v", patched)
	}
}
