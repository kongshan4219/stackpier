package store

import (
	"path/filepath"
	"testing"
)

func TestM9MigrationFromVersion7AndConstraints(t *testing.T) {
	old, path := versionFive(t)
	if _, err := old.Exec(m6Schemas[5] + "\n" + m6Schemas[6] + `
 UPDATE stackpier_metadata SET schema_version=7;
 INSERT INTO certificates(id,name,directory_name,source,config_json,created_at,updated_at)
  VALUES('c1','Wildcard','example.com','import','{}','','');
 INSERT INTO task_executions VALUES('dangling','w','{}','');`); err != nil {
		t.Fatal(err)
	}
	if db, err := Open(t.Context(), path); err == nil {
		db.Close()
		t.Fatal("migration accepted invalid foreign key")
	}
	var intact bool
	if err := old.QueryRow(`SELECT schema_version=7 AND NOT EXISTS(SELECT 1 FROM sqlite_schema WHERE name LIKE 'certificate_sync%' OR name='certificate_publications') FROM stackpier_metadata`).Scan(&intact); err != nil || !intact {
		t.Fatalf("migration rollback failed: %v, %v", intact, err)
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
		if err = db.QueryRow(`SELECT schema_version=10
 AND NOT EXISTS(SELECT 1 FROM certificate_sync_targets)
 AND NOT EXISTS(SELECT 1 FROM certificate_sync_pending)
 AND NOT EXISTS(SELECT 1 FROM certificate_sync_tasks)
 AND NOT EXISTS(SELECT 1 FROM certificate_publications)
 AND NOT EXISTS(SELECT 1 FROM pragma_foreign_key_check)
 FROM stackpier_metadata`).Scan(&intact); err != nil || !intact {
			t.Fatalf("unexpected migrated schema (%s): %v, %v", p, intact, err)
		}
		if p == path {
			if err = db.QueryRow(`SELECT EXISTS(SELECT 1 FROM certificates WHERE id='c1')
 AND EXISTS(SELECT 1 FROM tasks WHERE id='live' AND action='deploy')
 AND EXISTS(SELECT 1 FROM tasks WHERE id='historical' AND action='remove')
 AND EXISTS(SELECT 1 FROM task_version_refs WHERE task_id='live')
 AND EXISTS(SELECT 1 FROM task_executions WHERE task_id='live')`).Scan(&intact); err != nil || !intact {
				t.Fatalf("lost prior v7 records: %v, %v", intact, err)
			}
		}
	}

	// Verify M9 table constraints on upgraded DB.
	db, err := Open(t.Context(), path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	if _, err = db.Exec(`INSERT INTO certificate_sync_targets(id,certificate_id,server_id,created_at,updated_at) VALUES('t1','c1','s','','')`); err != nil {
		t.Fatalf("insert sync target: %v", err)
	}
	if _, err = db.Exec(`INSERT INTO certificate_sync_targets(id,certificate_id,server_id,created_at,updated_at) VALUES('t2','c1','s','','')`); err == nil {
		t.Fatal("duplicate (certificate_id,server_id) accepted")
	}
	if _, err = db.Exec(`DELETE FROM certificates WHERE id='c1'`); err == nil {
		t.Fatal("deleting certificate with sync target succeeded")
	}
	if _, err = db.Exec(`DELETE FROM servers WHERE id='s'`); err == nil {
		t.Fatal("deleting server with sync target succeeded")
	}

	// Certificate sync task with NULL workload_id and at most one active task per target.
	if _, err = db.Exec(`INSERT INTO tasks(id,server_id,workload_id,action,status,created_at) VALUES('st1','s',NULL,'certificate_sync','pending','')`); err != nil {
		t.Fatalf("insert certificate_sync task: %v", err)
	}
	if _, err = db.Exec(`INSERT INTO certificate_sync_tasks(task_id,target_id,certificate_id,server_id,trigger,operation_id,active,created_at,updated_at) VALUES('st1','t1','c1','s','manual','op1',1,'','')`); err != nil {
		t.Fatalf("insert certificate_sync_tasks row: %v", err)
	}
	if _, err = db.Exec(`INSERT INTO tasks(id,server_id,workload_id,action,status,created_at) VALUES('st2','s',NULL,'certificate_sync','pending','')`); err != nil {
		t.Fatalf("insert second task row: %v", err)
	}
	if _, err = db.Exec(`INSERT INTO certificate_sync_tasks(task_id,target_id,certificate_id,server_id,trigger,operation_id,active,created_at,updated_at) VALUES('st2','t1','c1','s','manual','op2',1,'','')`); err == nil {
		t.Fatal("parallel active sync task accepted for same target")
	}
	if _, err = db.Exec(`UPDATE certificate_sync_tasks SET active=0, result='synced' WHERE task_id='st1'`); err != nil {
		t.Fatal(err)
	}
	if _, err = db.Exec(`INSERT INTO certificate_sync_tasks(task_id,target_id,certificate_id,server_id,trigger,operation_id,active,created_at,updated_at) VALUES('st2','t1','c1','s','publish','op2',1,'','')`); err != nil {
		t.Fatalf("sequential sync task rejected: %v", err)
	}

	// Removing target preserves sanitized task history while deleting pending rows.
	if _, err = db.Exec(`INSERT INTO certificate_sync_pending(target_id,certificate_id,publication_id,publication_seq,version_id,target_revision,created_at,updated_at) VALUES('t1','c1','p1',1,'v1',1,'','')`); err != nil {
		t.Fatal(err)
	}
	if _, err = db.Exec(`DELETE FROM certificate_sync_targets WHERE id='t1'`); err != nil {
		t.Fatalf("delete sync target: %v", err)
	}
	if err = db.QueryRow(`SELECT NOT EXISTS(SELECT 1 FROM certificate_sync_pending WHERE target_id='t1')
 AND (SELECT count(*) FROM certificate_sync_tasks WHERE target_id='t1')=2`).Scan(&intact); err != nil || !intact {
		t.Fatalf("target removal did not preserve task history or clear pending: %v, %v", intact, err)
	}
}
