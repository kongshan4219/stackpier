package workload_test

import (
	"encoding/json"
	"net/http"
	"slices"
	"strings"
	"testing"

	"github.com/kongshan4219/stackpier/internal/apperr"
	"github.com/kongshan4219/stackpier/internal/server"
	"github.com/kongshan4219/stackpier/internal/store"
	"github.com/kongshan4219/stackpier/internal/task"
	"github.com/kongshan4219/stackpier/internal/workload"
)

// Normalized Compose JSON is also valid YAML: the fake resolver and the actual
// Create/Patch inputs describe the same model, including the retired mount.
const (
	historyV1 = `{"services":{"web":{"image":"example:v1","volumes":[{"type":"volume","source":"data","target":"/data"}]}},"volumes":{"data":{"name":"custom-shared","external":true}}}`
	historyV2 = `{"services":{"web":{"image":"example:v2"}}}`
)

type composeHistoryFixture struct {
	*m4TestHarness
	w workload.Workload
}

// Each case owns its worker, fake Engine, data directory and SQLite database.
func newComposeHistory(t *testing.T, model string, items int) *composeHistoryFixture {
	t.Helper()
	ctx := t.Context()
	h := newM4Harness(t, 1)
	seedM4Server(t, h.db, "fixture", server.StatusOnline)
	w, err := h.svc.Create(ctx, workload.CreateInput{ServerID: "fixture", Slug: "web", Name: "Web", Type: workload.TypeDockerCompose, Spec: composeHistorySpec(t, model)})
	if err != nil {
		t.Fatal(err)
	}
	f := &composeHistoryFixture{m4TestHarness: h, w: w}
	f.deployConfirmed(t, model, 1, items)
	return f
}

