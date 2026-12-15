package workload

import (
	"database/sql"
	"os"
	"testing"

	_ "modernc.org/sqlite"
)

func TestBackupWorkloadExclusionAndRemoval(t *testing.T) {
	db, err := sql.Open("sqlite", ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	db.SetMaxOpenConns(1)
	ddl, err := os.ReadFile("../store/backup_workload.sql")
	if err != nil {
		t.Fatal(err)
	}
	if _, err = db.Exec(`PRAGMA foreign_keys=ON; CREATE TABLE backup_refs(holder_kind,holder_id); CREATE TABLE workloads(id TEXT PRIMARY KEY); CREATE TABLE project_templates(template_id TEXT PRIMARY KEY); INSERT INTO workloads VALUES('w1'),('w2');` + string(ddl)); err != nil {
		t.Fatal(err)
	}
	if _, err = db.Exec("INSERT INTO backup_claims(workload_id,operation_id,server_id,reason,exporting) VALUES('w1','op1','host','export',1)"); err != nil {
		t.Fatal(err)
	}
	for _, test := range []string{"'w2','op2','host','export',1", "'w1','op2','other','restore',0"} {
		if _, err = db.Exec("INSERT INTO backup_claims(workload_id,operation_id,server_id,reason,exporting) VALUES(" + test + ")"); err == nil {
			t.Fatalf("concurrent claim accepted %s", test)
		}
	}
	if _, err = db.Exec(`INSERT INTO backup_publications(workload_id,version,revision,task_id,release_digest,spec_json,env_json,desired_state) VALUES('w1',3,1,'t','abc','{}','{}','running'); DELETE FROM workloads WHERE id='w1'`); err != nil {
		t.Fatal(err)
	}
	var pubs, claims int
	if err = db.QueryRow("SELECT (SELECT count(*) FROM backup_publications), (SELECT count(*) FROM backup_claims)").Scan(&pubs, &claims); err != nil || pubs != 0 || claims != 1 {
		t.Fatalf("publications=%d claims=%d err=%v", pubs, claims, err)
	}
}
