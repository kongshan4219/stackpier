package filegate_test

import (
	"errors"
	"path/filepath"
	"testing"

	"github.com/kongshan4219/stackpier/internal/apperr"
	"github.com/kongshan4219/stackpier/internal/filegate"
	"github.com/kongshan4219/stackpier/internal/store"
	"github.com/kongshan4219/stackpier/internal/task"
)

func TestAdmissionBothDirections(t *testing.T) {
	ctx := t.Context()
	db, err := store.Open(ctx, filepath.Join(t.TempDir(), "gate.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	tasks := task.NewService(db, nil)
	tasks.UseProjectTemplates()
	busy := func(err error) {
		t.Helper()
		var app *apperr.AppError
		if !errors.As(err, &app) || app.Code != apperr.CodeWorkloadBusy {
			t.Fatalf("expected WORKLOAD_BUSY, got %v", err)
		}
	}
	unlock, err := filegate.Acquire(ctx, db, "s", "w")
	if err != nil {
		t.Fatal(err)
	}
	defer unlock()
	for _, action := range []string{task.ActionDeploy, task.ActionBackup, task.ActionRemove} {
		_, err = tasks.Enqueue(ctx, task.EnqueueRequest{ServerID: "s", WorkloadID: "w", Action: action})
		busy(err)
	}
	if err = filegate.Check(db, "s", "other"); err != nil {
		t.Fatal(err)
	}
	if _, err = db.Exec("INSERT INTO backup_claims(workload_id,server_id,operation_id,reason) VALUES('other','s','owner','prepared')"); err != nil {
		t.Fatal(err)
	}
	_, err = filegate.Acquire(ctx, db, "s", "other")
	busy(err)
	_, err = filegate.Acquire(ctx, db, "s", "")
	busy(err)
	release, err := filegate.Acquire(ctx, db, "other", "")
	if err != nil {
		t.Fatal(err)
	}
	busy(filegate.Check(db, "other", "any"))
	release()
	if err = filegate.Check(db, "other", "any"); err != nil {
		t.Fatal(err)
	}
}
