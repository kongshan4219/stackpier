package main

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"errors"
	"io"
	"io/fs"
	"log/slog"
	"maps"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/gofrs/flock"
	"github.com/kongshan4219/stackpier/internal/config"
	"github.com/kongshan4219/stackpier/internal/store"
)

type storageEntry struct {
	mode   fs.FileMode
	digest [sha256.Size]byte
}

func storageInventory(t *testing.T, root string) map[string]storageEntry {
	t.Helper()
	out := map[string]storageEntry{}
	err := filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		e := storageEntry{mode: info.Mode()}
		if !d.IsDir() {
			data, err := os.ReadFile(p)
			if err != nil {
				return err
			}
			e.digest = sha256.Sum256(data)
		}
		out[p] = e
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return out
}

func TestM6StartupStorageMatrix(t *testing.T) {
	for _, layout := range []string{"default", "independent"} {
		for _, sample := range []string{"fresh", "existing-lock", "locked", "m5", "unrelated", "non-db", "wrong-generation", "newer", "missing-table", "empty", "truncated", "uncommitted", "-wal", "-shm", "-journal"} {
			t.Run(layout+"/"+sample, func(t *testing.T) {
				check := func(err error) {
					t.Helper()
					if err != nil {
						t.Fatal(err)
					}
				}
				root := t.TempDir()
				path := filepath.Join(root, "config.json")
				raw := map[string]string{"master_key": "fixture"}
				if layout == "independent" {
					raw["db_path"] = "./state/custom.db"
					raw["artifact_dir"] = "./templates"
				}
				data, err := json.Marshal(raw)
				check(err)
				check(os.WriteFile(path, data, 0600))
				cfg, _, err := config.LoadOrCreate(path)
				check(err)
				dbPath := cfg.DBPath
				check(os.MkdirAll(cfg.DataDir, 0700))
				check(os.MkdirAll(filepath.Dir(dbPath), 0700))
				check(os.MkdirAll(cfg.ArtifactDir, 0700))
				check(os.WriteFile(filepath.Join(cfg.ArtifactDir, "legacy.bin"), []byte("keep"), 0640))
				opts := runOptions{configPath: path, listenAddrOverride: "127.0.0.1:0"}
				if sample == "fresh" || sample == "existing-lock" {
					if sample == "existing-lock" {
						check(os.WriteFile(dbPath+".lock", nil, 0600))
					}
					for i := range 2 {
						ctx, cancel := context.WithCancel(t.Context())
						_, done := startRunForTest(t, ctx, opts, nil)
						cancel()
						check(waitRunExit(t, done))
						db, err := store.Open(t.Context(), dbPath)
						check(err)
						var gen string
						var version int
						check(db.QueryRow("SELECT format_generation,schema_version FROM stackpier_metadata").Scan(&gen, &version))
						if gen != "M6" || version != 10 {
							_ = db.Close()
							t.Fatal(gen, version)
						}
						if i == 0 {
							_, err = db.Exec("INSERT INTO system_settings VALUES('startup-test','preserved','')")
							check(err)
						} else {
							var value string
							check(db.QueryRow("SELECT value FROM system_settings WHERE key='startup-test'").Scan(&value))
							if value != "preserved" {
								t.Fatal("test record changed")
							}
						}
						check(db.Close())
					}
					return
				}
				switch sample {
				case "locked":
					check(os.WriteFile(dbPath+".lock", nil, 0600))
				case "m5", "unrelated", "uncommitted":
					db, err := sql.Open("sqlite", dbPath)
					check(err)
					stmt := map[string]string{"m5": "CREATE TABLE schema_migrations(version TEXT PRIMARY KEY,applied_at TEXT)", "unrelated": "CREATE TABLE unrelated(x)", "uncommitted": "BEGIN; CREATE TABLE stackpier_metadata(id INTEGER,format_generation TEXT,schema_version INTEGER); ROLLBACK"}[sample]
					_, err = db.Exec(stmt)
					check(err)
					check(db.Close())
				case "wrong-generation", "newer", "missing-table", "truncated":
					db, err := store.Open(t.Context(), dbPath)
					check(err)
					if stmt := map[string]string{"wrong-generation": "UPDATE stackpier_metadata SET format_generation='other'", "newer": "UPDATE stackpier_metadata SET schema_version=999", "missing-table": "DROP TABLE template_operations"}[sample]; stmt != "" {
						_, err = db.Exec(stmt)
						check(err)
					}
					check(db.Close())
					if sample == "truncated" {
						check(os.Truncate(dbPath, 1024))
					}
				case "empty":
					check(os.WriteFile(dbPath, nil, 0600))
				case "non-db":
					check(os.WriteFile(dbPath, []byte("not SQLite"), 0640))
				default:
					check(os.WriteFile(dbPath+sample, []byte("preserve"), 0640))
				}
				before := storageInventory(t, root)
				listened := false
				opts.listen = func(string, string) (net.Listener, error) {
					listened = true
					return nil, errors.New("unexpected listener")
				}
				// Windows denies even reads of the bytes covered by an exclusive lock.
				lock := flock.New(dbPath + ".lock")
				if sample == "locked" {
					check(lock.Lock())
				}
				err = run(t.Context(), opts, slog.New(slog.NewTextHandler(io.Discard, nil)))
				if sample == "locked" {
					check(lock.Unlock())
				}
				if err == nil || listened || !strings.Contains(err.Error(), dbPath) {
					t.Fatal("missing diagnostic or unexpected listener", err)
				}
				if sample != "locked" && !strings.Contains(err.Error(), "db_path") {
					t.Fatal(err)
				}
				after := storageInventory(t, root)
				for _, lock := range []string{dbPath + ".lock", filepath.Join(cfg.DataDir, ".stackpier.lock")} {
					if _, exists := before[lock]; exists {
						continue
					}
					if item, ok := after[lock]; !ok || !item.mode.IsRegular() || item.digest != sha256.Sum256(nil) {
						t.Fatal("invalid lock", lock)
					}
					delete(after, lock)
				}
				if !maps.Equal(before, after) {
					t.Fatal("startup changed storage contents, permissions or file list")
				}
			})
		}
	}
}

