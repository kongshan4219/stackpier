package backup

import (
	"database/sql"
	"os"
	"path/filepath"
	"testing"

	"github.com/kongshan4219/stackpier/internal/config"
	"github.com/kongshan4219/stackpier/internal/store"
)

func libraryFixture(t *testing.T) (*sql.DB, config.Config) {
	t.Helper()
	root := t.TempDir()
	cfg := config.Config{DataDir: filepath.Join(root, "data"), WorkloadBackupDir: filepath.Join(root, "library"), BackupLimits: config.DefaultBackupLimits(), BackupDestinations: []config.BackupDestination{{ID: "disk", Kind: "directory", Path: filepath.Join(root, "copy"), MinFreeBytes: 1}}}
	cfg.BackupLimits.MinFreeBytes = 1
	for _, d := range []string{cfg.DataDir, cfg.WorkloadBackupDir, cfg.BackupDestinations[0].Path} {
		if err := os.Mkdir(d, 0700); err != nil {
			t.Fatal(err)
		}
	}
	db, err := store.Open(t.Context(), filepath.Join(cfg.DataDir, "index.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	return db, cfg
}

func TestLibraryLocksAndRechecksIdentity(t *testing.T) {
	db, cfg := libraryFixture(t)
	ctx := t.Context()
	l, err := OpenLibrary(ctx, db, cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	if id, e := cfg.BackupStoreID(); e != nil || id != "" {
		t.Fatal("merely opening marked the store as used")
	}
	second, err := OpenLibrary(ctx, db, cfg)
	if second != nil {
		second.Close()
	}
	if err == nil {
		t.Fatal("duplicate writer")
	}
	if err = l.CheckDestination("disk", 1); err != nil {
		t.Fatal(err)
	}
	if err = l.CheckDestination("", 1<<62); err == nil {
		t.Fatal("failed to reserve disk space")
	}
	if err = l.Close(); err != nil {
		t.Fatal(err)
	}
	if err = os.Rename(cfg.WorkloadBackupDir, cfg.WorkloadBackupDir+".old"); err != nil {
		t.Fatal(err)
	}
	if err = os.Mkdir(cfg.WorkloadBackupDir, 0700); err != nil {
		t.Fatal(err)
	}
	second, err = OpenLibrary(ctx, db, cfg)
	if second != nil {
		second.Close()
	}
	if err == nil {
		t.Fatal("accepted a replaced disk")
	}
	if _, err = os.Stat(filepath.Join(cfg.WorkloadBackupDir, "store.json")); !os.IsNotExist(err) {
		t.Fatal("created a new store on replaced disk")
	}
}

func TestLibraryHonorsExplicitMountIdentityForEveryDestination(t *testing.T) {
	for _, kind := range []string{"directory", "sync", "mount"} {
		t.Run(kind, func(t *testing.T) {
			db, cfg := libraryFixture(t)
			d := &cfg.BackupDestinations[0]
			d.Kind, d.ExpectedDevice, d.MountPoint = kind, "wrong-device", d.Path
			l, err := OpenLibrary(t.Context(), db, cfg)
			if err != nil {
				t.Fatal(err)
			}
			defer l.Close()
			if err = l.CheckDestination(d.ID, 0); err == nil || libraryReason(err) != "mount_changed" {
				t.Fatal("accepted unrelated device", err)
			}
			if _, e := os.Stat(filepath.Join(d.Path, "store.json")); !os.IsNotExist(e) {
				t.Fatal("created store on wrong device")
			}
		})
	}
}
