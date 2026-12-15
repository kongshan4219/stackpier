package api

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/kongshan4219/stackpier/internal/store"
)

func TestUpgradeExcludesBackupWorkers(t *testing.T) {
	root := t.TempDir()
	db, err := store.Open(t.Context(), filepath.Join(root, "state.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	u := NewSystemUpdates(db, root)
	leave, ok := u.EnterBackup()
	if !ok {
		t.Fatal("healthy scheduler blocked")
	}
	if u.gate.TryLock() {
		t.Fatal("update admitted behind running scheduler")
	}
	leave()
	u.gate.Lock()
	if _, ok := u.EnterBackup(); ok {
		t.Fatal("dispatch during update")
	}
	u.gate.Unlock()
	if err = os.WriteFile(filepath.Join(root, ".pending-upgrade"), []byte("marker"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, ok := u.EnterBackup(); ok {
		t.Fatal("dispatch during installer checks")
	}
	if _, err = db.Exec("INSERT INTO backup_claims(workload_id,operation_id,server_id,reason) VALUES('w','op','s','cleanup')"); err != nil {
		t.Fatal(err)
	}
	if err = u.checkIdle(t.Context()); err == nil {
		t.Fatal("rollback while remote cleanup unresolved")
	}
}
