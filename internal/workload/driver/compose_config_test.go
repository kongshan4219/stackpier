package driver_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/kongshan4219/stackpier/internal/remote"
	"github.com/kongshan4219/stackpier/internal/workload/driver"
)

// Set STACKPIER_TEST_COMPOSE to a standalone v2 binary for an offline parser round trip.
func TestComposeV2EnvRoundTrip(t *testing.T) {
	bin := os.Getenv("STACKPIER_TEST_COMPOSE")
	if bin == "" {
		t.Skip("set STACKPIER_TEST_COMPOSE to run offline compose config")
	}
	dir := t.TempDir()
	values := map[string]string{"END": `one\`, "TWO": `two\\`, "BOTH": `it's\$UNSET`, "ESC": `'\n\"${UNSET}$$`, "LC_ALL": "workload", "PLAIN": `a # b`, "QUOTE": `a'\\"z`, "EMPTY": ""}
	env, err := driver.RenderComposeEnvFile(values)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, ".env"), []byte(env), 0600); err != nil {
		t.Fatal(err)
	}
	yaml := "services:\n  web:\n    image: example\n    environment:\n"
	for k := range values {
		yaml += fmt.Sprintf("      %s: ${%s}\n", k, k)
	}
	if err := os.WriteFile(filepath.Join(dir, "compose.yaml"), []byte(yaml), 0600); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(bin, "-p", "stackpier-roundtrip", "--env-file", ".env", "config", "--format", "json")
	cmd.Dir = dir
	cmd.Env = []string{}
	out, err := cmd.Output()
	if err != nil {
		t.Fatalf("offline Compose rejected rendered env: %v", err)
	}
	var cfg struct {
		Services map[string]struct{ Environment map[string]string }
	}
	if err := json.Unmarshal(out, &cfg); err != nil {
		t.Fatal(err)
	}
	for k, v := range values {
		if got, ok := cfg.Services["web"].Environment[k]; !ok || got != strings.ReplaceAll(v, "$", "$$") {
			t.Errorf("round trip failed for %s", k)
		}
	}
}

func TestComposeCandidateAndProjectChecks(t *testing.T) {
	ref := driver.WorkloadRef{ComposeEngine: testComposeEngine(), Target: rootTarget(), ManagedRoot: "/opt/stackpier", Slug: "web"}
	for _, failure := range []string{"unconfirmed paths", "bad yaml", "outside bind", "outside default", "outside recursive", "outside writable", "bind ownership", "nested mount", "pull", "up", "missing service", "residual container", "residual network", "residual volume", "unknown resources", "mkdir unconfirmed", "mkdir collision"} {
		t.Run(failure, func(t *testing.T) {
			var published, destructive, recovery bool
			var out bytes.Buffer
			rm := &mockStreamRemote{customComposeConfig: true, customCheck: true, execFn: func(_ context.Context, _ remote.Target, cmd string) (remote.CommandResult, error) {
				switch {
				case isDockerProbeCmd(cmd):
					return formatDockerProbeOutput(dockerProbeSpec{uid: 0, dockerBin: true, directCompose: true, directInfoOK: true}), nil
				case isComposePathCheckCmd(cmd):
					if failure == "unconfirmed paths" {
						return remote.CommandResult{}, nil
					}
					return remote.CommandResult{Stdout: fmt.Sprintf("COMPOSE_FILE_EXISTS=%t\nENV_FILE_EXISTS=true\n", !strings.Contains(failure, "residual") && failure != "unknown resources")}, nil
				case strings.Contains(cmd, "mkdir -m 0700") && failure == "mkdir unconfirmed":
					return remote.CommandResult{}, errors.New("lost acknowledgement")
				case strings.Contains(cmd, "mkdir -m 0700") && failure == "mkdir collision":
					return remote.CommandResult{ExitCode: 1, Stderr: "File exists"}, nil
				case strings.Contains(cmd, "/proc/self/mountinfo") && failure == "nested mount":
					return remote.CommandResult{ExitCode: 1}, nil
				case strings.Contains(cmd, "BIND_CHECK_OK") && failure == "bind ownership":
					return remote.CommandResult{ExitCode: 1}, nil
				case strings.Contains(cmd, "config --format json"):
					if failure == "bad yaml" {
						return remote.CommandResult{ExitCode: 1, Stderr: "SECRET_SENTINEL"}, nil
					}
					if failure == "outside bind" {
						return remote.CommandResult{Stdout: `{"services":{"web":{"volumes":[{"type":"bind","source":"/outside/SECRET_SENTINEL","read_only":true,"bind":{"create_host_path":true}}]}}}`}, nil
					}
					if failure == "outside default" || failure == "outside recursive" {
						bind := `{}`
						if failure == "outside recursive" {
							bind = `{"create_host_path":false}`
						}
						return remote.CommandResult{Stdout: fmt.Sprintf(`{"services":{"web":{"volumes":[{"type":"bind","source":"/outside/dir","read_only":true,"bind":%s}]}}}`, bind)}, nil
					}
					if failure == "outside writable" || failure == "bind ownership" {
						source := "/outside/directory"
						if failure == "bind ownership" {
							source = "/opt/stackpier/workloads/web/SECRET_SENTINEL"
						}
						return remote.CommandResult{Stdout: fmt.Sprintf(`{"services":{"web":{"volumes":[{"type":"bind","source":%q}]}}}`, source)}, nil
					}
					return remote.CommandResult{Stdout: `{"services":{"web":{},"db":{}}}`}, nil
				case strings.Contains(cmd, "ps -a --format json"):
					return remote.CommandResult{Stdout: `[{"State":"running","Labels":"com.docker.compose.oneoff=False","Service":"web"}]`}, nil
				case strings.Contains(cmd, " pull") && failure == "pull", strings.Contains(cmd, " up -d") && failure == "up":
					return remote.CommandResult{ExitCode: 1}, nil
				case strings.Contains(cmd, " down"):
					if failure == "nested mount" {
						return remote.CommandResult{}, nil
					}
					return remote.CommandResult{ExitCode: 1, Stderr: "no configuration file provided"}, nil
				case strings.Contains(cmd, "label=com.docker.compose.project=stackpier-web"):
					if failure == "unknown resources" {
						return remote.CommandResult{ExitCode: 1}, nil
					}
					if strings.Contains(cmd, strings.TrimPrefix(failure, "residual ")+" ls") {
						return remote.CommandResult{Stdout: "resource-id"}, nil
					}
				case strings.Contains(cmd, "install "):
					published = true
				case strings.Contains(cmd, "rm -rf") && strings.Contains(cmd, "stackpier-stage-"):
					recovery = true
				case strings.Contains(cmd, "rm -rf"):
					destructive = true
				}
				if strings.Contains(cmd, "SECRET_SENTINEL") {
					t.Error("effective value in command")
				}
				return remote.CommandResult{}, nil
			}}
			d := driver.NewDockerComposeDriver(rm, nil)
			ctx := t.Context()
			switch {
			case strings.HasPrefix(failure, "residual") || failure == "unknown resources" || failure == "nested mount":
				if err := d.Remove(ctx, driver.RemoveComposeRequest{ControlRequest: driver.ControlRequest{WorkloadRef: ref}, PurgeVolumes: true}); err == nil || destructive {
					t.Error("unconfirmed removal discarded project")
				}
			case failure == "missing service":
				state, err := d.SyncStatus(ctx, driver.SyncStatusRequest{WorkloadRef: ref})
				if err != nil || state != "failed" {
					t.Fatalf("state=%q err=%v", state, err)
				}
			default:
				_, err := d.Deploy(ctx, driver.DeployComposeRequest{WorkloadRef: ref, ComposeYAML: "services: {}", PullBeforeUp: true, Output: &out})
				if strings.HasPrefix(failure, "outside") && (err == nil || !strings.Contains(err.Error(), "unsafe host bind")) {
					t.Errorf("external bind reached activation: %v", err)
				}
				if err == nil || published {
					t.Errorf("failed candidate overwritten published files or succeeded: published=%v err=%v", published, err)
				}
				if failure == "mkdir unconfirmed" && !recovery {
					t.Error("no bounded ownership-checked cleanup attempt")
				}
				if failure == "mkdir collision" && recovery {
					t.Error("cleanup after collision")
				}
				if strings.Contains(out.String(), "SECRET_SENTINEL") {
					t.Error("effective configuration in output")
				}
			}
		})
	}
}
