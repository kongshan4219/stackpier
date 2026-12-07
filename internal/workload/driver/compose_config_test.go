package driver_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/kongshan4219/stackpier/internal/apperr"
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

func TestComposeDeployPrebuiltImages(t *testing.T) {
	for _, tc := range []struct{ name, image, state string }{
		{"build only", "", "running"},
		{"image and build running", "example", "running"},
		{"image and build stopped", "example", "stopped"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var out bytes.Buffer
			rm := &mockStreamRemote{customComposeConfig: true, execFn: func(_ context.Context, _ remote.Target, cmd string) (remote.CommandResult, error) {
				switch {
				case isDockerProbeCmd(cmd):
					return formatDockerProbeOutput(dockerProbeSpec{uid: 0, directCompose: true, directInfoOK: true}), nil
				case isComposePathCheckCmd(cmd):
					return remote.CommandResult{Stdout: "COMPOSE_FILE_EXISTS=false\nENV_FILE_EXISTS=false"}, nil
				case strings.Contains(cmd, "config --format json"):
					image := ""
					if tc.image != "" {
						image = `"image":"example",`
					}
					return remote.CommandResult{Stdout: `{"services":{"web":{` + image + `"build":{"context":"/private/BUILD_SENTINEL"}}}}`}, nil
				case strings.Contains(cmd, "ps -a --format json"):
					return remote.CommandResult{Stdout: fmt.Sprintf(`[{"Labels":"com.docker.compose.oneoff=False","Service":"web","State":%q}]`, tc.state)}, nil
				}
				return remote.CommandResult{}, nil
			}}
			req := driver.DeployComposeRequest{
				WorkloadRef:  driver.WorkloadRef{ComposeEngine: testComposeEngine(), Target: rootTarget(), ManagedRoot: "/opt/stackpier", Slug: "web"},
				ComposeYAML:  "services: {web: {image: '${IMAGE}', build: ./BUILD_SENTINEL}}",
				Env:          map[string]string{"IMAGE": tc.image},
				DesiredState: tc.state,
				PullBeforeUp: true,
				Output:       &out,
			}
			if tc.image != "" {
				req.PrepareVolumes = testEmptyVolumeJournal(t, true)
			}
			res, err := driver.NewDockerComposeDriver(rm, nil).Deploy(t.Context(), req)
			var sawUp bool
			for _, c := range rm.snapshotCmds() {
				if strings.Contains(c.Cmd, " up ") {
					sawUp = true
					if !strings.Contains(" "+c.Cmd+" ", " --no-build ") {
						t.Error("compose up allowed a build")
					}
				}
				if tc.image == "" && (strings.Contains(c.Cmd, "mkdir -p") || strings.Contains(c.Cmd, "install -m") || strings.HasSuffix(c.Cmd, " pull") || sawUp) {
					t.Fatal("build-only candidate reached publication or image actions")
				}
			}
			if tc.image == "" {
				appErr := assertAppErr(t, err, http.StatusBadRequest, apperr.CodeValidationError)
				details, _ := appErr.Details.(map[string]any)
				if details["field"] != "spec.compose_yaml" || details["reason"] != "image_required" || strings.Contains(appErr.Message+out.String(), "BUILD_SENTINEL") {
					t.Fatalf("unexpected build-only diagnostic: %v", appErr)
				}
			} else if err != nil || !sawUp || res.ObservedState != tc.state {
				t.Fatalf("image deployment: observed=%q up=%t err=%v", res.ObservedState, sawUp, err)
			}
		})
	}
}