func composeHistorySpec(t *testing.T, model string) json.RawMessage {
	t.Helper()
	b, err := json.Marshal(workload.DockerComposeSpec{ComposeYAML: model, PullBeforeUp: true})
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func (f *composeHistoryFixture) patch(t *testing.T, model string) {
	t.Helper()
	spec := composeHistorySpec(t, model)
	w, err := f.svc.Patch(t.Context(), f.w.ID, workload.PatchInput{Spec: &spec})
	if err != nil || w.ConfigRevision != 2 || w.DeployedRevision != 1 {
		t.Fatalf("patch: config=%d deployed=%d err=%v", w.ConfigRevision, w.DeployedRevision, err)
	}
	f.w = w
}

func newPatchedComposeHistory(t *testing.T) *composeHistoryFixture {
	t.Helper()
	f := newComposeHistory(t, historyV1, 1)
	f.checkExternalHistory(t)
	f.patch(t, historyV2)
	return f
}

func (f *composeHistoryFixture) action(t *testing.T, action string, purge *bool) task.Task {
	t.Helper()
	f.remote.clearCommands()
	q, err := f.ops.Enqueue(t.Context(), f.w.ID, action, purge)
	if err != nil {
		t.Fatalf("enqueue %s: %v", action, err)
	}
	return waitM4Task(t, f.tasks, q.ID)
}

func (f *composeHistoryFixture) deploy(t *testing.T, model string) task.Task {
	t.Helper()
	f.remote.clearUploads()
	f.remote.mu.Lock()
	f.remote.candidateModel = model
	f.remote.mu.Unlock()
	done := f.action(t, task.ActionDeploy, nil)
	if yaml, ok := f.remote.uploadedFileBySuffix(f.w.ServerID, "/compose.yaml"); !ok || yaml != model {
		t.Fatalf("deployed candidate = %q, want %q", yaml, model)
	}
	return done
}

func (f *composeHistoryFixture) deployConfirmed(t *testing.T, model string, revision, items int) string {
	t.Helper()
	done := f.deploy(t, model)
	if done.Status != task.StatusSucceeded {
		t.Fatalf("deploy v%d: %s/%s", revision, done.Status, done.ErrorMessage)
	}
	f.checkRevisions(t, revision, revision)
	f.checkAttempt(t, done.ID, revision, items, true)
	f.remote.mu.Lock()
	f.remote.publishedModel = model
	f.remote.mu.Unlock()
	return done.ID
}

func (f *composeHistoryFixture) checkRevisions(t *testing.T, config, deployed int) {
	t.Helper()
	w, err := f.svc.Get(t.Context(), f.w.ID)
	if err != nil || w.ConfigRevision != config || w.DeployedRevision != deployed {
		t.Fatalf("workload config/deployed = %d/%d, want %d/%d; err=%v", w.ConfigRevision, w.DeployedRevision, config, deployed, err)
	}
}

func (f *composeHistoryFixture) checkAttempt(t *testing.T, id string, revision, items int, confirmed bool) {
	t.Helper()
	var rev, n int
	var ack bool
	err := f.db.QueryRowContext(t.Context(), `
		SELECT revision, confirmed, count(i.logical_name) FROM compose_volume_attempts a
		LEFT JOIN compose_volume_items i USING (workload_id, attempt_id)
		WHERE a.workload_id=? AND a.attempt_id=? GROUP BY a.workload_id, a.attempt_id`, f.w.ID, id).Scan(&rev, &ack, &n)
	if err != nil || rev != revision || n != items || ack != confirmed {
		t.Fatalf("attempt %s: revision/items/confirmed = %d/%d/%t, want %d/%d/%t; err=%v", id, rev, n, ack, revision, items, confirmed, err)
	}
}

func (f *composeHistoryFixture) checkExternalHistory(t *testing.T) {
	t.Helper()
	ledger := store.NewComposeVolumeLedger(f.db, f.w.ID, "unix:///run/engine.sock", "fixture")
	s, err := ledger.Snapshot(t.Context())
	if err != nil || !s.Complete || len(s.Managed) != 0 || len(s.External) != 1 || s.External[0] != (store.ComposeVolumeInstance{ActualName: "custom-shared"}) {
		t.Fatalf("expected complete external-only history: snapshot=%+v err=%v", s, err)
	}
}

func TestComposeRetiredNameOnlyHistoryBlocksLegacyPurge(t *testing.T) {
	managed := strings.Replace(historyV1, `,"external":true`, "", 1)
	f := newComposeHistory(t, managed, 1)
	f.patch(t, historyV2)
	f.deployConfirmed(t, historyV2, 2, 0)
	// Bypass current admission to simulate a snapshot made by an older writer.
	f.remote.clearCommands()
	snapshot, err := json.Marshal(map[string]any{"Workload": f.w, "PurgeVolumes": true})
	if err != nil {
		t.Fatal(err)
	}
	q, err := f.tasks.Enqueue(t.Context(), task.EnqueueRequest{WorkloadID: f.w.ID, ServerID: f.w.ServerID, Action: task.ActionRemove, InputJSON: snapshot})
	if err != nil {
		t.Fatal(err)
	}
	done := waitM4Task(t, f.tasks, q.ID)
	if done.Status != task.StatusFailed || done.ErrorCode != apperr.CodeValidationError {
		t.Fatalf("expected unconfirmed purge: %s/%s: %s", done.Status, done.ErrorCode, done.ErrorMessage)
	}
	f.checkRevisions(t, 2, 2)
	if cmds := f.remote.commandsFor(f.w.ServerID); len(cmds) != 0 {
		t.Fatalf("legacy purge contacted the Engine: %v", cmds)
	}
}

// The last container was removed earlier. Directory checks on this Engine must
// not look up names recorded only on the old Engine.
func TestRemoveRetainsDirectoryForPreviouslyObservedBindDevice(t *testing.T) {
	f := newComposeHistory(t, historyV2, 0)
	ctx := t.Context()
	for _, tc := range []struct{ engine, volume string }{{"old-engine", "other-engine-volume"}, {"fixture", "retired-data"}} {
		if _, err := f.db.ExecContext(ctx, `UPDATE workloads SET compose_engine_id=? WHERE id=?`, tc.engine, f.w.ID); err != nil {
			t.Fatal(err)
		}
		scope := store.VolumeProject{WorkloadID: f.w.ID, ServerID: f.w.ServerID, Endpoint: "unix:///run/engine.sock", EngineID: tc.engine}
		if err := store.RecordVolumeMounts(ctx, f.db, scope, []store.VolumeMount{{ContainerID: "old-container", Name: tc.volume, Destination: "/cache"}}, "2026-12-01T10:00:00.000000000+08:00"); err != nil {
			t.Fatal(err)
		}
	}
	f.remote.mu.Lock()
	f.remote.volumeBindDevices = map[string]string{"retired-data": "/opt/stackpier/workloads/web/cache"}
	f.remote.mu.Unlock()
	done := f.action(t, task.ActionRemove, nil)
	if done.Status != task.StatusFailed || done.ErrorCode != apperr.CodeValidationError {
		t.Fatalf("remove = %s/%s: %s", done.Status, done.ErrorCode, done.ErrorMessage)
	}
	f.checkRevisions(t, 1, 1)
	cmds := strings.Join(f.remote.commandsFor(f.w.ServerID), "\n")
	f.remote.assertDirectoryInventory(t, f.w.ServerID, f.w.Slug, false, m4BackingRequests("retired-data"))
	if !strings.Contains(done.ErrorMessage, "mount references the workload directory") || strings.Contains(cmds, "other-engine-volume") {
		t.Fatal("failed to scope directory safety to observed names on the bound Engine")
	}
}

// 011 declarations are not actual mount history. Even without a backfill, a
// real local bind device vetoes directory deletion; its name is never imported.
func TestRemoveRetainsUnrecordedLocalBindData(t *testing.T) {
	for _, name := range []string{"custom-shared", "never-declared"} {
		t.Run(name, func(t *testing.T) {
			f := newPatchedComposeHistory(t)
			f.deployConfirmed(t, historyV2, 2, 0)
			const device = "/opt/stackpier/workloads/web/private-backing"
			f.remote.mu.Lock()
			f.remote.volumeBindDevices = map[string]string{name: device}
			f.remote.mu.Unlock()
			done := f.action(t, task.ActionRemove, nil)
			if done.Status != task.StatusFailed || done.ErrorCode != apperr.CodeValidationError {
				t.Fatalf("remove: %s/%s %s", done.Status, done.ErrorCode, done.ErrorMessage)
			}
			f.checkRevisions(t, 2, 2)
			vs, err := store.ListM5FixtureDockerVolumes(t.Context(), f.db, f.w.ServerID)
			if err != nil || len(vs) != 0 {
				t.Fatalf("directory check imported volume history: %+v err=%v", vs, err)
			}
			cmds := strings.Join(f.remote.commandsFor(f.w.ServerID), "\n")
			f.remote.assertDirectoryInventory(t, f.w.ServerID, f.w.Slug, false, m4BackingRequests(name))
			if !strings.Contains(done.ErrorMessage, "mount references the workload directory") || strings.Contains(cmds, " volume rm") || strings.Contains(cmds, "DELETE ") || strings.Contains(cmds, device) || strings.Contains(done.Output+done.ErrorMessage, device) {
				t.Fatal("directory veto missed backing evidence, leaked the private path or attempted deletion")
			}
		})
	}
}

func TestComposeExternalHistoryThroughActions(t *testing.T) {
	for _, tc := range []struct {
		name, labelled string
	}{
		{"retired external still labelled", "custom-shared\n"},
		{"unknown project label", "custom-shared\nunrecorded\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newPatchedComposeHistory(t)
			f.deployConfirmed(t, historyV2, 2, 0)
			f.checkExternalHistory(t)
			project := "stackpier-" + f.w.Slug
			f.remote.mu.Lock()
			names := strings.Fields(tc.labelled)
			f.remote.volumeBindDevices = map[string]string{}
			f.remote.volumeProjects = map[string]string{}
			for _, name := range names {
				f.remote.volumeBindDevices[name] = ""
				f.remote.volumeProjects[name] = project
			}
			f.remote.mu.Unlock()

			done := f.action(t, task.ActionRemove, boolPtr(false))
			// A project label cannot require a volume to disappear.
			var down bool
			for _, cmd := range f.remote.commandsFor(f.w.ServerID) {
				switch {
				case strings.Contains(cmd, " volume rm"), strings.Contains(cmd, " volume remove"), strings.Contains(cmd, " prune"), strings.Contains(cmd, "--volumes"), strings.HasPrefix(cmd, "DELETE "):
					t.Fatalf("attempted volume deletion: %s", cmd)
				case strings.Contains(cmd, "docker compose") && strings.Contains(cmd, " down"):
					if !strings.HasSuffix(cmd, " down --remove-orphans") {
						t.Fatalf("unexpected down: %s", cmd)
					}
					down = true
				}
			}
			f.remote.mu.Lock()
			yaml, env := f.remote.composeFiles[project], f.remote.composeEnvFiles[project]
			for _, name := range names {
				if _, present := f.remote.volumeBindDevices[name]; !present || f.remote.volumeProjects[name] != project {
					t.Errorf("remove did not retain labelled volume %q", name)
				}
			}
			f.remote.mu.Unlock()
			if !down || yaml || env || done.Status != task.StatusSucceeded {
				t.Fatalf("remove: down=%t YAML=%t env=%t task=%s err=%s", down, yaml, env, done.Status, done.ErrorMessage)
			}
			slices.Sort(names)
			f.remote.assertDirectoryInventory(t, f.w.ServerID, f.w.Slug, true, m4DirectoryRequests(project, names...))
			_, err := f.svc.Get(t.Context(), f.w.ID)
			assertAppError(t, err, http.StatusNotFound, apperr.CodeNotFound)
			var n int
			if err := f.db.QueryRowContext(t.Context(), `SELECT count(*) FROM compose_volume_items WHERE workload_id=?`, f.w.ID).Scan(&n); err != nil || n != 0 {
				t.Fatalf("removed workload retained evidence: count=%d err=%v", n, err)
			}
		})
	}
}