func TestM6FreshDatabasePreservesExistingProjects(t *testing.T) {
	for _, layout := range []string{"default", "independent"} {
		t.Run(layout, func(t *testing.T) {
			check := func(err error) {
				t.Helper()
				if err != nil {
					t.Fatal(err)
				}
			}
			dir := t.TempDir()
			path := filepath.Join(dir, "config.json")
			raw := map[string]string{"master_key": "fixture"}
			if layout == "independent" {
				raw["artifact_dir"] = "./templates"
			}
			configure := func() config.Config {
				data, err := json.Marshal(raw)
				check(err)
				check(os.WriteFile(path, data, 0600))
				cfg, _, err := config.LoadOrCreate(path)
				check(err)
				return cfg
			}
			withManager := func(fn func(projectClient)) {
				ctx, cancel := context.WithCancel(t.Context())
				addr, exit := startRunForTest(t, ctx, runOptions{configPath: path, listenAddrOverride: "127.0.0.1:0"}, nil)
				defer func() { cancel(); check(waitRunExit(t, exit)) }()
				fn(projectClient{t, addr, "fixture"})
			}
			cfg := configure()
			templates := []string{"one", "two"}
			withManager(func(c projectClient) {
				for _, name := range templates {
					root := filepath.Join(cfg.ArtifactDir, name)
					check(os.Mkdir(root, 0700))
					for _, text := range []string{"first", "second"} {
						check(os.WriteFile(filepath.Join(root, "app"), []byte(text), 0644))
						if result := c.scan(name); result != "registered" {
							t.Fatal(result)
						}
						root = c.request("POST", "project-templates/"+name+"/delete-preview", nil, 200)["data"].(map[string]any)["storage_path"].(string)
					}
				}
			})
			check(os.WriteFile(filepath.Join(cfg.ArtifactDir, "legacy.bin"), []byte("preserve"), 0600))
			check(os.Mkdir(filepath.Join(cfg.ArtifactDir, "unregistered"), 0700))
			check(os.WriteFile(filepath.Join(cfg.ArtifactDir, "unregistered", "app"), []byte("not scanned"), 0644))
			withManager(func(c projectClient) {}) // Include the imported but unregistered directory under its UUID.
			before := storageInventory(t, cfg.ArtifactDir)
			raw["db_path"] = "./new/empty.db"
			cfg = configure()
			for range 2 {
				withManager(func(c projectClient) {
					for _, name := range templates {
						if result := c.scan(name); result != "unchanged" {
							t.Fatal(result)
						}
						base := "project-templates/" + name
						preview := c.request("POST", base+"/delete-preview", nil, 200)["data"].(map[string]any)
						if preview["delete_token"] != nil || len(preview["blockers"].([]any)) == 0 {
							t.Fatal("lost deletion guard")
						}
						op := c.request("POST", base+"/cleanup", nil, 202)["data"].(map[string]any)
						for i := range 250 {
							out := c.request("GET", "template-operations/"+op["operation_id"].(string), nil, 200)["data"].(map[string]any)
							if out["status"] == "deferred" && out["reason"] == "relations_unverified" {
								break
							}
							if i == 249 || out["status"] != "running" && out["status"] != "pending" {
								t.Fatal(out)
							}
							time.Sleep(10 * time.Millisecond)
						}
					}
				})
				if !maps.Equal(before, storageInventory(t, cfg.ArtifactDir)) {
					t.Fatal("existing template tree changed")
				}
				db, err := store.Open(t.Context(), cfg.DBPath)
				check(err)
				var ok bool
				check(db.QueryRow(`SELECT (SELECT count(*) FROM template_versions)=4
 AND (SELECT count(*) FROM project_templates WHERE latest_version IS NOT NULL AND deployment_relations_verified=0)=2
 AND NOT EXISTS(SELECT 1 FROM servers) AND NOT EXISTS(SELECT 1 FROM workloads) AND NOT EXISTS(SELECT 1 FROM tasks)`).Scan(&ok))
				check(db.Close())
				if !ok {
					t.Fatal("incorrect template or deployment recovery")
				}
			}
		})
	}
}