func TestComposeControlLegacyBuildOnly(t *testing.T) {
	for _, action := range []string{"start", "restart", "stop"} {
		t.Run(action, func(t *testing.T) {
			host := m4RestartHost()
			base := host.execFn
			var acted bool
			host.execFn = func(ctx context.Context, target remote.Target, cmd string) (remote.CommandResult, error) {
				if strings.Contains(cmd, " config --format json") {
					return remote.CommandResult{Stdout: `{"services":{"web":{"build":{"context":"/legacy"}}}}`}, nil
				}
				if strings.HasSuffix(cmd, " "+action) {
					acted = true
				}
				if acted && action == "stop" && strings.Contains(cmd, " ps -a --format json") {
					return remote.CommandResult{Stdout: `[{"Service":"web","State":"exited","ExitCode":0,"Labels":"com.docker.compose.oneoff=False"}]`}, nil
				}
				return base(ctx, target, cmd)
			}
			d := driver.NewDockerComposeDriver(host, nil)
			control := d.Start
			if action == "restart" {
				control = d.Restart
			} else if action == "stop" {
				control = d.Stop
			}
			state, err := control(t.Context(), driver.ControlRequest{WorkloadRef: driver.WorkloadRef{
				Target: rootTarget(), ManagedRoot: "/opt/stackpier", Slug: "web", ComposeEngine: testComposeEngine(),
			}})
			if action == "stop" {
				if err != nil || !acted || state != driver.ObservedStateStopped {
					t.Fatalf("stop must remain available: acted=%t state=%q err=%v", acted, state, err)
				}
				return
			}
			appErr := assertAppErr(t, err, http.StatusBadRequest, apperr.CodeValidationError)
			details, _ := appErr.Details.(map[string]any)
			if acted || details["reason"] != "image_required" {
				t.Fatalf("expected image_required before %s: acted=%t err=%v", action, acted, err)
			}
		})
	}
}

