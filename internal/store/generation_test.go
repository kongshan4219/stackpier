package store_test

import (
	"database/sql"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/kongshan4219/stackpier/internal/store"
)

func TestM6RejectsUnrecognizedStorageWithoutWriting(t *testing.T) {
	for _, kind := range []string{"m5", "empty", "other", "-wal", "-shm", "-journal", "damaged", "newer", "missing_table"} {
		t.Run(kind, func(t *testing.T) {
			dir := t.TempDir()
			path := filepath.Join(dir, "test.db")
			switch kind {
			case "empty", "damaged", "-wal", "-shm", "-journal":
				target := path
				if strings.HasPrefix(kind, "-") {
					target += kind
				}
				data := []byte("incomplete")
				if kind == "empty" {
					data = nil
				}
				if err := os.WriteFile(target, data, 0644); err != nil {
					t.Fatal(err)
				}
			case "newer", "missing_table":
				db, err := store.Open(t.Context(), path)
				if err != nil {
					t.Fatal(err)
				}
				stmt := "UPDATE stackpier_metadata SET schema_version=999"
				if kind == "missing_table" {
					stmt = "DROP TABLE template_operations"
				}
				_, err = db.Exec(stmt)
				db.Close()
				if err != nil {
					t.Fatal(err)
				}
			default:
				db, err := sql.Open("sqlite", path)
				if err != nil {
					t.Fatal(err)
				}
				stmt := "CREATE TABLE unrelated(value TEXT)"
				if kind == "m5" {
					stmt = "CREATE TABLE schema_migrations(version TEXT PRIMARY KEY,applied_at TEXT)"
				}
				_, err = db.Exec(stmt)
				db.Close()
				if err != nil {
					t.Fatal(err)
				}
			}
			entries, err := os.ReadDir(dir)
			if err != nil {
				t.Fatal(err)
			}
			before, err := os.ReadFile(filepath.Join(dir, entries[0].Name()))
			if err != nil {
				t.Fatal(err)
			}
			db, err := store.Open(t.Context(), path)
			if err == nil {
				db.Close()
				t.Fatal("unrecognized store accepted")
			}
			if !strings.Contains(err.Error(), path) || !strings.Contains(err.Error(), "db_path") {
				t.Errorf("missing diagnostic: %v", err)
			}
			list, err := os.ReadDir(dir)
			if err != nil || len(list) != 1 {
				t.Fatalf("storage files changed: %v", list)
			}
			after, err := os.ReadFile(filepath.Join(dir, entries[0].Name()))
			if err != nil || string(before) != string(after) {
				t.Fatal("file changed")
			}
		})
	}
}

func TestM6BaselineReopensWithCommittedWAL(t *testing.T) {
	path := filepath.Join(t.TempDir(), "m6.db")
	db, err := store.Open(t.Context(), path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	var gen string
	var version int
	if err = db.QueryRow("SELECT format_generation,schema_version FROM stackpier_metadata").Scan(&gen, &version); err != nil || gen != "M6" || version != 10 {
		t.Fatalf("metadata %q %d %v", gen, version, err)
	}
	if _, err = db.Exec("INSERT INTO project_templates(template_name,template_id) VALUES('站点','5d2d2329-72ad-4a4a-ae4c-51cb5618122b')"); err != nil {
		t.Fatal(err)
	}
	again, err := store.Open(t.Context(), path)
	if err != nil {
		t.Fatal(err)
	}
	defer again.Close()
	var found string
	if err = again.QueryRow("SELECT template_name FROM project_templates").Scan(&found); err != nil || found != "站点" {
		t.Fatalf("WAL record: %q %v", found, err)
	}
	var legacy int
	if err = again.QueryRow("SELECT count(*) FROM sqlite_schema WHERE name IN ('schema_migrations','artifacts','workload_mapping_targets')").Scan(&legacy); err != nil || legacy != 0 {
		t.Fatalf("legacy schema %v %d", err, legacy)
	}
}
