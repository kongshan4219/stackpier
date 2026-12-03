package workload_test

import (
	"context"
	"database/sql"
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"github.com/kongshan4219/stackpier/internal/apperr"
	"github.com/kongshan4219/stackpier/internal/server"
	"github.com/kongshan4219/stackpier/internal/task"
	"github.com/kongshan4219/stackpier/internal/workload"
)

func TestM4ComposeGuardFailureObservesPublishedProject(t *testing.T) {
	for _, scenario := range []string{task.ActionDeploy, task.ActionStart, task.ActionRemove, "unsupported candidate view", "cannot exclude automatic removal", "incomplete local volume list", "replaced Engine"} {
		t.Run(scenario, func(t *testing.T) {
			action := scenario
			if scenario == "unsupported candidate view" {
				action = task.ActionDeploy
			}
			ctx := t.Context()
			h := newM4Harness(t, 1)
			seedM4Server(t, h.db, "fixture", server.StatusOnline)
			w, err := h.svc.Create(ctx, workload.CreateInput{ServerID: "fixture", Slug: "web", Name: "Web", Type: workload.TypeDockerCompose,
				Spec: json.RawMessage(`{"compose_yaml":"services: {web: {image: example}}"}`)})
			if err != nil {
				t.Fatal(err)
			}
			run := func(action string, purge *bool) task.Task {
				t.Helper()
				q, err := h.ops.Enqueue(ctx, w.ID, action, purge)
				if err != nil {
					t.Fatal(err)
				}
				return waitM4Task(t, h.tasks, q.ID)
			}
			if first := run(task.ActionDeploy, nil); first.Status != task.StatusSucceeded {
				t.Fatalf("fixture deployment: %s/%s", first.Status, first.ErrorCode)
			}
			const stale = "2001-01-01T00:00:00+08:00"
			if _, err := h.db.Exec(`UPDATE workloads SET config_revision=2,last_synced_at=? WHERE id=?`, stale, w.ID); err != nil {
				t.Fatal(err)
			}
			want := workload.ObservedStateRunning
			wantCode := apperr.CodeValidationError
			var requests []string // expected post-down inventory up to the veto
			if scenario == "unsupported candidate view" {
				if _, err := h.db.Exec(`UPDATE workloads SET spec_json=? WHERE id=?`, `{"compose_yaml":"include: [{path: extra.yaml, project_directory: outside}]\nservices: {}"}`, w.ID); err != nil {
					t.Fatal(err)
				}
			}
			h.remote.mu.Lock()
			switch scenario {
			case "cannot exclude automatic removal":
				action = task.ActionRemove
				h.remote.containerList = "incomplete-id"
			case task.ActionDeploy:
				h.remote.candidateModel = `{"services":{"web":{"image":"example"}},"volumes":{"a":{"name":"v"},"b":{"name":"v","external":true}}}`
			case task.ActionStart:
				h.remote.publishedModel = `{"services":{"web":{"image":"example","volumes":[{"type":"volume","source":"v","target":"/data"}]}},"volumes":{"v":{"name":"shared","external":true}}}`
				h.remote.containerList = "incomplete-id"
			case "replaced Engine":
				h.remote.engineStreamID = "replacement"
				requests = m4BackingRequests()[:2] // version and identity only
			case "incomplete local volume list":
				h.remote.volumeWarnings = []string{"PRIVATE incomplete list"}
				requests = m4BackingRequests()
			case task.ActionRemove:
				h.remote.globalContainerList = "incomplete-id"
				wantCode = apperr.CodeDockerUnavailable // malformed all-container inventory
				delete(h.remote.composeFiles, "stackpier-web")
				requests = m4BackingRequests()[:3] // invalid survivor ID
			}
			if requests != nil {
				action, want = task.ActionRemove, workload.ObservedStateStopped
			}
			h.remote.mu.Unlock()
			h.remote.clearCommands()
			result := run(action, nil)
			got, err := h.svc.Get(ctx, w.ID)
			if err != nil || result.Status != task.StatusFailed || result.ErrorCode != wantCode {
				t.Fatalf("expected retained workload and failed/%s: err=%v task=%s/%s: %s", wantCode, err, result.Status, result.ErrorCode, result.ErrorMessage)
			}
			if requests != nil {
				h.remote.assertDirectoryInventory(t, w.ServerID, w.Slug, false, requests)
				if strings.Contains(result.Output+result.ErrorMessage, "PRIVATE") {
					t.Fatal("leaked Engine warning")
				}
			}
			if got.DeployedRevision != 1 || got.ObservedState != want || got.LastSyncedAt == nil || *got.LastSyncedAt == stale || !strings.Contains(strings.Join(h.remote.commandsFor("fixture"), "\n"), " ps -a --format json") {
				t.Fatalf("after rejection: revision=%d state=%s, want v1/%s and a fresh project observation", got.DeployedRevision, got.ObservedState, want)
			}
		})
	}
}

