package workload_test

import (
	"strings"
	"testing"

	"github.com/kongshan4219/stackpier/internal/apperr"
	"github.com/kongshan4219/stackpier/internal/task"
	"github.com/kongshan4219/stackpier/internal/workload"
)

func TestComposeCompletionFailure(t *testing.T) {
	const previousSync = "2001-01-01T00:00:00+08:00"
	for _, tc := range []struct{ name, action, reject, state, mutation string }{
		{"post-deploy mount write", task.ActionDeploy, `BEFORE INSERT ON docker_volume_mount_scans WHEN (SELECT deployed_revision FROM workloads WHERE id=NEW.workload_id)=2`, workload.ObservedStateRunning, " up -d "},
		{"deploy bindings", task.ActionDeploy, `BEFORE INSERT ON compose_deployed_volume_bindings`, workload.ObservedStateRunning, " up -d "},
		{"deploy succeeded receipt", task.ActionDeploy, `BEFORE INSERT ON docker_volume_roles WHEN NEW.role='managed'`, workload.ObservedStateRunning, " up -d "},
		{"final delete", task.ActionRemove, `BEFORE DELETE ON workloads`, workload.ObservedStateUnknown, " down --remove-orphans"},
		{"remove terminal write", task.ActionRemove, `BEFORE UPDATE OF status ON tasks WHEN NEW.status='succeeded'`, workload.ObservedStateUnknown, " down --remove-orphans"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := newComposeHistory(t, historyV2, 0)
			managed := strings.Replace(historyV1, `,"external":true`, "", 1)
			f.patch(t, managed)
			if _, err := f.db.Exec(`UPDATE workloads SET last_synced_at=? WHERE id=?`, previousSync, f.w.ID); err != nil {
				t.Fatal(err)
			}
			if _, err := f.db.Exec(`CREATE TRIGGER reject_completion ` + tc.reject + ` BEGIN SELECT RAISE(ABORT,'fixture completion rejected'); END`); err != nil {
				t.Fatal(err)
			}
			var done task.Task
			if tc.action == task.ActionDeploy {
				done = f.deploy(t, managed)
			} else {
				done = f.action(t, tc.action, nil)
			}
			if done.Status != task.StatusFailed || done.FinishedAt == nil || done.WorkloadID == nil || *done.WorkloadID != f.w.ID || done.ErrorCode != apperr.CodeInternalError || !strings.Contains(done.ErrorMessage, "fixture completion rejected") {
				t.Fatalf("unexpected terminal task: %+v", done)
			}
			w, err := f.svc.Get(t.Context(), f.w.ID)
			if err != nil {
				t.Fatal(err)
			}
			if w.ObservedState != tc.state || w.LastSyncedAt == nil || *w.LastSyncedAt != previousSync || w.ConfigRevision != 2 || w.DeployedRevision != 1 {
				t.Errorf("after failed completion: state=%s synced=%v revisions=%d/%d", w.ObservedState, w.LastSyncedAt, w.ConfigRevision, w.DeployedRevision)
			}
			var inputs, bindings, roles int
			if err := f.db.QueryRow(`SELECT (SELECT count(*) FROM task_executions WHERE task_id=?),
				(SELECT count(*) FROM compose_deployed_volume_bindings WHERE workload_id=? AND revision=2),
				(SELECT count(*) FROM docker_volume_roles WHERE role='managed')`, done.ID, w.ID).Scan(&inputs, &bindings, &roles); err != nil || inputs != 0 || bindings != 0 || roles != 0 {
				t.Errorf("failed completion left inputs=%d bindings=%d managed roles=%d err=%v", inputs, bindings, roles, err)
			}
			commands := strings.Join(f.remote.commandsFor(w.ServerID), "\n")
			if n := strings.Count(commands, tc.mutation); n != 1 {
				t.Errorf("remote %q ran %d times; want once", tc.mutation, n)
			}
		})
	}
}
