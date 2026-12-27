package driver_test

import (
	"context"
	"errors"
	"net/http"
	"slices"
	"strings"
	"testing"

	"github.com/kongshan4219/stackpier/internal/apperr"
	"github.com/kongshan4219/stackpier/internal/remote"
	"github.com/kongshan4219/stackpier/internal/workload/driver"
)

// For direct Deploy fixtures whose resolved model contains no volumes.
func testEmptyVolumeJournal(t *testing.T, wantConfirmed bool) func(context.Context, driver.ComposeEngine, []driver.ComposeVolumeUse) (func(context.Context) error, error) {
	t.Helper()
	var prepared, confirmed bool
	t.Cleanup(func() {
		if !prepared || confirmed != wantConfirmed {
			t.Errorf("volume journal: prepared=%t confirmed=%t, want true/%t", prepared, confirmed, wantConfirmed)
		}
	})
	return func(_ context.Context, engine driver.ComposeEngine, uses []driver.ComposeVolumeUse) (func(context.Context) error, error) {
		if engine != *testComposeEngine() || len(uses) != 0 {
			t.Fatalf("unexpected volume model: engine=%v uses=%v", engine, uses)
		}
		prepared = true
		return func(context.Context) error { confirmed = true; return nil }, nil
	}
}

func TestComposeDeployRequiresVolumeJournal(t *testing.T) {
	for _, model := range []struct {
		name, config string
		uses         []driver.ComposeVolumeUse
	}{
		{"no volumes", `{"services":{"web":{"image":"example"}}}`, nil},
		{"external volume", `{"services":{"web":{"image":"example","volumes":[{"type":"volume","source":"media","target":"/data"}]}},"volumes":{"media":{"name":"shared-media","external":true}}}`, []driver.ComposeVolumeUse{{LogicalName: "media", ActualName: "shared-media", External: true}}},
	} {
		for _, tc := range []struct{ failure, wantSteps string }{
			{"missing prepare", ""},
			{"missing confirmation", "prepare"},
			{"prepare error", "prepare"},
			{"confirmation error", "prepare,publish,pull,up,ps,confirm"},
		} {
			t.Run(model.name+"/"+tc.failure, func(t *testing.T) {
				var steps []string
				host := m4RestartHost()
				base := host.execFn
				host.execFn = func(ctx context.Context, target remote.Target, cmd string) (remote.CommandResult, error) {
					switch {
					case isComposePathCheckCmd(cmd): // first deploy: publication would precede pull/up
						return remote.CommandResult{Stdout: "COMPOSE_FILE_EXISTS=false\nENV_FILE_EXISTS=false\n"}, nil
					case strings.Contains(cmd, " config --format json"):
						return remote.CommandResult{Stdout: model.config}, nil
					case rvPublish.MatchString(cmd):
						steps = append(steps, "publish")
					case strings.HasSuffix(cmd, " pull"):
						steps = append(steps, "pull")
					case strings.Contains(cmd, " up "):
						steps = append(steps, "up")
					case strings.Contains(cmd, " ps -a --format json"):
						steps = append(steps, "ps")
					}
					return base(ctx, target, cmd)
				}
				ref := driver.WorkloadRef{Target: remote.Target{Username: "root"}, ComposeEngine: testComposeEngine(), ManagedRoot: "/opt/stackpier", Slug: "web"}
				req := driver.DeployComposeRequest{WorkloadRef: ref, ComposeYAML: model.config, PullBeforeUp: true}
				journalErr := errors.New("volume journal write failed")
				if tc.failure != "missing prepare" {
					req.PrepareVolumes = func(_ context.Context, engine driver.ComposeEngine, uses []driver.ComposeVolumeUse) (func(context.Context) error, error) {
						steps = append(steps, "prepare")
						if engine != *ref.ComposeEngine || !slices.Equal(uses, model.uses) {
							t.Fatalf("prepared wrong model: engine=%v uses=%v", engine, uses)
						}
						switch tc.failure {
						case "prepare error":
							return nil, journalErr
						case "missing confirmation":
							return nil, nil
						}
						return func(context.Context) error {
							steps = append(steps, "confirm")
							return journalErr
						}, nil
					}
				}
				res, err := driver.NewDockerComposeDriver(host, nil).Deploy(t.Context(), req)
				if got := strings.Join(steps, ","); got != tc.wantSteps || res != (driver.DeployResult{}) {
					t.Errorf("steps=%q, want %q; result=%+v, want no success", got, tc.wantSteps, res)
				}
				if strings.HasPrefix(tc.failure, "missing") {
					assertAppErr(t, err, http.StatusInternalServerError, apperr.CodeInternalError)
				} else if !errors.Is(err, journalErr) {
					t.Fatalf("got %v, want journal failure", err)
				}
			})
		}
	}
}
