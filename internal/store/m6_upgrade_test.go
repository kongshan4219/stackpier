package store

import (
	"database/sql"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/google/uuid"
)

func TestM6TemplateDatabaseUpgrade(t *testing.T) {
	for v := 1; v <= 4; v++ {
		t.Run(fmt.Sprintf("schema_%d_wal", v), func(t *testing.T) {
			checkM6Upgrade(t, v)
		})
	}
}
func checkM6Upgrade(t *testing.T, version int) {
	path := filepath.Join(t.TempDir(), "previous.db")
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close() // Keep the committed frames in the WAL until Open has migrated them.
	schema := "PRAGMA journal_mode=WAL;" + strings.Join(m6Schemas[:min(version, 3)], "")
	if _, err = db.Exec(schema + `INSERT INTO project_templates(template_name) VALUES('existing'),('second');
INSERT INTO servers(id,name,host,username,auth_type,ssh_secret,created_at,updated_at) VALUES('s','s','host','u','password','test','','');
INSERT INTO workloads(id,server_id,template_name,slug,name,type,spec_json,desired_state,created_at,updated_at,remote_touched)
 VALUES('live','s','existing','live','a','binary','{}','running','','',1),('draft','s','existing','draft','b','binary','{}','running','','',0)`); err != nil {
		t.Fatal(err)
	}
	var original string
	if version == 4 {
		if _, err = db.Exec(templateIdentitySchema + `
INSERT INTO template_versions VALUES('existing',1,NULL,'hash1','complete'),('existing',2,1,'hash2','complete');
UPDATE workloads SET deployed_version=1,synced_version=2 WHERE id='live';
INSERT INTO tasks(id,server_id,workload_id,action,status,template_name,target_version,created_at)
 VALUES('active','s','live','deploy','running','existing',2,''),('done','s','live','deploy','succeeded','deleted',1,'');
INSERT INTO task_version_refs VALUES('active','existing',2);
INSERT INTO recovery_version_refs VALUES('live','existing',1);`); err != nil {
			t.Fatal(err)
		}
		if err = db.QueryRow("SELECT template_id FROM project_templates WHERE template_name='existing'").Scan(&original); err != nil {
			t.Fatal(err)
		}
	}
	pinned := original != ""
	var generation int
	if err := db.QueryRow("SELECT schema_version FROM stackpier_metadata").Scan(&generation); err != nil || generation != version {
		t.Fatalf("schema %d fixture: %d %v", version, generation, err)
	}
	if st, err := os.Stat(path + "-wal"); err != nil || st.Size() == 0 {
		t.Fatalf("missing WAL: %v", err)
	}
	for range 2 {
		upgraded, err := Open(t.Context(), path)
		if err != nil {
			t.Fatal(err)
		}
		var id, other, live, draft string
		err = upgraded.QueryRow(`SELECT a.template_id,b.template_id,l.template_identity,d.template_identity
 FROM project_templates a,project_templates b,workloads l,workloads d,stackpier_metadata
 WHERE a.template_name='existing' AND b.template_name='second' AND l.id='live' AND d.id='draft' AND schema_version=10 AND l.template_id=a.template_id AND d.template_id=a.template_id AND l.legacy_template_name='existing'`).Scan(&id, &other, &live, &draft)
		if pinned {
			var valid bool
			if err := upgraded.QueryRow(`SELECT NOT EXISTS(SELECT 1 FROM pragma_foreign_key_check)
 AND EXISTS(SELECT 1 FROM task_version_refs WHERE template_id=? AND version=2)
 AND EXISTS(SELECT 1 FROM recovery_version_refs WHERE template_id=? AND version=1)
 AND EXISTS(SELECT 1 FROM tasks WHERE id='done' AND template_name='deleted' AND template_id IS NULL)
 AND EXISTS(SELECT 1 FROM tasks WHERE id='active' AND template_name='existing' AND template_id=?)`, original, original, original).Scan(&valid); err != nil || !valid {
				t.Fatalf("M6 v4 pins: %v %v", valid, err)
			}
		}
		upgraded.Close()
		if err != nil || uuid.Validate(id) != nil || uuid.Validate(other) != nil || id == other || original != "" && original != id || live != "legacy" || draft != "uuid" {
			t.Fatalf("M6 upgrade: %q %q %q %q: %v", id, other, live, draft, err)
		}
		original = id
	}
}

func TestRefuseAmbiguousTemplateUpgrade(t *testing.T) {
	for _, setup := range []string{
		"INSERT INTO project_templates(template_name,template_id) VALUES('demo','invalid')",
		"INSERT INTO project_templates(template_name,template_id) VALUES('" + uuid.NewString() + "','" + uuid.NewString() + "')",
		`INSERT INTO servers(id,name,host,username,auth_type,ssh_secret,created_at,updated_at) VALUES('s','s','host','u','password','test','','');
INSERT INTO workloads(id,server_id,template_name,slug,name,type,spec_json,desired_state,created_at,updated_at,template_identity)
VALUES('w','s','existing','slug','test','binary','{}','running','','','migrating')`,
	} {
		path := filepath.Join(t.TempDir(), "v4.db")
		db, err := sql.Open("sqlite", path)
		if err != nil {
			t.Fatal(err)
		}
		if _, err = db.Exec(baseline + projectRuntimeSchema + lifecycleSchema + "INSERT INTO project_templates(template_name) VALUES('existing');" + templateIdentitySchema + setup); err != nil {
			t.Fatal(err)
		}
		if err = db.Close(); err != nil {
			t.Fatal(err)
		}
		if upgraded, err := Open(t.Context(), path); err == nil {
			upgraded.Close()
			t.Fatal("unsafe template upgrade")
		}
		db, err = sql.Open("sqlite", path)
		if err != nil {
			t.Fatal(err)
		}
		var version int
		if err = db.QueryRow("SELECT schema_version FROM stackpier_metadata").Scan(&version); err != nil || version != 4 {
			t.Fatal(version, err)
		}
		db.Close()
	}
}
