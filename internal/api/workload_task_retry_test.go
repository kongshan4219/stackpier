package api_test

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"testing"

	"github.com/kongshan4219/stackpier/internal/apperr"
	"github.com/kongshan4219/stackpier/internal/task"
)

func runWorkflowTask(t *testing.T, e *m4APIEnv, id, action, status string) task.Task {
	t.Helper()
	done, _ := e.waitTask(t, e.enqueueAction(t, id, action, "").ID, status)
	return done
}

func assertWorkflowFailure(t *testing.T, done task.Task, step string) {
	t.Helper()
	if done.ErrorCode != apperr.CodeInternalError || !strings.Contains(done.ErrorMessage, step) {
		t.Fatalf("%s: got %s: %q, want INTERNAL_ERROR identifying %q", done.Action, done.ErrorCode, done.ErrorMessage, step)
	}
}

func assertWorkflowRevision(t *testing.T, e *m4APIEnv, id string, config, deployed int, state string) {
	t.Helper()
	w := e.getWorkload(t, id)
	if w.ConfigRevision != config || w.DeployedRevision != deployed || w.HasPendingChanges != (config != deployed) || w.ObservedState != state {
		t.Fatalf("%s: config/deployed=%d/%d pending=%t state=%s; want %d/%d, %s", w.Slug, w.ConfigRevision, w.DeployedRevision, w.HasPendingChanges, w.ObservedState, config, deployed, state)
	}
}

func TestBinaryPartialRedeployProtectsAttemptedConfigPathsUntilRetry(t *testing.T) {
	e := setupM4APIEnv(t)
	s := e.createServer(t, "build", "localhost", "root", false)
	a := e.uploadArtifact(t, "fixture binary")
	spec := func(shared, other string) string {
		return fmt.Sprintf(`{"artifact_id":%q,"config_files":[{"path":"app.conf","content":%q},{"path":%q,"content":"extra"}]}`, a.ID, shared, other)
	}
	w := e.createWorkload(t, fmt.Sprintf(`{"server_id":%q,"slug":"app","name":"App","type":"binary","spec":%s}`, s.ID, spec("v1", "old.conf")))
	checkPaths := func(want ...string) {
		t.Helper()
		var raw string
		var touched bool
		if err := e.db.QueryRow(`SELECT deployed_config_paths_json,remote_touched FROM workloads WHERE id=?`, w.ID).Scan(&raw, &touched); err != nil {
			t.Fatal(err)
		}
		var got []string
		if err := json.Unmarshal([]byte(raw), &got); err != nil {
			t.Fatal(err)
		}
		slices.Sort(got)
		if !touched || !slices.Equal(got, want) {
			t.Fatalf("remote_touched=%t, protected config paths=%q, want %q", touched, got, want)
		}
	}
	checkFile := func(name, want string) {
		t.Helper()
		f, ok := e.host.installedFile(s.ID, "/opt/stackpier/workloads/app/"+name)
		if !ok || f.Content != want {
			t.Fatalf("%s: exists=%t content=%q, want %q", name, ok, f.Content, want)
		}
	}
	runWorkflowTask(t, e, w.ID, "deploy", "succeeded")
	checkPaths("app.conf", "old.conf")
	rec := doJSONRequest(t, e.handler, http.MethodPatch, workloadsURL+"/"+w.ID, m4TestMasterKey, `{"spec":`+spec("v2", "new.conf")+`}`)
	decodeWorkloadData(t, rec, http.StatusOK)
	checkFile("app.conf", "v1")
	checkPaths("app.conf", "old.conf")

	// First candidate file installed, second install rejected. Neither the old
	// footprint alone nor the candidate alone is safe evidence for deletion.
	e.host.setFailure("/cfg-1'", "fixture write failed")
	failed := runWorkflowTask(t, e, w.ID, "deploy", "failed")
	assertWorkflowFailure(t, failed, "install config file")
	assertWorkflowRevision(t, e, w.ID, 2, 1, "running")
	checkPaths("app.conf", "new.conf", "old.conf")
	checkFile("app.conf", "v2")
	checkFile("old.conf", "extra")
	if _, ok := e.host.installedFile(s.ID, "/opt/stackpier/workloads/app/new.conf"); ok {
		t.Fatal("failed install published new.conf")
	}
	if active, _, _ := e.host.stageStats(); active != 0 {
		t.Fatal("failed redeploy left an active staging directory")
	}

	// Even if all remote writes now succeed, losing the SQL receipt for the
	// new footprint must roll back the revision and preserve the same union.
	e.host.setFailure("", "")
	if _, err := e.db.Exec(`CREATE TRIGGER reject_paths BEFORE UPDATE OF deployed_config_paths_json ON workloads
		WHEN NEW.deployed_revision=2 AND NEW.deployed_config_paths_json IS NOT NULL
		BEGIN SELECT RAISE(ABORT,'cannot persist config paths'); END`); err != nil {
		t.Fatal(err)
	}
	failed = runWorkflowTask(t, e, w.ID, "deploy", "failed")
	assertWorkflowFailure(t, failed, "cannot persist config paths")
	assertWorkflowRevision(t, e, w.ID, 2, 1, "running")
	checkFile("new.conf", "extra")
	checkPaths("app.conf", "new.conf", "old.conf")

	if _, err := e.db.Exec(`DROP TRIGGER reject_paths`); err != nil {
		t.Fatal(err)
	}
	runWorkflowTask(t, e, w.ID, "deploy", "succeeded")
	assertWorkflowRevision(t, e, w.ID, 2, 2, "running")
	checkPaths("app.conf", "new.conf")
	checkFile("app.conf", "v2")
	checkFile("new.conf", "extra")
}

