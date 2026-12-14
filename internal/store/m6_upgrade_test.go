package store

import (
	"database/sql"
	"path/filepath"
	"testing"
)

func TestM6TemplateDatabaseUpgrade(t *testing.T) {
	for _, schema := range []string{baseline, baseline + projectRuntimeSchema} {
		checkM6Upgrade(t, schema)
	}
}
func checkM6Upgrade(t *testing.T, schema string) {
	path := filepath.Join(t.TempDir(), "previous.db")
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = db.Exec(schema + `INSERT INTO project_templates(template_name) VALUES('existing')`); err != nil {
		t.Fatal(err)
	}
	if err = db.Close(); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		upgraded, err := Open(t.Context(), path)
		if err != nil {
			t.Fatal(err)
		}
		var n int
		err = upgraded.QueryRow(`SELECT count(*) FROM project_templates, stackpier_metadata WHERE template_name='existing' AND schema_version=3`).Scan(&n)
		upgraded.Close()
		if err != nil || n != 1 {
			t.Fatalf("M6 project database not upgraded, count=%d error=%v", n, err)
		}
	}
}
