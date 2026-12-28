package api_test

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/kongshan4219/stackpier/internal/api"
	"github.com/kongshan4219/stackpier/internal/apperr"
	"github.com/kongshan4219/stackpier/internal/config"
	"github.com/kongshan4219/stackpier/internal/remote"
	"github.com/kongshan4219/stackpier/internal/server"
	"github.com/kongshan4219/stackpier/internal/store"
	"github.com/kongshan4219/stackpier/internal/systemd"
	"github.com/kongshan4219/stackpier/internal/task"
)

// Keep the M4 host's state transitions but supply plain Compose v2 progress,
// including an identifier which is deliberately NOT a registered secret.
type m4OutputHost struct{ *m4DualDriverHost }

func (h m4OutputHost) Exec(ctx context.Context, target remote.Target, cmd string) (remote.CommandResult, error) {
	res, err := h.m4DualDriverHost.Exec(ctx, target, cmd)
	if err != nil || res.ExitCode != 0 {
		return res, err
	}
	// A checked single-container start/restart may address the fixture ID
	// directly. Keep this host's inventory consistent with the Compose ps state.
	key := target.ServerID + "/stackpier-output"
	id := strings.Repeat("b", 64)
	_, sub, compose := strings.Cut(cmd, "--profile '*' ")
	switch {
	case strings.Contains(cmd, "docker container ls -aq --no-trunc"):
		h.mu.Lock()
		present := h.composeState[key] != ""
		h.mu.Unlock()
		if present {
			res.Stdout = id
		}
		return res, nil
	case strings.Contains(cmd, "docker container inspect"):
		res.Stdout = fmt.Sprintf(`{"ID":%q,"Project":"stackpier-output","Service":"app","OneOff":"False","Mounts":[],"VolumesFrom":null}`, id)
		return res, nil
	case strings.Contains(cmd, "docker container start --"), strings.Contains(cmd, "docker container restart --"):
		_, sub, _ = strings.Cut(cmd, "docker container ")
		h.mu.Lock()
		h.composeState[key] = "running"
		h.mu.Unlock()
	case !compose:
		return res, nil
	}
	verb := strings.Fields(sub)[0]
	switch verb {
	case "pull":
		res.Stdout = " Image private/image-ref Pulling\n Image private/image-ref Pulled\n"
	case "up", "start":
		res.Stdout = " Container hidden-instance Starting\n Container hidden-instance Started\n"
	case "stop":
		res.Stdout = " Container hidden-instance Stopping\n Container hidden-instance Stopped\n"
	case "restart":
		res.Stdout = " Container hidden-instance Restarting\n Container hidden-instance Started\n"
	case "down":
		res.Stdout = " Container hidden-instance Removing\n Container hidden-instance Removed\n"
	default:
		return res, err
	}
	res.Stderr = "PRIVATE_ENV_FILE=/private/runtime\n"
	return res, err
}

