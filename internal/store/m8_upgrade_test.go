package store

import (
	"path/filepath"
	"testing"
)

func TestM8MigrationRetryAndReopen(t *testing.T) {
	old, path := versionFive(t)
	if _, err := old.Exec(m6Schemas[5] + `
 UPDATE stackpier_metadata SET schema_version=6;
 INSERT INTO backup_plans(id,revision,name,enabled,plan_json,cursor,created_at) VALUES ('p',4,'keep',1,'{}','','');
 INSERT INTO task_executions VALUES('dangling','w','{}','');`); err != nil {
		t.Fatal(err)
	}
	if db, err := Open(t.Context(), path); err == nil {
		db.Close()
		t.Fatal("migration accepted invalid foreign key")
	}
	var intact bool
	if err := old.QueryRow(`SELECT schema_version=6 AND NOT EXISTS(SELECT 1 FROM sqlite_schema WHERE name LIKE 'certificate%') FROM stackpier_metadata`).Scan(&intact); err != nil || !intact {
		t.Fatalf("migration rollback: %v, %v", intact, err)
	}
	if _, err := old.Exec("DELETE FROM task_executions WHERE task_id='dangling'"); err != nil {
		t.Fatal(err)
	}
	for _, p := range []string{path, path, filepath.Join(t.TempDir(), "fresh.db")} {
		db, err := Open(t.Context(), p)
		if err != nil {
			t.Fatal(err)
		}
		defer db.Close()
		if err = db.QueryRow(`SELECT schema_version=10 AND (SELECT check_time FROM certificate_settings WHERE id=1)='02:00' AND NOT EXISTS(SELECT 1 FROM certificate_runs) AND NOT EXISTS(SELECT 1 FROM certificate_key_operations) FROM stackpier_metadata`).Scan(&intact); err != nil || !intact {
			t.Fatalf("bad schema: %v, %v", intact, err)
		}
		if p == path {
			if err = db.QueryRow(`SELECT EXISTS(SELECT 1 FROM backup_plans WHERE revision=4 AND name='keep') AND EXISTS(SELECT 1 FROM tasks WHERE id='live')`).Scan(&intact); err != nil || !intact {
				t.Fatalf("lost prior rows: %v, %v", intact, err)
			}
		}
	}
}
