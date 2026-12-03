package workload_test

import (
	"context"
	"slices"
	"strings"
	"testing"

	"github.com/kongshan4219/stackpier/internal/apperr"
	"github.com/kongshan4219/stackpier/internal/config"
	"github.com/kongshan4219/stackpier/internal/remote"
	"github.com/kongshan4219/stackpier/internal/server"
	"github.com/kongshan4219/stackpier/internal/task"
	"github.com/kongshan4219/stackpier/internal/workload"
	"github.com/kongshan4219/stackpier/internal/workload/driver"
)

const oldComposeModel = `{"services":{"web":{"image":"example:v1"},"db":{"image":"db:v1"}}}`

// Model file publication separately from the running containers. Restoring
// v1's files does NOT start db: the same web-only ps is healthy only for v2.
type rollbackObservationHost struct {
	*m4FakeRemote
	installed, previous, live string
	postSampleFails           bool
	fault                     string
	probeModels               []string
}

func (h *rollbackObservationHost) Exec(ctx context.Context, target remote.Target, cmd string) (remote.CommandResult, error) {
	r, err := h.m4FakeRemote.Exec(ctx, target, cmd)
	if err != nil || r.ExitCode != 0 {
		return r, err
	}
	switch {
	case strings.Contains(cmd, "# restore previous controls"):
		if h.fault == "restore" {
			return remote.CommandResult{ExitCode: 1}, nil
		}
		h.installed = h.previous
	case strings.Contains(cmd, "install -m 0644") && strings.Contains(cmd, ".stackpier.tmp."):
		yaml, _ := h.uploadedFileBySuffix(target.ServerID, "/compose.yaml")
		h.previous, h.installed = h.installed, yaml
		if yaml == historyV2 && h.fault == "publish ack" {
			return remote.CommandResult{ExitCode: 1}, nil
		}
	case strings.Contains(cmd, "COMPOSE_FILE_EXISTS=") && h.fault == "missing file" && h.installed == "" && h.live != "":
		r.Stdout = "COMPOSE_FILE_EXISTS=false\nENV_FILE_EXISTS=true\n"
	case strings.Contains(cmd, " up -d "):
		h.live, _ = h.uploadedFileBySuffix(target.ServerID, "/compose.yaml")
	case strings.Contains(cmd, " ps -a --format json") && h.live == oldComposeModel:
		r.Stdout = `[{"Service":"web","State":"running","Labels":"com.docker.compose.oneoff=False"},{"Service":"db","State":"running","Labels":"com.docker.compose.oneoff=False"}]`
	case strings.Contains(cmd, "docker container ls -aq --no-trunc") && h.postSampleFails && h.installed == historyV2:
		r.Stdout = "truncated-id"
	case strings.Contains(cmd, " config --format json") && strings.Contains(cmd, "-f '/opt/stackpier/workloads/web/compose.yaml'"):
		if h.live == historyV2 {
			h.probeModels = append(h.probeModels, h.installed)
			if h.fault == "probe" && h.installed == oldComposeModel {
				return remote.CommandResult{ExitCode: 1}, nil
			}
		}
		r.Stdout = h.installed
	}
	return r, nil
}

func TestAT13ComposeRollbackObservation(t *testing.T) {
	const stale = "2001-01-01T00:00:00+08:00"
	for _, tc := range []struct {
		name, fault   string
		rejectSuccess bool
	}{
		{"post-sample fails", "", false},
		{"post-sample fails and restored probe fails", "probe", false},
		{"post-sample fails and restore is unconfirmed", "restore", false},
		{"success write rejected", "", true},
		{"success write rejected and restore is unconfirmed", "restore", true},
		{"previous control file was absent", "missing file", true},
		{"update publication not acknowledged", "publish ack", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newM4Harness(t, 1)
			host := &rollbackObservationHost{m4FakeRemote: h.remote, postSampleFails: !tc.rejectSuccess, fault: tc.fault}
			h.ops = workload.NewOperations(h.svc, h.tasks, h.servers, nil, driver.NewDockerComposeDriver(host, nil), config.Config{DataDir: h.dataDir, MasterKey: m4MasterKey})
			if err := h.ops.InitializeHistory(t.Context()); err != nil {
				t.Fatal(err)
			}
			h.tasks.SetRunner(h.ops)
			seedM4Server(t, h.db, "fixture", server.StatusOnline)
			w, err := h.svc.Create(t.Context(), workload.CreateInput{ServerID: "fixture", Slug: "web", Name: "Web", Type: workload.TypeDockerCompose, Spec: composeHistorySpec(t, oldComposeModel)})
			if err != nil {
				t.Fatal(err)
			}
			f := &composeHistoryFixture{m4TestHarness: h, w: w}
			f.deployConfirmed(t, oldComposeModel, 1, 0)
			f.patch(t, historyV2)
			if tc.fault == "missing file" {
				host.installed = ""
			} // The backup will restore absence.
			if _, err := f.db.Exec(`UPDATE workloads SET last_synced_at=? WHERE id=?`, stale, w.ID); err != nil {
				t.Fatal(err)
			}
			wantCode, wantMessage := apperr.CodeDockerUnavailable, "cannot verify a complete Docker volume inventory"
			if tc.fault == "publish ack" {
				wantCode, wantMessage = apperr.CodeInternalError, "publication or restoration unconfirmed"
			}
			if tc.rejectSuccess {
				if _, err := f.db.Exec(`CREATE TRIGGER reject_success BEFORE UPDATE OF status ON tasks WHEN NEW.status='succeeded' BEGIN SELECT RAISE(ABORT,'fixture terminal write rejected'); END`); err != nil {
					t.Fatal(err)
				}
				wantCode, wantMessage = apperr.CodeInternalError, "fixture terminal write rejected"
			}
			done := f.deploy(t, historyV2)
			if done.Status != task.StatusFailed || done.ErrorCode != wantCode || !strings.Contains(done.ErrorMessage, wantMessage) {
				t.Fatalf("task=%s/%s: %s", done.Status, done.ErrorCode, done.ErrorMessage)
			}
			f.checkRevisions(t, 2, 1)
			got, err := f.svc.Get(t.Context(), w.ID)
			if err != nil {
				t.Fatal(err)
			}
			wantState := workload.ObservedStateFailed
			if tc.fault != "" {
				wantState = workload.ObservedStateUnknown
			}
			wantFresh := !tc.rejectSuccess && tc.fault == ""
			if got.LastSyncedAt == nil {
				t.Fatal("lost previous sync time")
			}
			if got.ObservedState != wantState || (*got.LastSyncedAt != stale) != wantFresh {
				t.Errorf("state=%s, want %s; last_synced_at=%s want fresh=%t", got.ObservedState, wantState, *got.LastSyncedAt, wantFresh)
			}
			var wantProbes []string
			if tc.fault == "" || tc.fault == "probe" {
				wantProbes = []string{oldComposeModel}
			}
			if !slices.Equal(host.probeModels, wantProbes) {
				t.Errorf("probed published models=%v, want %v", host.probeModels, wantProbes)
			}
			cmds := strings.Join(f.remote.commandsFor(w.ServerID), "\n")
			wantRestores := 1
			if tc.fault == "publish ack" {
				wantRestores = 0
			}
			if strings.Count(cmds, " up -d ") != 1 || strings.Count(cmds, "# restore previous controls") != wantRestores {
				t.Fatalf("expected one activation and %d restore attempts", wantRestores)
			}
		})
	}
}
