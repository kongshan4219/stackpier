package store

import (
	"database/sql"
	"path/filepath"
	"strings"
	"testing"
)

func TestRootSSHUpgradePreservesRegistration(t *testing.T) {
	path := filepath.Join(t.TempDir(), "old.db")
	old, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = old.Exec(strings.Join(m6Schemas[:10], "\n") + `
 UPDATE stackpier_metadata SET schema_version=10;
 INSERT INTO servers(id,name,host,username,auth_type,ssh_secret,use_sudo,status,created_at,updated_at,host_key_fingerprint)
 VALUES('legacy','old','192.0.2.8','deploy','password','test',1,'online','now','now','SHA256:fixture'),
 ('root','new','192.0.2.9','root','password','test',1,'online','now','now','SHA256:root');
 INSERT INTO project_templates(template_name,template_id) VALUES('site','5d2d2329-72ad-4a4a-ae4c-51cb5618122b');
 INSERT INTO workloads(id,server_id,template_id,slug,name,type,spec_json,desired_state,created_at,updated_at)
 SELECT 'w','legacy',template_id,'site','site','binary','{}','running','now','now' FROM project_templates;
 INSERT INTO backup_plans(id,revision,name,enabled,plan_json,cursor,next_at,created_at)
 VALUES('legacy-plan',1,'Legacy',1,'{"id":"legacy-plan","enabled":true,"revision":1}','now','tomorrow','now'),
 ('other-plan',1,'Other',1,'{"id":"other-plan","enabled":true,"revision":1}','now','tomorrow','now');
 INSERT INTO backup_members(plan_id,member_id,workload_id,member_json) VALUES('legacy-plan','m','w','{}');
 `); err != nil {
		old.Close()
		t.Fatal(err)
	}
	old.Close()
	db, err := Open(t.Context(), path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	var ok bool
	if err = db.QueryRow(`SELECT schema_version=11 AND
 (SELECT username='deploy' AND ssh_secret='test' AND host_key_fingerprint='SHA256:fixture' AND status='root_required' AND monitor_enabled=0 FROM servers WHERE id='legacy') AND
 (SELECT username='root' AND use_sudo=0 AND status='online' FROM servers WHERE id='root') AND
 (SELECT enabled=0 AND json_extract(plan_json,'$.enabled')=0 AND revision=2 AND next_at='' FROM backup_plans WHERE id='legacy-plan') AND
 (SELECT enabled=1 FROM backup_plans WHERE id='other-plan') AND
 (SELECT server_id='legacy' FROM workloads WHERE id='w') AND
 (SELECT verified=0 AND username='deploy' FROM server_root_migrations WHERE server_id='legacy') AND
 (SELECT verified=1 AND use_sudo=1 FROM server_root_migrations WHERE server_id='root') FROM stackpier_metadata`).Scan(&ok); err != nil || !ok {
		t.Fatalf("upgrade failed: %t %v", ok, err)
	}
}
