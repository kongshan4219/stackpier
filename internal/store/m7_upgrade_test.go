package store

import (
	"database/sql"
	"path/filepath"
	"strings"
	"testing"
)

func versionFive(t *testing.T) (*sql.DB, string) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "previous.db")
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	if _, err = db.Exec("PRAGMA journal_mode=WAL;" + strings.Join(m6Schemas[:5], "") + `
INSERT INTO servers(id,name,host,username,auth_type,ssh_secret,created_at,updated_at) VALUES('s','s','host','user','password','test','','');
INSERT INTO project_templates(template_name,template_id) VALUES('site','5d2d2329-72ad-4a4a-ae4c-51cb5618122b');
INSERT INTO template_versions SELECT template_id,1,NULL,'digest','complete' FROM project_templates;
INSERT INTO workloads(id,server_id,template_id,slug,name,type,spec_json,desired_state,created_at,updated_at)
 SELECT 'w','s',template_id,'site','name','docker_compose','{}','running','','' FROM project_templates;
INSERT INTO tasks(id,server_id,workload_id,action,status,template_id,template_name,target_version,created_at)
 SELECT 'live','s','w','deploy','running',template_id,'site',1,'' FROM project_templates;
INSERT INTO tasks(id,server_id,action,status,template_name,output,created_at)
 VALUES('historical','s','remove','succeeded','deleted','history','');
INSERT INTO task_version_refs SELECT 'live',template_id,1 FROM project_templates;
INSERT INTO task_executions VALUES('live','w','{"version":1}','');
INSERT INTO compose_volume_attempts VALUES('w','live','endpoint','engine',1,1);
INSERT INTO compose_volume_items VALUES('w','live','db','demo_db','managed','');
`); err != nil {
		t.Fatal(err)
	}
	return db, path
}

func TestM7UpgradeTaskHistoryAndPins(t *testing.T) {
	_, path := versionFive(t) // Leave committed pages in the WAL.
	db, err := Open(t.Context(), path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	var ok bool
	if err = db.QueryRow(`SELECT (SELECT schema_version FROM stackpier_metadata)=10
 AND (SELECT foreign_keys FROM pragma_foreign_keys)=1
 AND NOT EXISTS(SELECT 1 FROM pragma_foreign_key_check)
 AND EXISTS(SELECT 1 FROM tasks WHERE id='historical' AND output='history' AND template_name='deleted')
 AND EXISTS(SELECT 1 FROM tasks t JOIN task_version_refs r ON r.task_id=t.id AND t.template_id=r.template_id
 JOIN task_executions e ON t.id=e.task_id WHERE r.version=1 AND t.template_name='site' AND e.input_json='{"version":1}')`).Scan(&ok); err != nil || !ok {
		t.Fatalf("migrated task history, FK enforcement and pins: %t %v", ok, err)
	}
	backup := "INSERT INTO tasks(id,server_id,workload_id,action,status,created_at) VALUES('save','s','w','backup','pending','')"
	if _, err = db.Exec(backup); err == nil {
		t.Fatal("parallel workload task admitted")
	}
	if _, err = db.Exec("DELETE FROM tasks WHERE id='live'"); err == nil {
		t.Fatal("version reference did not protect active task")
	}
	if _, err = db.Exec("UPDATE tasks SET status='succeeded' WHERE id='live';" + backup); err != nil {
		t.Fatal(err)
	}
	if err = db.QueryRow(`SELECT EXISTS(SELECT 1 FROM compose_volume_deploy_sources WHERE task_id='live')
 AND EXISTS(SELECT 1 FROM docker_volume_roles WHERE name='demo_db' AND role='managed')`).Scan(&ok); err != nil || !ok {
		t.Fatalf("volume ownership trigger: %t %v", ok, err)
	}
}

func TestM7UpgradeRollsBackBrokenReference(t *testing.T) {
	previous, path := versionFive(t)
	if _, err := previous.Exec("INSERT INTO task_executions VALUES('dangling','w','{}','')"); err != nil {
		t.Fatal(err)
	}
	if db, err := Open(t.Context(), path); err == nil {
		db.Close()
		t.Fatal("upgrade accepted dangling execution")
	}
	var intact bool
	if err := previous.QueryRow(`SELECT schema_version=5 AND (SELECT count(*) FROM tasks)=2
 AND (SELECT count(*) FROM task_executions)=2
 AND NOT EXISTS(SELECT 1 FROM sqlite_schema WHERE name='backup_stores' OR name='tasks_v6')
 FROM stackpier_metadata`).Scan(&intact); err != nil || !intact {
		t.Fatalf("failed upgrade altered database: %v %v", intact, err)
	}
}