func TestComposeVolumeHistoryPersistenceFailure(t *testing.T) {
	for _, tc := range []struct {
		name, trigger string
		acted         bool
	}{
		{"prepare", `BEFORE INSERT ON compose_volume_attempts WHEN NEW.revision=2`, false},
		{"confirm", `BEFORE UPDATE OF confirmed ON compose_volume_attempts WHEN NEW.revision=2 AND NEW.confirmed=1`, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newPatchedComposeHistory(t)
			if _, err := f.db.ExecContext(t.Context(), `CREATE TRIGGER fail_evidence `+tc.trigger+` BEGIN SELECT RAISE(ABORT, 'fixture evidence failure'); END`); err != nil {
				t.Fatal(err)
			}
			done := f.deploy(t, historyV2)
			if done.Status != task.StatusFailed || done.FinishedAt == nil || done.ErrorCode != apperr.CodeInternalError || !strings.Contains(done.ErrorMessage, "fixture evidence failure") {
				t.Fatalf("v2 deploy: status=%s finished=%v err=%s: %s", done.Status, done.FinishedAt, done.ErrorCode, done.ErrorMessage)
			}
			f.checkRevisions(t, 2, 1)
			cmds := strings.Join(f.remote.commandsFor(f.w.ServerID), "\n")
			if strings.Contains(cmds, "install ") {
				t.Fatal("update published candidate control files despite volume journal failure")
			}
			for _, step := range []string{"mkdir -p -- '/opt/stackpier/workloads/web'", " pull", " up "} {
				if strings.Contains(cmds, step) != tc.acted {
					t.Fatalf("after %s failure: expected action step %q executed=%t", tc.name, step, tc.acted)
				}
			}
			if tc.acted {
				f.checkAttempt(t, done.ID, 2, 0, false)
			} else {
				var n int
				if err := f.db.QueryRowContext(t.Context(), `SELECT count(*) FROM compose_volume_attempts WHERE workload_id=? AND attempt_id=?`, f.w.ID, done.ID).Scan(&n); err != nil || n != 0 {
					t.Fatalf("failed prepare persisted an attempt: count=%d err=%v", n, err)
				}
			}
		})
	}
}
