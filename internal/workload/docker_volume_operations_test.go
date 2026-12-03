package workload_test

import (
	"context"
	"fmt"
	"io"
	"strings"
	"testing"

	"github.com/kongshan4219/stackpier/internal/remote"
	"github.com/kongshan4219/stackpier/internal/server"
	"github.com/kongshan4219/stackpier/internal/store"
	"github.com/kongshan4219/stackpier/internal/task"
	"github.com/kongshan4219/stackpier/internal/workload"
)

// The failed-update fixture models an empty global container inventory and
// one retained local volume. Each reader is a separate HTTP response frame.
func (f *m4FakeRemote) ExecDuplex(ctx context.Context, target remote.Target, cmd string, exchange func(io.ReadWriter) error) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if cmd != "LC_ALL=C env -u DOCKER_CONTEXT DOCKER_HOST='unix:///run/engine.sock' docker system dial-stdio" || f.globalContainerList != "" || len(f.volumeBindDevices) != 1 {
		return fmt.Errorf("unsupported simulated volume inventory")
	}
	ok := func(body string) io.Reader {
		return strings.NewReader(fmt.Sprintf("HTTP/1.1 200 OK\r\nContent-Length: %d\r\n\r\n%s", len(body), body))
	}
	for name := range f.volumeBindDevices {
		return exchange(struct {
			io.Reader
			io.Writer
		}{io.MultiReader(ok(`{"ID":"fixture"}`), ok(`[]`), ok(fmt.Sprintf(`{"Name":%q}`, name))), io.Discard})
	}
	return fmt.Errorf("missing fixture volume")
}

func TestDockerVolumeDeploymentKeepsOnlyPublishedBindings(t *testing.T) {
	f := newComposeHistory(t, historyV1, 1)
	var service, dest, name string
	var revision int
	if err := f.db.QueryRow(`SELECT service,target,name,revision FROM compose_deployed_volume_bindings WHERE workload_id=?`, f.w.ID).Scan(&service, &dest, &name, &revision); err != nil {
		t.Fatal(err)
	}
	if service != "web" || dest != "/data" || name != "custom-shared" || revision != 1 {
		t.Fatalf("unexpected binding: %s %s %s r%d", service, dest, name, revision)
	}
	f.patch(t, historyV2)
	f.deployConfirmed(t, historyV2, 2, 0)
	var count int
	if err := f.db.QueryRow(`SELECT count(*) FROM compose_deployed_volume_bindings WHERE workload_id=?`, f.w.ID).Scan(&count); err != nil || count != 0 {
		t.Fatalf("superseded binding: %d %v", count, err)
	}
}

func TestFirstDeployCannotSucceedWithFailedContainerSample(t *testing.T) {
	h := newM4Harness(t, 1)
	seedM4Server(t, h.db, "fixture", server.StatusOnline)
	w, err := h.svc.Create(t.Context(), workload.CreateInput{ServerID: "fixture", Slug: "web", Name: "Web", Type: workload.TypeDockerCompose, Spec: composeHistorySpec(t, historyV1)})
	if err != nil {
		t.Fatal(err)
	}
	// Corrupt the inventory response only after the remote action/ps.
	h.remote.onSyncHook = func(_ context.Context, _ remote.Target, cmd string) {
		if strings.Contains(cmd, " ps -a --format json") {
			h.remote.mu.Lock()
			h.remote.containerList = "truncated-id"
			h.remote.mu.Unlock()
		}
	}
	f := &composeHistoryFixture{m4TestHarness: h, w: w}
	done := f.deploy(t, historyV1)
	if done.Status != task.StatusFailed {
		t.Fatalf("incomplete post-action scan: task=%s, want failed", done.Status)
	}
	f.checkRevisions(t, 1, 0)
	f.checkAttempt(t, done.ID, 1, 1, true) // Engine action really succeeded
	var count int
	if err := h.db.QueryRow(`SELECT count(*) FROM compose_volume_deploy_sources WHERE workload_id=?`, w.ID).Scan(&count); err != nil || count != 0 {
		t.Fatalf("published sources=%d err=%v", count, err)
	}
}

