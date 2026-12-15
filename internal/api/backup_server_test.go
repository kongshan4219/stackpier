package api_test

import (
	"encoding/json"
	"testing"
)

func TestServerDeletionBackupClaims(t *testing.T) {
	b := binaryFixture(t)
	prior := b.confirmation(true)
	if _, err := b.db.Exec("INSERT INTO backup_claims(workload_id,server_id,operation_id,reason) VALUES('w1','s','a1','dispatched')"); err != nil {
		t.Fatal(err)
	}
	b.call("DELETE", "servers/s", prior, 409)
	b.call("DELETE", "servers/s", b.confirmation(false), 409)
	current := b.confirmation(true)
	b.call("DELETE", "servers/s", current, 409)
	var request map[string]any
	if err := json.Unmarshal([]byte(current), &request); err != nil {
		t.Fatal(err)
	}
	request["confirm_abandon_backups"] = true
	raw, _ := json.Marshal(request)
	if _, err := b.db.Exec("CREATE TRIGGER reject_delete BEFORE DELETE ON servers BEGIN SELECT RAISE(ABORT,'fixture'); END"); err != nil {
		t.Fatal(err)
	}
	failed := b.call("DELETE", "servers/s", string(raw), 202)
	if r := b.waitOperation("server-deletions/" + failed["operation_id"].(string)); r["status"] != "failed" {
		t.Fatal(r)
	}
	var held int
	if err := b.db.QueryRow("SELECT count(*) FROM backup_claims WHERE operation_id='a1'").Scan(&held); err != nil || held != 1 {
		t.Fatal("failed deletion released claim", held, err)
	}
	if _, err := b.db.Exec("DROP TRIGGER reject_delete"); err != nil {
		t.Fatal(err)
	}
	request["delete_token"] = b.call("POST", "servers/s/delete-preview", "", 200)["delete_token"]
	raw, _ = json.Marshal(request)
	result := b.call("DELETE", "servers/s", string(raw), 202)
	receipt := b.waitOperation("server-deletions/" + result["operation_id"].(string))
	if receipt["result"] != "records_only" {
		t.Fatal(receipt)
	}
	var left, audit, pending int
	if err := b.db.QueryRow(`SELECT (SELECT count(*) FROM backup_claims),(SELECT count(*) FROM backup_events WHERE kind='server_destroyed'),
	 (SELECT count(*) FROM backup_abandonments WHERE operation_id='a1' AND workload_id='w1' AND server_id='s')`).Scan(&left, &audit, &pending); err != nil || left != 0 || audit != 1 || pending != 1 {
		t.Fatal(left, audit, pending, err)
	}
}