func TestSystemdControlFailureAndRetryWithPendingRevision(t *testing.T) {
	for _, tc := range []struct{ kind, spec, on, off, unit, stop, start string }{
		{"systemd_service", `{"exec_start":"/bin/true"}`, "running", "stopped", "stackpier-job.service", "stop", "start"},
		{"systemd_timer", `{"exec_start":"/bin/true","schedule_type":"on_calendar","schedule":"hourly"}`, "enabled", "disabled", "stackpier-job.timer", "disable --now", "enable --now"},
	} {
		t.Run(tc.kind, func(t *testing.T) {
			e := setupM4APIEnv(t)
			s := e.createServer(t, "host", "localhost", "root", false)
			w := e.createWorkload(t, fmt.Sprintf(`{"server_id":%q,"type":%q,"spec":%s,"name":"job","slug":"job"}`, s.ID, tc.kind, tc.spec))
			runWorkflowTask(t, e, w.ID, "deploy", "succeeded")
			rec := doJSONRequest(t, e.handler, http.MethodPatch, workloadsURL+"/"+w.ID, m4TestMasterKey, `{"env":{"VERSION":"pending-v2"}}`)
			decodeWorkloadData(t, rec, http.StatusOK)
			e.host.resetUploadCount(s.ID)
			checkAction := func(action, unit string) {
				t.Helper()
				e.host.mu.Lock()
				defer e.host.mu.Unlock()
				want := []string{action + " " + s.ID + "/" + unit}
				if !slices.Equal(e.host.unitActions, want) {
					t.Fatalf("remote unit actions: got %v, want %v", e.host.unitActions, want)
				}
			}

			// Stop was refused: the prior observation remains true. A retry must
			// actually stop the managed unit without deploying the pending edit.
			e.host.setFailure(fmt.Sprintf("systemctl %s -- '%s'", tc.stop, tc.unit), "fixture refused stop")
			failed := runWorkflowTask(t, e, w.ID, "stop", "failed")
			assertWorkflowFailure(t, failed, "systemctl "+tc.stop)
			assertWorkflowRevision(t, e, w.ID, 2, 1, tc.on)
			e.host.setFailure("", "")
			runWorkflowTask(t, e, w.ID, "stop", "succeeded")
			assertWorkflowRevision(t, e, w.ID, 2, 1, tc.off)

			if tc.kind == "systemd_timer" {
				// trigger while disabled runs only the paired service, even on retry.
				const trigger = "systemctl start -- 'stackpier-job.service'"
				e.host.setFailure(trigger, "oneshot exited nonzero")
				failed := runWorkflowTask(t, e, w.ID, "trigger", "failed")
				assertWorkflowFailure(t, failed, "systemctl start")
				if !strings.Contains(failed.Output, "oneshot exited nonzero") {
					t.Fatalf("missing oneshot failure reason: %q", failed.Output)
				}
				assertWorkflowRevision(t, e, w.ID, 2, 1, tc.off)
				e.host.setFailure("", "")
				e.host.clearCommands()
				runWorkflowTask(t, e, w.ID, "trigger", "succeeded")
				assertWorkflowRevision(t, e, w.ID, 2, 1, tc.off)
				checkAction("start", "stackpier-job.service")
			}

			// Start actually succeeded; only its status query failed. The failure
			// refresh must publish the live state, not invent a failed/stopped unit.
			e.host.setFailure("systemctl show -p LoadState", "fixture status read failed")
			failed = runWorkflowTask(t, e, w.ID, "start", "failed")
			assertWorkflowFailure(t, failed, "systemctl show")
			assertWorkflowRevision(t, e, w.ID, 2, 1, tc.on)
			e.host.setFailure("", "")
			e.host.clearCommands()
			runWorkflowTask(t, e, w.ID, "start", "succeeded")
			assertWorkflowRevision(t, e, w.ID, 2, 1, tc.on)
			checkAction(tc.start, tc.unit)
			if n := e.host.uploadCountFor(s.ID); n != 0 {
				t.Fatalf("uploads during control actions=%d, want none", n)
			}
		})
	}
}