func TestComposeCandidateAndProjectChecks(t *testing.T) {
	ref := driver.WorkloadRef{ComposeEngine: testComposeEngine(), Target: rootTarget(), ManagedRoot: "/opt/stackpier", Slug: "web"}
	for _, failure := range []string{"unconfirmed paths", "bad yaml", "control env bind", "control compose bind", "workload dir bind", "ancestor bind", "external control alias", "bind ownership", "mounted bind", "nested mount", "pull", "up", "missing service", "residual container", "residual network", "unknown resources", "mkdir unconfirmed", "mkdir collision"} {
		t.Run(failure, func(t *testing.T) {
			var published, destructive, recovery bool
			var out bytes.Buffer
			rm := &mockStreamRemote{customComposeConfig: true, customCheck: true, directoryReply: func(uri string) (int, any) {
				filter := directoryProjectQuery("web")
				switch {
				case failure == "unknown resources" && uri == allURI:
					return 500, nil
				case failure == "residual container" && uri == allURI+"&"+filter, failure == "residual network" && uri == directoryAPI+"/networks?"+filter:
					return 200, []any{map[string]string{"Id": "resource-id"}}
				}
				return 0, nil
			}, execFn: func(_ context.Context, _ remote.Target, cmd string) (remote.CommandResult, error) {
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
				case strings.Contains(cmd, "/proc/self/mountinfo") && (failure == "nested mount" || failure == "mounted bind"):
					return remote.CommandResult{ExitCode: 1}, nil
				case strings.Contains(cmd, "BIND_CHECK_OK") && (failure == "bind ownership" || failure == "external control alias"):
					return remote.CommandResult{ExitCode: 1}, nil
				case strings.Contains(cmd, "config --format json"):
					if failure == "bad yaml" {
						return remote.CommandResult{ExitCode: 1, Stderr: "SECRET_SENTINEL"}, nil
					}
					switch failure {
					case "control env bind":
						return remote.CommandResult{Stdout: `{"services":{"web":{"image":"example","volumes":[{"type":"bind","source":"/opt/stackpier/workloads/web/.env","read_only":true}]}}}`}, nil
					case "control compose bind":
						return remote.CommandResult{Stdout: `{"services":{"web":{"image":"example","volumes":[{"type":"bind","source":"/opt/stackpier/workloads/web/compose.yaml","read_only":true}]}}}`}, nil
					case "workload dir bind":
						return remote.CommandResult{Stdout: `{"services":{"web":{"image":"example","volumes":[{"type":"bind","source":"/opt/stackpier/workloads/web"}]}}}`}, nil
					case "ancestor bind":
						return remote.CommandResult{Stdout: `{"services":{"web":{"image":"example","volumes":[{"type":"bind","source":"/opt/stackpier"}]}}}`}, nil
					case "external control alias":
						return remote.CommandResult{Stdout: `{"services":{"web":{"image":"example","volumes":[{"type":"bind","source":"/outside/SECRET_SENTINEL","read_only":true}]}}}`}, nil
					case "bind ownership", "mounted bind":
						return remote.CommandResult{Stdout: `{"services":{"web":{"image":"example","volumes":[{"type":"bind","source":"/opt/stackpier/workloads/web/SECRET_SENTINEL"}]}}}`}, nil
					}
					return remote.CommandResult{Stdout: `{"services":{"web":{"image":"example"},"db":{"image":"db"}}}`}, nil
				case strings.Contains(cmd, "ps -a --format json"):
					return remote.CommandResult{Stdout: `[{"State":"running","Labels":"com.docker.compose.oneoff=False","Service":"web"}]`}, nil
				case strings.Contains(cmd, " pull") && failure == "pull", strings.Contains(cmd, " up -d") && failure == "up":
					return remote.CommandResult{ExitCode: 1}, nil
				case strings.Contains(cmd, " down"):
					if failure == "nested mount" {
						return remote.CommandResult{}, nil
					}
					return remote.CommandResult{ExitCode: 1, Stderr: "no configuration file provided"}, nil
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
				if err := d.Remove(ctx, driver.RemoveComposeRequest{ControlRequest: driver.ControlRequest{WorkloadRef: ref}}); err == nil || destructive {
					t.Error("unconfirmed removal discarded project")
				}
			case failure == "missing service":
				state, err := d.SyncStatus(ctx, driver.SyncStatusRequest{WorkloadRef: ref})
				if err != nil || state != "failed" {
					t.Fatalf("state=%q err=%v", state, err)
				}
			default:
				req := driver.DeployComposeRequest{WorkloadRef: ref, ComposeYAML: "services: {}", PullBeforeUp: true, Output: &out}
				if failure == "pull" || failure == "up" {
					req.PrepareVolumes = testEmptyVolumeJournal(t, false)
				}
				_, err := d.Deploy(ctx, req)
				if failure == "mounted bind" && (err == nil || !strings.Contains(err.Error(), "host mounts")) {
					t.Fatalf("mounted bind reached activation: %v", err)
				}
				if (strings.HasPrefix(failure, "control ") || failure == "workload dir bind" || failure == "ancestor bind" || failure == "external control alias") &&
					(err == nil || !strings.Contains(err.Error(), "unsafe host bind")) {
					t.Errorf("%s reached activation: %v", failure, err)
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

func TestComposeExternalBindMountsContract(t *testing.T) {
	t.Parallel()
	ref := driver.WorkloadRef{ComposeEngine: testComposeEngine(), Target: rootTarget(), ManagedRoot: "/opt/stackpier", Slug: "web"}
	var out bytes.Buffer
	var sawBindCheck, sawWorkloadMountCheck, sawUp bool
	rm := &mockStreamRemote{
		customComposeConfig: true,
		customCheck:         true,
		execFn: func(_ context.Context, _ remote.Target, cmd string) (remote.CommandResult, error) {
			if strings.Contains(cmd, "SECRET_SENTINEL") {
				t.Errorf("external bind path leaked into command: %s", cmd)
			}
			switch {
			case isDockerProbeCmd(cmd):
				return formatDockerProbeOutput(dockerProbeSpec{uid: 0, dockerBin: true, directCompose: true, directInfoOK: true}), nil
			case isComposePathCheckCmd(cmd):
				return remote.CommandResult{Stdout: "COMPOSE_FILE_EXISTS=false\nENV_FILE_EXISTS=false\n"}, nil
			case strings.Contains(cmd, "config --format json"):
				return remote.CommandResult{
					Stdout: `{
						"services": {
							"web": {
								"image": "example",
								"volumes": [
									{"type":"bind","source":"/srv/shared/SECRET_SENTINEL","target":"/data"},
									{"type":"bind","source":"/etc/localtime","target":"/etc/localtime","read_only":true}
								]
							}
						},
						"volumes": {
							"extbind": {
								"name": "extbind",
								"external": true,
								"driver_opts": {"o":"bind","device":"/mnt/external/SECRET_SENTINEL"}
							}
						}
					}`,
				}, nil
			case strings.Contains(cmd, "BIND_CHECK_OK"):
				sawBindCheck = true
				return remote.CommandResult{Stdout: "BIND_CHECK_OK\n"}, nil
			case strings.Contains(cmd, "/proc/self/mountinfo"):
				sawWorkloadMountCheck = true
				return remote.CommandResult{}, nil
			case strings.Contains(cmd, " up -d"):
				sawUp = true
				return remote.CommandResult{}, nil
			case strings.Contains(cmd, "ps -a --format json"):
				return remote.CommandResult{Stdout: `[{"State":"running","Labels":"com.docker.compose.oneoff=False","Service":"web"}]`}, nil
			}
			return remote.CommandResult{}, nil
		},
	}

	var recordedVolumes []driver.ComposeVolumeUse
	req := driver.DeployComposeRequest{
		WorkloadRef:  ref,
		ComposeYAML:  "services: {web: {image: example}}",
		DesiredState: driver.ObservedStateRunning,
		Output:       &out,
		PrepareVolumes: func(_ context.Context, _ driver.ComposeEngine, uses []driver.ComposeVolumeUse) (func(context.Context) error, error) {
			recordedVolumes = append(recordedVolumes, uses...)
			return func(context.Context) error { return nil }, nil
		},
	}

	res, err := driver.NewDockerComposeDriver(rm, nil).Deploy(t.Context(), req)
	if err != nil {
		t.Fatalf("expected external admin-managed bind mounts to be allowed, got err=%v", err)
	}
	if res.ObservedState != driver.ObservedStateRunning || !sawUp {
		t.Fatalf("expected deploy activation to succeed: state=%q sawUp=%v", res.ObservedState, sawUp)
	}
	if !sawBindCheck {
		t.Fatal("expected external control-file alias check to run")
	}
	if sawWorkloadMountCheck {
		t.Fatal("external-only binds should not run workload_dir mountinfo check")
	}
	if len(recordedVolumes) != 1 || recordedVolumes[0].ActualName != "extbind" || !recordedVolumes[0].External {
		t.Fatalf("only declared external Docker volume should appear, never host bind paths; got %+v", recordedVolumes)
	}
	if strings.Contains(out.String(), "SECRET_SENTINEL") {
		t.Fatal("external bind path leaked into task output")
	}
}

func TestComposeExternalBindMounts_RejectsDirectoryBindMountAliases(t *testing.T) {
	t.Parallel()
	sh, err := exec.LookPath("sh")
	if err != nil {
		t.Skip("POSIX sh unavailable for external bind alias script verification")
	}

	const (
		managedRoot = "/opt/stackpier"
		slug        = "web"
		wd          = "/opt/stackpier/workloads/web"
	)

	cases := []struct {
		name      string
		bindSrc   string
		mountinfo string
		wantAllow bool
	}{
		{
			name:      "unrelated external path on root filesystem allowed",
			bindSrc:   "/srv/shared/data",
			mountinfo: "21 1 8:1 / / rw - ext4 /dev/root rw\n",
			wantAllow: true,
		},
		{
			name:    "direct bind mount alias of workload directory rejected",
			bindSrc: "/mnt/alias",
			mountinfo: "21 1 8:1 / / rw - ext4 /dev/root rw\n" +
				"42 21 8:1 /opt/stackpier/workloads/web /mnt/alias rw - ext4 /dev/root rw\n",
			wantAllow: false,
		},
		{
			name:    "bind mount alias of workload ancestor directory rejected",
			bindSrc: "/mnt/alias",
			mountinfo: "21 1 8:1 / / rw - ext4 /dev/root rw\n" +
				"42 21 8:1 /opt/stackpier /mnt/alias rw - ext4 /dev/root rw\n",
			wantAllow: false,
		},
		{
			name:    "external parent containing bind mount of workload directory rejected",
			bindSrc: "/mnt",
			mountinfo: "21 1 8:1 / / rw - ext4 /dev/root rw\n" +
				"42 21 8:1 /opt/stackpier/workloads/web /mnt/alias rw - ext4 /dev/root rw\n",
			wantAllow: false,
		},
		{
			name:    "nonexistent subpath under bind mount alias of workload directory rejected",
			bindSrc: "/mnt/alias/sub",
			mountinfo: "21 1 8:1 / / rw - ext4 /dev/root rw\n" +
				"42 21 8:1 /opt/stackpier/workloads/web /mnt/alias rw - ext4 /dev/root rw\n",
			wantAllow: false,
		},
		{
			name:    "underlying host path when managed_root is bind mounted rejected",
			bindSrc: "/backing/stackpier/workloads/web",
			mountinfo: "21 1 8:1 / / rw - ext4 /dev/root rw\n" +
				"42 21 8:1 /backing/stackpier /opt/stackpier rw - ext4 /dev/root rw\n",
			wantAllow: false,
		},
		{
			name:      "malformed mountinfo fails closed",
			bindSrc:   "/srv/shared/data",
			mountinfo: "garbled\n",
			wantAllow: false,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			dir := t.TempDir()
			miPath := filepath.Join(dir, "mountinfo")
			if err := os.WriteFile(miPath, []byte(tc.mountinfo), 0o600); err != nil {
				t.Fatal(err)
			}
			// Prepare a realpath stub so the shell script resolves pure POSIX test paths
			// deterministically on both Windows (MSYS) and Linux without requiring host dirs.
			binDir := filepath.Join(dir, "bin")
			if err := os.MkdirAll(binDir, 0o755); err != nil {
				t.Fatal(err)
			}
			rpStub := "#!/bin/sh\nwhile [ $# -gt 0 ]; do\n  case \"$1\" in\n    --) shift; break ;;\n    -*) shift ;;\n    *) break ;;\n  esac\ndone\nprintf '%s\\n' \"$1\"\n"
			if err := os.WriteFile(filepath.Join(binDir, "realpath"), []byte(rpStub), 0o755); err != nil {
				t.Fatal(err)
			}

			var capturedBindCmd string
			var extManifestBody string
			var extManifestRemote string

			var rm *mockStreamRemote
			rm = &mockStreamRemote{
				customComposeConfig: true,
				customCheck:         true,
				execFn: func(_ context.Context, _ remote.Target, cmd string) (remote.CommandResult, error) {
					switch {
					case isDockerProbeCmd(cmd):
						return formatDockerProbeOutput(dockerProbeSpec{uid: 0, dockerBin: true, directCompose: true, directInfoOK: true}), nil
					case isComposePathCheckCmd(cmd):
						return remote.CommandResult{Stdout: "COMPOSE_FILE_EXISTS=false\nENV_FILE_EXISTS=false\n"}, nil
					case strings.Contains(cmd, "config --format json"):
						return remote.CommandResult{
							Stdout: fmt.Sprintf(`{"services":{"web":{"image":"example","volumes":[{"type":"bind","source":%q,"target":"/data"}]}}}`, tc.bindSrc),
						}, nil
					case strings.Contains(cmd, "BIND_CHECK_OK"):
						capturedBindCmd = cmd
						// Materialize uploaded external-bind-paths in dir and run production script in real sh.
						u, ok := rm.uploadedBySuffix("/external-bind-paths")
						if !ok {
							t.Fatal("expected external-bind-paths upload")
						}
						extManifestRemote = u.Path
						extManifestBody = string(u.Content)
						localManifest := filepath.Join(dir, "external-bind-paths")
						if err := os.WriteFile(localManifest, []byte(extManifestBody), 0o600); err != nil {
							t.Fatal(err)
						}
						stageRemote := filepath.ToSlash(filepath.Dir(extManifestRemote))
						repl := strings.NewReplacer(
							extManifestRemote, toPOSIXTestPath(localManifest),
							stageRemote, toPOSIXTestPath(dir),
							"/proc/self/mountinfo", toPOSIXTestPath(miPath),
						)
						runCmd := "PATH=" + driver.ShellQuote(toPOSIXTestPath(binDir)) + ":\"$PATH\"; export PATH\n" + repl.Replace(cmd)
						c := exec.Command(sh, "-c", runCmd)
						c.Dir = dir
						var stdout, stderr bytes.Buffer
						c.Stdout = &stdout
						c.Stderr = &stderr
						err := c.Run()
						code := 0
						if err != nil {
							var exitErr *exec.ExitError
							if errors.As(err, &exitErr) {
								code = exitErr.ExitCode()
							} else {
								t.Fatalf("exec sh failed: %v", err)
							}
						}
						return remote.CommandResult{ExitCode: code, Stdout: stdout.String(), Stderr: stderr.String()}, nil
					case strings.Contains(cmd, "ps -a --format json"):
						return remote.CommandResult{Stdout: `[{"State":"running","Labels":"com.docker.compose.oneoff=False","Service":"web"}]`}, nil
					}
					return remote.CommandResult{}, nil
				},
			}

			req := driver.DeployComposeRequest{
				WorkloadRef:  driver.WorkloadRef{ComposeEngine: testComposeEngine(), Target: rootTarget(), ManagedRoot: managedRoot, Slug: slug},
				ComposeYAML:  "services: {web: {image: example}}",
				DesiredState: driver.ObservedStateRunning,
			}
			if tc.wantAllow {
				req.PrepareVolumes = testEmptyVolumeJournal(t, true)
			} else {
				req.PrepareVolumes = func(_ context.Context, _ driver.ComposeEngine, _ []driver.ComposeVolumeUse) (func(context.Context) error, error) {
					t.Fatalf("PrepareVolumes must not be invoked when external bind %q is rejected", tc.bindSrc)
					return nil, nil
				}
			}
			_, err := driver.NewDockerComposeDriver(rm, nil).Deploy(t.Context(), req)
			if capturedBindCmd == "" {
				t.Fatal("expected BIND_CHECK_OK script to be executed")
			}
			if tc.wantAllow {
				if err != nil {
					t.Fatalf("expected external bind %q to be allowed, got err=%v", tc.bindSrc, err)
				}
			} else {
				appErr := assertAppErr(t, err, http.StatusBadRequest, apperr.CodeValidationError)
				details, _ := appErr.Details.(map[string]any)
				if details["reason"] != "unsafe_bind_source" {
					t.Fatalf("expected unsafe_bind_source for %q, got %+v", tc.bindSrc, details)
				}
			}
		})
	}
}

func toPOSIXTestPath(p string) string {
	s := filepath.ToSlash(p)
	if len(s) >= 2 && s[1] == ':' && ((s[0] >= 'A' && s[0] <= 'Z') || (s[0] >= 'a' && s[0] <= 'z')) {
		return "/" + strings.ToLower(s[:1]) + s[2:]
	}
	return s
}
