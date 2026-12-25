package store

import (
	"database/sql"
	"path/filepath"
	"strings"
	"testing"
)

func TestBackupProgressMigrationPreservesV9Data(t *testing.T) {
	path := filepath.Join(t.TempDir(), "old.db")
	old, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = old.Exec(strings.Join(m6Schemas[:9], "\n") + `
 UPDATE stackpier_metadata SET schema_version=9;
 INSERT INTO backup_batches(id,plan_revision,trigger,status,snapshot_json,created_at) VALUES('b',1,'manual','succeeded','{}','t');
 INSERT INTO backup_attempts(id,item_id,seq,stage,bytes_done,bytes_total,created_at,updated_at,run_json) VALUES('a','i',1,'acknowledged',11,11,'t','t','{}');
 `); err != nil {
		old.Close()
		t.Fatal(err)
	}
	if err = old.Close(); err != nil {
		t.Fatal(err)
	}
	db, err := Open(t.Context(), path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	var ok bool
	if err = db.QueryRow(`SELECT schema_version=10 AND (SELECT progress_json='[]' AND status='succeeded' FROM backup_batches WHERE id='b') AND (SELECT progress_json='null' AND stage='acknowledged' AND bytes_done=11 AND bytes_total=11 FROM backup_attempts WHERE id='a') FROM stackpier_metadata`).Scan(&ok); err != nil || !ok {
		t.Fatalf("migration: %t %v", ok, err)
	}
}
