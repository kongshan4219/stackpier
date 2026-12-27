package driver_test

import (
	"context"
	"net/http"
	"slices"
	"strings"
	"testing"

	"github.com/kongshan4219/stackpier/internal/apperr"
	"github.com/kongshan4219/stackpier/internal/remote"
	"github.com/kongshan4219/stackpier/internal/workload/driver"
)

// A stopped update which retires a named mount can fail with v1 running,
// v1 stopped, no container, or a created v2. Published controls alone do
// not tell us which operations may be needed on the next deploy.
func TestComposeStoppedRedeployRetriesFromActualContainers(t *testing.T) {
	steps := []string{"docker container stop", "docker container rm", "docker compose up --no-start", "docker compose stop"}
	for i, step := range steps {
		t.Run(step, func(t *testing.T) {
			f := &rvFixture{files: map[string]string{}, owners: map[string]string{rvExternal: "neighbor"}}
			var bindings []driver.ComposeVolumeBinding
			var confirmed, published int
			req := driver.DeployComposeRequest{
				WorkloadRef: driver.WorkloadRef{Target: remote.Target{Username: "root"}, ComposeEngine: testComposeEngine(), ManagedRoot: "/opt/stackpier", Slug: "blog"},
				TaskID:      "blog-v1", ComposeYAML: rvRevision(t, true), Env: map[string]string{"REV": "one"},
				PrepareVolumes: func(context.Context, driver.ComposeEngine, []driver.ComposeVolumeUse) (func(context.Context) error, error) {
					return func(context.Context) error { confirmed++; return nil }, nil
				},
				PublishedVolumeBindings: func(b []driver.ComposeVolumeBinding) { published++; bindings = slices.Clone(b) },
			}
			d := driver.NewDockerComposeDriver(f, f)
			if _, err := d.Deploy(t.Context(), req); err != nil {
				t.Fatal(err)
			}
			rvRecordDeployment(t, d, &req.WorkloadRef, req.TaskID)
			oldID := req.ComposeVolumeContainerIDs[0]
			oldYAML, oldEnv := req.ComposeYAML, f.files[rvDir+"/.env"]
			req.DeployedRevision, req.TaskID = 1, "blog-v2"
			req.ComposeYAML, req.Env["REV"], req.DesiredState = rvRevision(t, false), "two", driver.DesiredStateStopped
			req.PreviousVolumeBindings = func(context.Context, driver.ComposeEngine, int) ([]driver.ComposeVolumeBinding, error) {
				return bindings, nil
			}

			var actions []string
			reject := step
			host := &mockStreamRemote{customComposeConfig: true, execFn: func(ctx context.Context, target remote.Target, cmd string) (remote.CommandResult, error) {
				var action string
				switch {
				case strings.HasSuffix(cmd, "docker container stop -- '"+oldID+"'"):
					action = "docker container stop"
				case strings.HasSuffix(cmd, "docker container rm -- '"+oldID+"'"):
					action = "docker container rm"
				case strings.Contains(cmd, " up --no-start "):
					action = "docker compose up --no-start"
				case strings.HasSuffix(cmd, " stop"):
					action = "docker compose stop"
				case strings.Contains(cmd, " up -d "), strings.Contains(cmd, " down "), strings.Contains(cmd, "volume rm"):
					t.Fatalf("unexpected action during stopped update: %s", cmd)
				}
				if action != "" {
					actions = append(actions, action)
					if action == reject {
						return remote.CommandResult{ExitCode: 17, Stderr: "action failed"}, nil
					}
				}
				return f.Exec(ctx, target, cmd)
			}}
			d = driver.NewDockerComposeDriver(host, f)
			_, err := d.Deploy(t.Context(), req)
			app := assertAppErr(t, err, http.StatusInternalServerError, apperr.CodeInternalError)
			details, _ := app.Details.(map[string]any)
			if details["step"] != step || details["exit_code"] != 17 || !slices.Equal(actions, steps[:i+1]) {
				t.Fatalf("failure at %s: details=%v actions=%v", step, details, actions)
			}
			if confirmed != 1 || published != 1 || f.files[rvDir+"/compose.yaml"] != oldYAML || f.files[rvDir+"/.env"] != oldEnv || f.owners[rvOld] != rvProject {
				t.Fatal("failed update advanced v1 controls/receipts or removed the retired volume")
			}
			state, err := d.SyncStatus(t.Context(), driver.SyncStatusRequest{WorkloadRef: req.WorkloadRef, RequireComposeFiles: true})
			wantState := driver.ObservedStateStopped
			if i == 0 { // The old container was never stopped.
				wantState = driver.ObservedStateRunning
			}
			if err != nil || state != wantState {
				t.Fatalf("failed update observed %q, %v; want %q", state, err, wantState)
			}

			// Explicit retry with the same successful v1 evidence, not IDs
			// manufactured from the interrupted v2 attempt.
			reject, actions, req.TaskID = "", nil, "blog-retry"
			res, err := d.Deploy(t.Context(), req)
			wantActions := steps
			if i >= 2 { // The first attempt already removed the old ID.
				wantActions = steps[2:]
			} else if i == 1 && len(actions) > 0 && actions[0] == "docker container rm" {
				wantActions = steps[1:] // Already stopped: another stop is optional.
			}
			if err != nil || res.ObservedState != driver.ObservedStateStopped || !slices.Equal(actions, wantActions) {
				t.Fatalf("retry: state=%q actions=%v want %v, err=%v", res.ObservedState, actions, wantActions, err)
			}
			if confirmed != 2 || published != 2 || f.files[rvDir+"/compose.yaml"] != req.ComposeYAML || !strings.Contains(f.files[rvDir+"/.env"], "REV='two'\n") {
				t.Fatalf("retry did not publish v2: confirmations=%d publications=%d", confirmed, published)
			}
			wantBindings := []driver.ComposeVolumeBinding{
				{Service: "web", Target: "/data", ActualName: rvCurrent},
				{Service: "web", Target: "/media", ActualName: rvExternal},
			}
			if len(bindings) != len(wantBindings) || !slices.Contains(bindings, wantBindings[0]) || !slices.Contains(bindings, wantBindings[1]) {
				t.Fatalf("published bindings=%+v, want %+v", bindings, wantBindings)
			}
			if f.owners[rvOld] != rvProject || f.project == nil || f.project.State.Status != "exited" || slices.ContainsFunc(f.project.Mounts, func(m replicaMount) bool { return m.Name == rvOld }) {
				t.Fatal("replacement must be stopped with the retired volume detached but preserved")
			}
		})
	}
}