func TestM41RejectedUpdateObservation(t *testing.T) {
	t.Run("rejected first candidate has no published project to observe", func(t *testing.T) {
		ctx := context.Background()
		h := newM4Harness(t, 1)
		seedM4Server(t, h.db, "fixture", server.StatusOnline)
		w, err := h.svc.Create(ctx, workload.CreateInput{ServerID: "fixture", Slug: "draft", Name: "Draft", Type: workload.TypeDockerCompose,
			Spec: json.RawMessage(`{"compose_yaml":"services:\n  web:\n    image: example\n"}`)})
		if err != nil {
			t.Fatal(err)
		}
		h.remote.mu.Lock()
		h.remote.failCmdSubstr = "/resolved.json'"
		h.remote.mu.Unlock()
		attempt, err := h.ops.Enqueue(ctx, w.ID, task.ActionDeploy, nil)
		if err != nil {
			t.Fatal(err)
		}
		result := waitM4Task(t, h.tasks, attempt.ID)
		if result.Status != task.StatusFailed || result.ErrorCode != apperr.CodeValidationError {
			t.Fatalf("task = %s/%s, want failed/VALIDATION_ERROR", result.Status, result.ErrorCode)
		}
		// Draft ownership checks during deploy are legitimate. A post-rejection
		// project status lookup is not: there is no successfully published revision.
		for _, cmd := range h.remote.commandsFor("fixture") {
			if strings.Contains(cmd, "ps -a --format json") {
				t.Errorf("draft queried project status: %s", cmd)
			}
		}
		var deployed int
		var state string
		var synced sql.NullString
		if err := h.db.QueryRow(`SELECT deployed_revision, observed_state, last_synced_at FROM workloads WHERE id=?`, w.ID).Scan(&deployed, &state, &synced); err != nil {
			t.Fatal(err)
		}
		if deployed != 0 || state != workload.ObservedStateUnknown || synced.Valid {
			t.Errorf("draft revision=%d state=%s last_synced_at=%v, want 0/unknown/NULL", deployed, state, synced)
		}
	})

	for _, tc := range []struct {
		name, spec string
		failRemote bool
	}{
		{"local required", `{"compose_yaml":" "}`, false},
		{"local invalid_characters", `{"compose_yaml":"bad\u0000yaml"}`, false},
		{"remote validation followed by SSH_AUTH_FAILED", `{"compose_yaml":"services:\n  web:\n    image: example:v2\n"}`, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			h := newM4Harness(t, 1)
			seedM4Server(t, h.db, "fixture", server.StatusOnline)
			w, err := h.svc.Create(ctx, workload.CreateInput{ServerID: "fixture", Slug: "web", Name: "Web", Type: workload.TypeDockerCompose,
				Spec: json.RawMessage(`{"compose_yaml":"services:\n  web:\n    image: example:v1\n"}`)})
			if err != nil {
				t.Fatal(err)
			}
			deploy := func() task.Task {
				t.Helper()
				queued, err := h.ops.Enqueue(ctx, w.ID, task.ActionDeploy, nil)
				if err != nil {
					t.Fatal(err)
				}
				return waitM4Task(t, h.tasks, queued.ID)
			}
			if first := deploy(); first.Status != task.StatusSucceeded {
				t.Fatalf("initial deploy: %s: %s", first.ErrorCode, first.ErrorMessage)
			}
			// Seed the persisted input directly: ordinary PATCH correctly rejects
			// malformed specs before admission. Run must also handle an invalid snapshot.
			const stale = "2001-01-01T00:00:00+08:00"
			if _, err := h.db.Exec(`UPDATE workloads SET config_revision=2, spec_json=?, last_synced_at=? WHERE id=?`, tc.spec, stale, w.ID); err != nil {
				t.Fatal(err)
			}
			const ps = "-p 'stackpier-web' ps -a --format json"
			if tc.failRemote {
				h.remote.mu.Lock()
				h.remote.failCmdSubstr = "/resolved.json'"
				h.remote.transportErrSubstr = ps
				h.remote.transportErrMsg = "fixture status authentication failure"
				h.remote.mu.Unlock()
				// Verify the published-project query has a different error from deployment.
				_, err := h.ops.Sync(ctx, w.ID)
				assertAppError(t, err, http.StatusBadGateway, apperr.CodeSSHAuthFailed)
			}
			h.remote.clearCommands()
			h.remote.clearUploads()
			if result := deploy(); result.Status != task.StatusFailed || result.ErrorCode != apperr.CodeValidationError {
				t.Fatalf("task = %s/%s, want failed/VALIDATION_ERROR", result.Status, result.ErrorCode)
			}
			cmds := h.remote.commandsFor("fixture")
			if tc.failRemote {
				if !strings.Contains(strings.Join(cmds, "\n"), ps) {
					t.Error("published-project status query was not attempted")
				}
			} else if len(cmds) != 0 || len(h.remote.uploadPathsFor("fixture")) != 0 {
				t.Errorf("local validation contacted remote: %d commands, %d uploads", len(cmds), len(h.remote.uploadPathsFor("fixture")))
			}
			var state, synced string
			var configRev, deployedRev int
			if err := h.db.QueryRow(`SELECT config_revision,deployed_revision,observed_state,last_synced_at FROM workloads WHERE id=?`, w.ID).Scan(&configRev, &deployedRev, &state, &synced); err != nil {
				t.Fatal(err)
			}
			if configRev != 2 || deployedRev != 1 || state != workload.ObservedStateUnknown || synced != stale {
				t.Errorf("after rejection = %d/%d %s %s, want 2/1 unknown %s", configRev, deployedRev, state, synced, stale)
			}
		})
	}
}