func m4OutputEnv(t *testing.T) *m4APIEnv {
	t.Helper()
	dir := t.TempDir()
	db, err := store.OpenM5Fixture(t.Context(), filepath.Join(dir, "output.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	host := m4OutputHost{newM4DualDriverHost()}
	repo := server.NewRepository(db)
	logger := slog.New(slog.NewTextHandler(&apiSyncBuffer{}, nil))
	srv := server.NewService(repo, host, 30, 10, logger)
	rt := systemd.NewM5Fixture(db, config.Config{DataDir: dir, MasterKey: m4TestMasterKey}, repo, host, logger)
	if err := rt.StartM5Fixture(t.Context()); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { rt.Tasks.Stop(context.Background()) })
	handler := api.NewRouter(m4TestMasterKey, logger, func(m *http.ServeMux) {
		api.RegisterServerRoutes(m, srv)
		api.RegisterM5FixtureRoutes(m, rt)
	})
	return &m4APIEnv{db: db, host: host.m4DualDriverHost, runtime: rt, handler: handler}
}

func TestM4ComposeActionOutput(t *testing.T) {
	env := m4OutputEnv(t)
	srv := env.createServer(t, "output-fixture", "192.0.2.1", "root", false)
	env.probeServerOK(t, srv.ID)
	const previous, current = "fixture-before-rotation", "fixture-after-rotation"
	w := env.createWorkload(t, fmt.Sprintf(`{"server_id":%q,"slug":"output","name":"Output","type":"docker_compose","spec_json":{"compose_yaml":"services:\n  app:\n    image: example\n","pull_before_up":true},"env_json":{"TOKEN":%q,"OLD_VALUE":"removing"}}`, srv.ID, previous))
	run := func(t *testing.T, action, status string) task.Task {
		t.Helper()
		got, _ := env.waitTask(t, env.enqueueAction(t, w.ID, action, "").ID, status)
		return got
	}
	run(t, task.ActionDeploy, task.StatusSucceeded)
	patch := doJSONRequest(t, env.handler, http.MethodPatch, workloadsURL+"/"+w.ID, m4TestMasterKey, fmt.Sprintf(`{"env_json":{"TOKEN":%q}}`, current))
	decodeWorkloadData(t, patch, http.StatusOK)
	prefix := func(verb string) string { return "[compose] docker compose " + verb + ": " }
	checkPrivate := func(t *testing.T, got task.Task) {
		t.Helper()
		assertNoSecrets(t, "task detail", got.Output+got.ErrorMessage, previous, current, m4TestSSHSecret, m4TestSSHPassphrase, m4TestMasterKey, "hidden-instance", "private/image-ref", "PRIVATE_ENV_FILE", "/private/runtime", "PRIVATE_MODEL", "discarded-prefix", "removing")
	}
	for _, tc := range []struct{ action, verb, record, state string }{
		{task.ActionDeploy, "pull", " Image private/image-ref Pulling", "pulling"},
		{task.ActionDeploy, "up", " Container hidden-instance Creating", "creating"},
		{task.ActionStop, "stop", " Container hidden-instance Stopping", "stopping"},
		{task.ActionStart, "start", " Container hidden-instance Starting", "starting"},
		{task.ActionRestart, "restart", " Container hidden-instance Restarting", "restarting"},
		{task.ActionRemove, "down", " Container hidden-instance Stopping", "stopping"},
	} {
		t.Run(tc.verb+"/stderr-failure", func(t *testing.T) {
			defer env.host.setFailure("", "")
			stderr := fmt.Sprintf("%s\n%s %s %s %s %s\n{\"services\":{\"PRIVATE_MODEL\":{}}}\nCannot connect to the Docker daemon", tc.record, previous, current, m4TestSSHSecret, m4TestSSHPassphrase, m4TestMasterKey)
			if tc.verb == "restart" {
				stderr = "discarded-prefix: sudo: a password is required\n" + strings.Repeat("z", 512*1024+100) + "\n" + stderr
			}
			env.host.setFailure(" "+tc.verb, stderr)
			got := run(t, tc.action, task.StatusFailed)
			checkPrivate(t, got)
			if got.ErrorCode != apperr.CodeDockerUnavailable {
				t.Errorf("wrong private-tail classification %q", got.ErrorCode)
			}
			if !strings.Contains(got.Output, prefix(tc.verb)+"state="+tc.state+" count=1\n") || strings.Count(got.Output, prefix(tc.verb)+"unrecognized output withheld\n") != 1 || len(got.Output) > 2048 {
				t.Error("expected real stderr progress and one bounded diagnostic")
			}
		})
	}
	for _, tc := range []struct{ action, verb, first, last string }{
		{task.ActionDeploy, "up", "starting", "started"},
		{task.ActionStop, "stop", "stopping", "stopped"},
		{task.ActionStart, "start", "starting", "started"},
		{task.ActionRestart, "restart", "restarting", "started"},
		// Even the fixed state word "removing" is protected by historical redaction.
		{task.ActionRemove, "down", task.RedactedPlaceholder, "removed"},
	} {
		t.Run(tc.verb+"/stdout-success", func(t *testing.T) {
			id := ""
			if tc.action == task.ActionRestart {
				// Hold the independent ps query: GET must expose the worker's safe
				// snapshot while still running, not synthesize progress on completion.
				entered, release := env.host.setBlockGate("ps -a --format json")
				id = env.enqueueAction(t, w.ID, tc.action, "").ID
				defer func() {
					release()
					if t.Failed() {
						env.waitTask(t, id, task.StatusSucceeded)
					}
				}()
				select {
				case <-entered:
				case <-time.After(5 * time.Second):
					t.Fatal("restart did not reach ps")
				}
				deadline := time.Now().Add(4 * time.Second)
				for {
					rec := doJSONRequest(t, env.handler, http.MethodGet, tasksURL+"/"+id, m4TestMasterKey, "")
					var body struct {
						Data task.Task `json:"data"`
					}
					if rec.Code != 200 || json.Unmarshal(rec.Body.Bytes(), &body) != nil || body.Data.Status != task.StatusRunning {
						t.Fatal("expected running task detail")
					}
					checkPrivate(t, body.Data)
					if strings.Contains(body.Data.Output, prefix(tc.verb)+"state=restarting count=1\n") {
						break
					}
					if time.Now().After(deadline) {
						t.Fatal("no live progress in GET task detail")
					}
					time.Sleep(10 * time.Millisecond)
				}
				release()
			} else {
				id = env.enqueueAction(t, w.ID, tc.action, "").ID
			}
			got, _ := env.waitTask(t, id, task.StatusSucceeded)
			checkPrivate(t, got)
			for _, state := range []string{tc.first, tc.last} {
				if !strings.Contains(got.Output, prefix(tc.verb)+"state="+state+" count=1\n") {
					t.Errorf("missing %s phase", state)
				}
			}
			if tc.action == task.ActionDeploy && !strings.Contains(got.Output, prefix("pull")+"state=pulled count=1\n") {
				t.Error("missing pull phase")
			}
		})
	}
}
