package api_test

import (
	"fmt"
	"net/http"
	"strings"
	"testing"

	"github.com/kongshan4219/stackpier/internal/apperr"
	"github.com/kongshan4219/stackpier/internal/task"
	"github.com/kongshan4219/stackpier/internal/workload"
)

func TestM41RejectedUpdateObservation(t *testing.T) {
	const stale = "2001-01-01T00:00:00+08:00"
	for _, tc := range []struct {
		name, failCommand, state string
	}{
		{"published project running", "/resolved.json'", workload.ObservedStateRunning},
		{"published model unreadable", " config --format json", workload.ObservedStateUnknown},
		{"offline", "/resolved.json'", workload.ObservedStateServerOffline},
	} {
		t.Run(tc.name, func(t *testing.T) {
			env := setupM4APIEnv(t)
			srv := env.createServer(t, "fixture", "127.0.0.1", "root", false)
			env.probeServerOK(t, srv.ID)
			w := env.createWorkload(t, fmt.Sprintf(`{"server_id":%q,"slug":"app","name":"App","type":"docker_compose","spec_json":{"compose_yaml":"services:\n  app:\n    image: example:v1\n"}}`, srv.ID))
			deploy := func(status string) task.Task {
				t.Helper()
				result, _ := env.waitTask(t, env.enqueueAction(t, w.ID, task.ActionDeploy, "").ID, status)
				return result
			}
			deploy(task.StatusSucceeded)
			if v1 := env.getWorkload(t, w.ID); v1.ObservedState != workload.ObservedStateRunning || v1.DeployedRevision != 1 || v1.LastSyncedAt == nil {
				t.Fatal("v1 did not deploy and observe the running project")
			}
			rec := doJSONRequest(t, env.handler, http.MethodPatch, workloadsURL+"/"+w.ID, m4TestMasterKey, `{"spec_json":{"compose_yaml":"services:\n  app:\n    image: example:v2\n"}}`)
			decodeWorkloadData(t, rec, http.StatusOK)
			// Timestamps have second resolution; make a spurious write visible without sleeping.
			if _, err := env.db.Exec(`UPDATE workloads SET last_synced_at=? WHERE id=?`, stale, w.ID); err != nil {
				t.Fatal(err)
			}
			if tc.state == workload.ObservedStateServerOffline {
				env.host.setProbeOffline(srv.ID, true)
				rec := doJSONRequest(t, env.handler, http.MethodPost, "/api/v1/servers/"+srv.ID+"/probe", m4TestMasterKey, "")
				decodeAPIError(t, rec, http.StatusBadGateway, apperr.CodeSSHConnectFailed)
			}
			env.host.clearCommands()
			env.host.setFailure(tc.failCommand, "fixture config rejection")
			if result := deploy(task.StatusFailed); result.ErrorCode != apperr.CodeValidationError {
				t.Fatalf("failed deployment error = %s: %s", result.ErrorCode, result.ErrorMessage)
			}
			cmds := strings.Join(env.host.commandsFor(srv.ID), "\n")
			readPublished := strings.Contains(cmds, "-f '/opt/stackpier/workloads/app/compose.yaml'")
			queriedPS := strings.Contains(cmds, "-p 'stackpier-app' ps -a --format json")
			if readPublished != (tc.state != workload.ObservedStateServerOffline) || queriedPS != (tc.state == workload.ObservedStateRunning) {
				t.Errorf("after rejection: read published model=%t, queried project ps=%t", readPublished, queriedPS)
			}
			got := env.getWorkload(t, w.ID)
			var state, synced string
			if err := env.db.QueryRow(`SELECT observed_state,last_synced_at FROM workloads WHERE id=?`, w.ID).Scan(&state, &synced); err != nil {
				t.Fatal(err)
			}
			if got.ConfigRevision != 2 || got.DeployedRevision != 1 || !got.HasPendingChanges || got.ObservedState != tc.state || state != tc.state {
				t.Errorf("HTTP revision %d/%d, pending=%t, HTTP/SQLite states %s/%s; want 2/1, pending, %s", got.ConfigRevision, got.DeployedRevision, got.HasPendingChanges, got.ObservedState, state, tc.state)
			}
			assertWorkloadShanghaiRFC3339(t, "SQLite last_synced_at", synced)
			if got.LastSyncedAt == nil || *got.LastSyncedAt != synced {
				t.Error("HTTP last_synced_at does not match SQLite")
			}
			if tc.state == workload.ObservedStateRunning {
				if synced <= stale {
					t.Errorf("successful observation did not advance last_synced_at: %q", synced)
				}
			} else if synced != stale {
				t.Errorf("without an observation last_synced_at changed from %q to %q", stale, synced)
			}
			if tc.state == workload.ObservedStateServerOffline {
				// A subsequent offline sync must not turn task completion into a fresh observation either.
				rec := doJSONRequest(t, env.handler, http.MethodPost, workloadsURL+"/"+w.ID+"/sync", m4TestMasterKey, "")
				offline := decodeWorkloadData(t, rec, http.StatusOK)
				if offline.ObservedState != tc.state || offline.LastSyncedAt == nil || *offline.LastSyncedAt != stale {
					t.Error("offline sync did not retain server_offline and the previous remote observation time")
				}
			}
		})
	}
}