func TestTimerRemoveRetryAfterUnitDeletion(t *testing.T) {
	e := setupM4APIEnv(t)
	s := e.createServer(t, "host", "localhost", "root", false)
	create := func(slug string) string {
		t.Helper()
		w := e.createWorkload(t, fmt.Sprintf(`{"server_id":%q,"name":%q,"slug":%q,"type":"systemd_timer","spec":{"script_content":%q,"schedule_type":"on_calendar","schedule":"hourly"}}`, s.ID, slug, slug, "echo "+slug+"\n"))
		runWorkflowTask(t, e, w.ID, "deploy", "succeeded")
		return w.ID
	}
	id := create("job")
	neighbor := create("job-other")
	files := func(slug string) []string {
		unit, dir := "/etc/systemd/system/stackpier-"+slug, "/opt/stackpier/workloads/"+slug
		return []string{unit + ".timer", unit + ".service", dir + "/.env", dir + "/run.sh"}
	}
	neighborFiles := map[string]m4InstalledFile{}
	for _, p := range files("job-other") {
		f, ok := e.host.installedFile(s.ID, p)
		if !ok {
			t.Fatalf("missing control file %s", p)
		}
		neighborFiles[p] = f
	}
	e.host.setFailure("systemctl daemon-reload", "fixture reload refused")
	failed := runWorkflowTask(t, e, id, "remove", "failed")
	assertWorkflowFailure(t, failed, "systemctl daemon-reload")
	assertWorkflowRevision(t, e, id, 1, 1, "unknown")
	if failed.WorkloadID == nil || *failed.WorkloadID != id {
		t.Fatal("failed cleanup lost its workload record")
	}
	for _, p := range files("job") {
		_, ok := e.host.installedFile(s.ID, p)
		if ok != strings.HasPrefix(p, "/opt/stackpier/workloads/job/") {
			t.Fatalf("after failed reload: %s exists=%t; want units absent but working files retained", p, ok)
		}
	}

	e.host.setFailure("", "")
	retry := runWorkflowTask(t, e, id, "remove", "succeeded")
	var found string
	if err := e.db.QueryRow(`SELECT id FROM workloads WHERE id=?`, id).Scan(&found); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("removed workload still present or lookup failed: id=%q err=%v", found, err)
	}
	// Both historical receipts survive the successful delete, with their own outcomes.
	for _, attempt := range []task.Task{failed, retry} {
		history, raw := e.waitTask(t, attempt.ID, attempt.Status)
		payload, _ := raw["payload_json"].(map[string]any)
		if history.WorkloadID != nil || payload["workload_slug"] != "job" || payload["config_revision"] != float64(1) || history.ErrorMessage != attempt.ErrorMessage {
			t.Fatalf("cleanup history lost after retry: %+v", history)
		}
	}
	for _, p := range files("job") {
		if _, ok := e.host.installedFile(s.ID, p); ok {
			t.Fatalf("retry left %s", p)
		}
	}
	for p, before := range neighborFiles {
		if after, ok := e.host.installedFile(s.ID, p); !ok || after != before {
			t.Fatalf("cleanup changed neighboring timer file %s", p)
		}
	}
	// A stored observation alone would not catch collateral disablement.
	synced := decodeWorkloadData(t, doJSONRequest(t, e.handler, http.MethodPost, workloadsURL+"/"+neighbor+"/sync", m4TestMasterKey, ""), http.StatusOK)
	if synced.ObservedState != "enabled" || synced.DeployedRevision != 1 {
		t.Fatalf("neighbor after cleanup: state=%q deployed=%d", synced.ObservedState, synced.DeployedRevision)
	}
}
