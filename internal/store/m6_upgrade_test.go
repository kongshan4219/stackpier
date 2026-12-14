package store

import (
	"database/sql"
	"path/filepath"
	"testing"

	"github.com/google/uuid"
)

func TestM6TemplateDatabaseUpgrade(t *testing.T) {
	for _, schema := range []string{baseline, baseline + projectRuntimeSchema, baseline + projectRuntimeSchema + lifecycleSchema} {
		checkM6Upgrade(t, schema)
	}
}
func checkM6Upgrade(t *testing.T, schema string) {
	path := filepath.Join(t.TempDir(), "previous.db")
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = db.Exec(schema + `INSERT INTO project_templates(template_name) VALUES('existing'),('second');
INSERT INTO servers(id,name,host,username,auth_type,ssh_secret,created_at,updated_at) VALUES('s','s','host','u','password','test','','');
INSERT INTO workloads(id,server_id,template_name,slug,name,type,spec_json,desired_state,created_at,updated_at,remote_touched)
 VALUES('live','s','existing','live','a','binary','{}','running','','',1),('draft','s','existing','draft','b','binary','{}','running','','',0)`); err != nil {
		t.Fatal(err)
	}
	if err = db.Close(); err != nil {
		t.Fatal(err)
	}
	var original string
	for range 2 {
		upgraded, err := Open(t.Context(), path)
		if err != nil {
			t.Fatal(err)
		}
		var id, other, live, draft string
		err = upgraded.QueryRow(`SELECT a.template_id,b.template_id,l.template_identity,d.template_identity
 FROM project_templates a,project_templates b,workloads l,workloads d,stackpier_metadata
 WHERE a.template_name='existing' AND b.template_name='second' AND l.id='live' AND d.id='draft' AND schema_version=4`).Scan(&id, &other, &live, &draft)
		upgraded.Close()
		if err != nil || uuid.Validate(id) != nil || uuid.Validate(other) != nil || id == other || original != "" && original != id || live != "legacy" || draft != "uuid" {
			t.Fatalf("M6 upgrade: %q %q %q %q: %v", id, other, live, draft, err)
		}
		original = id
	}
}
