package backup

import (
	"database/sql"
	"os"
	"testing"

	_ "modernc.org/sqlite"
)

func TestBackupLibrarySchema(t *testing.T) {
	db, err := sql.Open("sqlite", ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	ddl, err := os.ReadFile("../store/backup_library.sql")
	if err != nil {
		t.Fatal(err)
	}
	if _, err = db.Exec(string(ddl)); err != nil {
		t.Fatal(err)
	}
	for i, query := range []string{
		"INSERT INTO backup_refs(holder_kind,holder_id,backup_id) VALUES('restore','holder','backup')",
		"INSERT INTO workload_backups(id,attempt_id,source_kind,template_id,version,format,format_version,saved_at,manifest_digest,size_bytes,status,metadata_json) VALUES(?, 'attempt','workload','template',1,'data',1,'2026-12-15T12:34:00Z',lower(hex(zeroblob(32))),1,'available','{}')",
	} {
		var args []any
		if i == 1 {
			args = []any{"backup"}
		}
		if _, err = db.Exec(query, args...); err != nil {
			t.Fatal(err)
		}
		if len(args) > 0 {
			args[0] = "second"
		}
		if _, err = db.Exec(query, args...); err == nil {
			t.Fatal("accepted duplicate binding")
		}
	}
}