func TestDockerVolumeRefreshDoesNotPublishDuringActiveDeploy(t *testing.T) {
	f := newComposeHistory(t, historyV1, 1)
	ctx := t.Context()
	f.remote.clearCommands()
	if _, err := f.db.ExecContext(ctx, `INSERT INTO tasks(id,server_id,workload_id,action,status,created_at) VALUES('inflight',?,?,'deploy','running','now')`, f.w.ServerID, f.w.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := f.ops.RefreshDockerVolumes(ctx, f.w.ServerID); err == nil {
		t.Fatal("published refresh during active deployment")
	}
	if cmds := f.remote.commandsFor(f.w.ServerID); len(cmds) > 0 {
		t.Fatal("busy refresh contacted the Engine")
	}
}

func TestDockerVolumeFailedUpdateRechecksReleasedVolume(t *testing.T) {
	for _, expected := range []string{"unused", "unknown"} {
		t.Run(expected, func(t *testing.T) {
			f := newComposeHistory(t, historyV1, 1)
			ctx := t.Context()
			scope := store.VolumeProject{WorkloadID: f.w.ID, ServerID: f.w.ServerID, Endpoint: "unix:///run/engine.sock", EngineID: "fixture"}
			if err := store.RecordVolumeMounts(ctx, f.db, scope, []store.VolumeMount{{ContainerID: "old-container", Name: "retired-data", Destination: "/cache"}}, "2026-12-01T10:00:00.000000000+08:00"); err != nil {
				t.Fatal(err)
			}
			f.patch(t, historyV2)
			f.remote.mu.Lock()
			if expected == "unused" {
				f.remote.failCmdSubstr = " up -d "
			} else {
				f.tasks.SetRunner(task.RunnerFunc(func(ctx context.Context, e *task.Execution) (task.ExecutionResult, error) {
					action, cancel := context.WithCancel(ctx)
					defer cancel()
					f.remote.mu.Lock()
					f.remote.onSyncHook = func(context.Context, remote.Target, string) { cancel() }
					f.remote.mu.Unlock()
					return f.ops.Run(action, e)
				}))
			}
			f.remote.volumeBindDevices = map[string]string{"retired-data": ""}
			f.remote.mu.Unlock()
			if done := f.deploy(t, historyV2); done.Status != "failed" {
				t.Fatalf("deploy unexpectedly %v", done.Status)
			}
			f.checkRevisions(t, 2, 1)
			vs, err := f.ops.ListDockerVolumes(ctx, f.w.ServerID)
			if err != nil || len(vs) != 1 || vs[0].State != expected || len(vs[0].Mounts) != 1 || vs[0].Mounts[0].Current {
				t.Fatalf("stale last use after failed update: %+v, %v", vs, err)
			}
		})
	}
}

func TestDockerVolumeFailedDirectoryCleanupRechecksReleasedVolume(t *testing.T) {
	f := newComposeHistory(t, historyV2, 0)
	ctx := t.Context()
	scope := store.VolumeProject{WorkloadID: f.w.ID, ServerID: f.w.ServerID, Endpoint: "unix:///run/engine.sock", EngineID: "fixture"}
	if err := store.RecordVolumeMounts(ctx, f.db, scope, []store.VolumeMount{{ContainerID: "old-container", Name: "retired-data", Destination: "/cache"}}, "2026-12-01T10:00:00.000000000+08:00"); err != nil {
		t.Fatal(err)
	}
	f.remote.mu.Lock()
	f.remote.volumeBindDevices = map[string]string{"retired-data": "/opt/stackpier/workloads/web/cache"}
	f.remote.mu.Unlock()
	done := f.action(t, "remove", nil)
	if done.Status != "failed" {
		t.Fatalf("remove = %v", done.Status)
	}
	vs, err := f.ops.ListDockerVolumes(ctx, f.w.ServerID)
	if err != nil || len(vs) != 1 || vs[0].State == "in_use" {
		t.Fatalf("stale last use after partial down: %+v, %v", vs, err)
	}
}

// A successful Compose model journal says nothing about the container mounts.
// Check that actual containers are sampled after up even on the first deployment.
func TestDockerVolumeSamplesActualMountsAfterDeploy(t *testing.T) {
	f := newComposeHistory(t, historyV1, 1)
	var up, observed bool
	for _, c := range f.remote.commandsFor(f.w.ServerID) {
		if strings.Contains(c, " up -d ") {
			up = true
		}
		if up && strings.Contains(c, "docker container ls") {
			observed = true
		}
	}
	if !up || !observed {
		t.Fatalf("up=%t post-up mount inventory=%t", up, observed)
	}
}
