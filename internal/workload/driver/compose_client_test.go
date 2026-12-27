package driver

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/kongshan4219/stackpier/internal/remote"
)

func TestMissingEngineContextFailsClosed(t *testing.T) {
	s := &stubPreflightExec{fn: func(cmd string) (remote.CommandResult, error) {
		if strings.Contains(cmd, "probe_client DIRECT") {
			return remote.CommandResult{Stdout: "UID=0\nDIRECT_ENGINE=fixture\nDIRECT_ENDPOINT=unix:///run/test-engine.sock\nDIRECT_COMPOSE=true\nDIRECT_INFO=ok"}, nil
		}
		return remote.CommandResult{Stdout: "unrelated project logs"}, nil
	}}
	_, err := NewDockerComposeDriver(s, nil).ReadLogs(t.Context(), ReadLogsRequest{WorkloadRef: WorkloadRef{Target: remote.Target{Username: "root"}, Slug: "test", ManagedRoot: "/opt/stackpier"}})
	if err == nil {
		t.Fatal("missing ownership context allowed project access")
	}
}

// Exercise the generated argv/environment against a stand-in for Compose
// v2.39.4 projectOrName: with -f it loads the model even when -p is explicit;
// on a load error a nonempty COMPOSE_PROJECT_NAME silently selects name-only down.
func TestModelDownRejectsProjectNameFallback(t *testing.T) {
	sh, err := exec.LookPath("sh")
	if err != nil {
		t.Skip("requires sh")
	}
	dir := t.TempDir()
	const cli = `#!/bin/sh
[ "$1" = compose ] || exit 2
shift
project=; model=
while [ "$#" -gt 0 ]; do
 case "$1" in -p) project=$2; shift 2;; -f) model=$2; shift 2;; *) shift;; esac
done
[ -n "$model" ] || exit 3
if [ ! -f "$model" ]; then
 project=${COMPOSE_PROJECT_NAME:-}; [ -n "$project" ] || exit 17
fi
printf 'down %s\n' "$project"`
	if err := os.WriteFile(filepath.Join(dir, "docker"), []byte(cli), 0700); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"resolved.json", "resources.json"} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(`{}`), 0600); err != nil {
			t.Fatal(err)
		}
	}
	for _, m := range []composeModel{{file: "resolved.json"}, {file: "resolved.json", override: "resources.json", env: "resources.env", mask: []string{"STACKPIER_REPLAY_SECRET"}}} {
		run := func() (string, error) {
			cmd := exec.Command(sh, "-c", `export PATH="$PWD:$PATH" COMPOSE_PROJECT_NAME=neighbor; `+m.command(dockerPrivilege{}, ComposeNamespace{ProjectName: "stackpier-blog", WorkloadDir: "."}, "down --remove-orphans"))
			cmd.Dir = dir
			b, err := cmd.CombinedOutput()
			return strings.TrimSpace(string(b)), err
		}
		if out, err := run(); err != nil || out != "down stackpier-blog" {
			t.Fatalf("valid model: output=%q err=%v", out, err)
		}
		if m.override == "" {
			m.file = "missing.json"
		} else {
			m.override = "missing.json"
		}
		out, err := run()
		var exit *exec.ExitError
		if !errors.As(err, &exit) || exit.ExitCode() != 17 || out != "" {
			t.Errorf("failed model: output=%q err=%v, want a model error without down", out, err)
		}
	}
}

func TestComposePSLabelMap(t *testing.T) {
	state, err := ParseComposePSJSON(`[{"Service":"db","State":"running","Labels":{"com.docker.compose.oneoff":"True"}}]`)
	if err != nil || state != ObservedStateStopped {
		t.Fatalf("state=%q err=%v", state, err)
	}
}

func TestComposeRunCannotFillMissingService(t *testing.T) {
	for _, legacy := range []bool{false, true} {
		stub := &stubPreflightExec{fn: func(cmd string) (remote.CommandResult, error) {
			if strings.Contains(cmd, "ps -a") {
				if legacy {
					return remote.CommandResult{Stdout: `[{"ID":"abcd","Service":"web","State":"running"},{"ID":"def0","Service":"db","State":"running"}]`}, nil
				}
				return remote.CommandResult{Stdout: `{"Service":"web","State":"running","Labels":"com.docker.compose.oneoff=False"}
{"Service":"db","State":"running","Labels":"other=value,com.docker.compose.oneoff=True"}`}, nil
			}
			if strings.Contains(cmd, "label=com.docker.compose.oneoff=False") && strings.Contains(cmd, "label=com.docker.compose.project=demo") {
				return remote.CommandResult{Stdout: "abcd\n"}, nil
			}
			return remote.CommandResult{ExitCode: 1}, nil
		}}
		d := NewDockerComposeDriver(stub, nil)
		state, err := d.queryComposeState(t.Context(), remote.Target{Username: "root"}, dockerPrivilege{}, "demo", map[string]bool{"web": true, "db": true})
		if err != nil || state != ObservedStateFailed {
			t.Fatalf("legacy=%v state=%s error=%v", legacy, state, err)
		}
	}
}

func TestStagingLostAcknowledgementOwnership(t *testing.T) {
	sh, err := exec.LookPath("sh")
	if err != nil {
		t.Skip("requires sh")
	}
	dir := t.TempDir()
	for _, collision := range []bool{false, true} {
		stub := &stubPreflightExec{}
		stage := StageDirPrefix + "recovery-test"
		execShell := func(script string) error {
			cmd := exec.Command(sh, "-c", script)
			cmd.Dir = dir
			return cmd.Run()
		}
		if collision {
			if err := os.Mkdir(filepath.Join(dir, "stage"), 0700); err != nil {
				t.Fatal(err)
			}
		}
		stub.fn = func(cmd string) (remote.CommandResult, error) {
			cmd = strings.ReplaceAll(cmd, stage, "stage")
			if strings.Contains(cmd, "mkdir -m") {
				if err := execShell(cmd); (err == nil) == collision {
					t.Fatalf("unexpected fixture mkdir result: %v", err)
				}
				return remote.CommandResult{}, errors.New("lost SSH acknowledgement")
			}
			err := execShell(`stat() { printf '%s:700' "$(id -u)"; }; ` + cmd)
			if err != nil {
				return remote.CommandResult{ExitCode: 1}, nil
			}
			return remote.CommandResult{}, nil
		}
		d := NewDockerComposeDriver(stub, nil)
		if err := d.createStageDir(t.Context(), remote.Target{Username: "root"}, stage, nil); err == nil {
			t.Fatal("lost acknowledgement accepted")
		}
		_, err := os.Stat(filepath.Join(dir, "stage"))
		if collision && err != nil || !collision && !os.IsNotExist(err) {
			t.Fatalf("collision=%t stat=%v", collision, err)
		}
	}
}

// Exercise the real Compose model loader twice, replacing the final action with
// offline config. This catches serialization, profile and project-directory drift.
func TestOfflineComposeCandidateReplay(t *testing.T) {
	for _, published := range []bool{false, true} {
		name := map[bool]string{false: "first", true: "update"}[published]
		for _, p := range []string{"relative", "managed-absolute"} {
			for _, base := range []string{"literal", "interpolated"} {
				t.Run(p+"/"+base+"/"+name, func(t *testing.T) {
					testOfflineComposeCandidateReplay(t, published, base == "interpolated", p == "managed-absolute")
				})
			}
		}
	}
}

type localUpload struct{}

func (localUpload) Upload(_ context.Context, _ remote.Target, file string, r io.Reader) error {
	data, err := io.ReadAll(r)
	if err != nil {
		return err
	}
	return os.WriteFile(file, data, 0600)
}

func testOfflineComposeCandidateReplay(t *testing.T, published, interpolatedBase, absolute bool) {
	bin := os.Getenv("STACKPIER_TEST_COMPOSE")
	if bin == "" {
		t.Skip("requires standalone Compose v2")
	}
	sh, err := exec.LookPath("sh")
	if err != nil {
		t.Skip("requires POSIX sh")
	}
	dir := t.TempDir()
	if err := os.Mkdir(filepath.Join(dir, "stage"), 0700); err != nil {
		t.Fatal(err)
	}
	local := func(p string) string { return filepath.ToSlash(filepath.Join(dir, p)) }
	envFile := ".env"
	if absolute {
		envFile = local("published/.env")
	}
	profileEnv := envFile
	if !absolute {
		profileEnv = "../published/.env" // resolves to the same managed file
	}
	values := map[string]string{
		"BASE_SERVICE": "base", "TENANT_ENV_FILE": profileEnv, "ORDER": "candidate", "BASE_ONLY": "from-base-env",
		"HOME": "tenant", "LC_ALL": "tenant-locale", "DOCKER_CONFIG": "tenant-config",
		"DOCKER_HOST": "unix:///tenant.sock", "DOCKER_CONTEXT": "tenant-context",
		"VOL": "./tenant-data", "COMPOSE_PROFILES": "chosen", "SECRET": `argv-sentinel-a'\"\\$LC_ALL`,
	}
	env, err := RenderComposeEnvFile(values)
	if err != nil {
		t.Fatal(err)
	}
	files := map[string]string{"docker": `#!/bin/sh
if [ "$1" = --host ]; then shift 2; fi
if [ "$1" = --config ]; then shift 2; fi
[ "$1" = compose ] || exit 2
shift
# Reject anything but the offline config forms this fixture exercises.
check_config() {
 while [ "$#" -ge 2 ]; do
  case "$1" in -f|-p|--project-directory|--profile|--env-file) shift 2;; *) break;; esac
 done
 [ "$1" = config ] || return 1
 shift
 for arg do
  case "$arg" in --format|json|--environment|--no-interpolate|--no-normalize|--no-path-resolution|--no-consistency) ;; *) return 1;; esac
 done
}
check_config "$@" || exit 2
exec "$COMPOSE_TEST_BIN" "$@"`, "stage/env": env, "stage/compose.yaml": `services:
  base: {image: example, env_file: "` + envFile + `"}
  web:
    extends: &base-ref {service: &base-name "${BASE_SERVICE:?missing base}"}
    labels: {literal-path: "` + envFile + `"}
    secrets: [token]
    configs: [settings]
    volumes: ["${VOL}:/data"]
    environment: ["VALUE=${SECRET}", "LOCALE=${LC_ALL}", "CLIENT=${HOME}", "CFG=${DOCKER_CONFIG}", "HOST=${DOCKER_HOST}", "CTX=${DOCKER_CONTEXT}"]
  reset: {extends: *base-ref, env_file: !reset []}
  replaced: {extends: *base-name, env_file: !override [.extra.env]}
  chosen: {image: example, profiles: [chosen], env_file: ["${TENANT_ENV_FILE:-.env}", {path: .extra.env, format: raw}, {path: .missing.env, required: false}]}
  omitted: {extends: *base-ref, profiles: [other], env_file: !override [.required-but-not-selected.env]}
secrets: {token: {environment: DOCKER_HOST}}
configs: {settings: {environment: HOME}}
`}
	if !interpolatedBase {
		files["stage/compose.yaml"] = strings.ReplaceAll(files["stage/compose.yaml"], "${BASE_SERVICE:?missing base}", "base")
	}
	if err := os.Mkdir(local("published"), 0700); err != nil {
		t.Fatal(err)
	}
	files["published/.extra.env"] = "EXTRA=$HOME\nORDER=last\n"
	if published {
		// A stale read must fail even if an intermediate config discards its output.
		// Enable this file only for the published control replay below.
		t.Setenv("STACKPIER_TEST_CONTROL_REPLAY", "")
		files["published/.env"] = "SECRET='previous'\nPUBLISHED_ONLY='previous-only'\nGUARD=${STACKPIER_TEST_CONTROL_REPLAY:?unexpected published env read}\n"
		files["published/compose.yaml"] = `services: {app: {image: example, configs: [settings]}}
configs: {settings: {environment: SECRET}}`
	}
	for p, data := range files {
		if err := os.WriteFile(filepath.Join(dir, p), []byte(data), 0700); err != nil {
			t.Fatal(err)
		}
	}
	ns := ComposeNamespace{WorkloadDir: local("published"), ComposePath: local("stage/compose.yaml"), EnvPath: local("stage/env"), ProjectName: "stackpier-replay"}
	model := local("stage/resolved.json")
	priv := dockerPrivilege{engine: ComposeEngine{Endpoint: "unix:///run/user/1000/docker.sock"}}
	run := func(cmdText string) (remote.CommandResult, error) {
		if strings.Contains(cmdText, "argv-sentinel") {
			t.Fatal("candidate secret in remote command")
		}
		cmd := exec.Command(sh, "-c", `unset BASE_SERVICE; export PATH="$PWD:$PATH" LC_ALL=C VOL=./wrong COMPOSE_PROFILES=other DOCKER_CONTEXT=client-context DOCKER_HOST=unix:///client.sock; `+cmdText)
		cmd.Dir = dir
		cmd.Env = append(os.Environ(), "COMPOSE_TEST_BIN="+filepath.ToSlash(bin))
		out, err := cmd.Output()
		var exit *exec.ExitError
		if errors.As(err, &exit) {
			t.Logf("offline command exited %d", exit.ExitCode())
			return remote.CommandResult{ExitCode: exit.ExitCode(), Stderr: string(exit.Stderr)}, nil
		}
		return remote.CommandResult{Stdout: string(out)}, err
	}
	d := NewDockerComposeDriver(&stubPreflightExec{fn: run}, localUpload{})
	ns, err = d.candidateConfigInput(t.Context(), remote.Target{Username: "root"}, priv, ns)
	if err != nil {
		t.Fatal(err)
	}
	cfgModel, err := d.effectiveConfig(t.Context(), remote.Target{Username: "root"}, priv, ns, model)
	if err != nil {
		t.Fatal(err)
	}
	for _, cmdText := range []string{composeConfigCmd(priv, ns, ""), cfgModel.model.command(priv, ns, "config --format json")} {
		res, err := run(cmdText)
		if err != nil {
			t.Fatal(err)
		}
		out := []byte(res.Stdout)
		var cfg struct {
			Services map[string]struct {
				Image       string
				Environment map[string]string
				Labels      map[string]string
				Volumes     []struct{ Source string }
			}
		}
		if err := json.Unmarshal(out, &cfg); err != nil {
			t.Fatal(err)
		}
		if strings.Contains(cmdText, "--profile") {
			var resources struct {
				Secrets, Configs map[string]struct{ Environment string }
			}
			if err := json.Unmarshal(out, &resources); err != nil {
				t.Fatal(err)
			}
			cmd := exec.Command(sh, "-c", `export PATH="$PWD:$PATH" HOME=login STACKPIER_REPLAY_HOME=wrong; `+strings.Replace(cmdText, "config --format json", "config --environment", 1))
			cmd.Dir = dir
			cmd.Env = append(os.Environ(), "COMPOSE_TEST_BIN="+filepath.ToSlash(bin))
			environ, err := cmd.Output()
			if err != nil {
				t.Fatal(err)
			}
			for key, want := range map[string]string{resources.Secrets["token"].Environment: values["DOCKER_HOST"], resources.Configs["settings"].Environment: values["HOME"]} {
				if !strings.Contains("\n"+strings.ReplaceAll(string(environ), "\r\n", "\n")+"\n", "\n"+key+"="+want+"\n") {
					t.Error("indirect resource read incorrect replay environment")
				}
			}
		}
		web := cfg.Services["web"]
		if web.Image != "example" {
			t.Fatal("web did not inherit the base image")
		}
		phase := "candidate"
		if strings.Contains(cmdText, "--profile") {
			phase = "replay"
		}
		if web.Environment["BASE_ONLY"] != "from-base-env" {
			t.Errorf("%s: inheriting service lost base-only value", phase)
		}
		for _, child := range []string{"reset", "replaced"} {
			svc := cfg.Services[child]
			if svc.Image != "example" {
				t.Errorf("%s: %s did not inherit the base image", phase, child)
			}
			if _, leaked := svc.Environment["BASE_ONLY"]; leaked {
				t.Errorf("%s: %s inherited the base env_file", phase, child)
			}
		}
		if cfg.Services["replaced"].Environment["ORDER"] != "last" {
			t.Errorf("%s: !override lost .extra.env", phase)
		}
		if _, found := cfg.Services["omitted"]; found || len(cfg.Services) != 5 {
			t.Fatalf("%s: unexpected profile selection", phase)
		}
		for name, svc := range cfg.Services {
			if _, stale := svc.Environment["PUBLISHED_ONLY"]; stale {
				t.Errorf("%s: %s read the published env_file", phase, name)
			}
		}
		if got := cfg.Services["chosen"].Environment["SECRET"]; got != strings.ReplaceAll(values["SECRET"], "$", "$$") {
			t.Errorf("%s: selected profile did not read candidate env_file through interpolated path", phase)
		}
		if cfg.Services["chosen"].Environment["EXTRA"] != "$$HOME" || cfg.Services["chosen"].Environment["ORDER"] != "last" {
			t.Fatal("second env_file lost its raw format or precedence")
		}
		if web.Labels["literal-path"] != envFile {
			t.Fatal("managed path was rewritten outside env_file")
		}
		if len(web.Volumes) != 1 || filepath.ToSlash(web.Volumes[0].Source) != local("published/tenant-data") {
			t.Fatal("bind source not resolved relative to published project")
		}
		want := map[string]string{"SECRET": strings.ReplaceAll(values["SECRET"], "$", "$$"), "LOCALE": values["LC_ALL"], "VALUE": strings.ReplaceAll(values["SECRET"], "$", "$$"), "CLIENT": values["HOME"], "CFG": values["DOCKER_CONFIG"], "HOST": values["DOCKER_HOST"], "CTX": values["DOCKER_CONTEXT"]}
		for k, v := range want {
			if web.Environment[k] != v {
				t.Errorf("%s: incorrect round trip for %s", phase, k)
			}
		}
	}
	// Reject a separate candidate before checking the published files and replaying them.
	if published {
		bad := ns
		bad.ComposePath = local("rejected/compose.yaml")
		if err := os.Mkdir(local("rejected"), 0700); err != nil {
			t.Fatal(err)
		}
		body := strings.Replace(files["stage/compose.yaml"], "format: raw", "format: unknown-format", 1)
		if err := os.WriteFile(bad.ComposePath, []byte(body), 0600); err != nil {
			t.Fatal(err)
		}
		bad, err = d.candidateConfigInput(t.Context(), remote.Target{Username: "root"}, priv, bad)
		if err == nil {
			_, err = d.effectiveConfig(t.Context(), remote.Target{Username: "root"}, priv, bad, "")
		}
		if err == nil {
			t.Fatal("invalid candidate accepted")
		}
	}
	for _, name := range []string{"stage/compose.yaml", "stage/env", "published/compose.yaml", "published/.env"} {
		got, err := os.ReadFile(local(name))
		if want, exists := files[name]; exists {
			if err != nil || string(got) != want {
				t.Fatalf("resolver changed %s", name)
			}
		} else if !os.IsNotExist(err) {
			t.Fatalf("resolver created %s", name)
		}
	}
	if published {
		t.Setenv("STACKPIER_TEST_CONTROL_REPLAY", "enabled")
		ns.ComposePath, ns.EnvPath = local("published/compose.yaml"), local("published/.env")
		control, err := d.effectiveConfig(t.Context(), remote.Target{Username: "root"}, priv, ns, local("stage/control.json"))
		if err != nil {
			t.Fatal(err)
		}
		out, err := run(control.model.command(priv, ns, "config --environment"))
		if err != nil || !strings.Contains(out.Stdout, "STACKPIER_REPLAY_SECRET=previous") {
			t.Fatal("control replay lost published config value")
		}
		// The Docker client has a DOCKER_HOST, but the published workload doesn't.
		ns.ComposePath = local("stage/missing-source.yaml")
		if err := os.WriteFile(ns.ComposePath, []byte(strings.Replace(files["published/compose.yaml"], "environment: SECRET", "environment: DOCKER_HOST", 1)), 0600); err != nil {
			t.Fatal(err)
		}
		if _, err := d.effectiveConfig(t.Context(), remote.Target{Username: "root"}, priv, ns, local("stage/missing.json")); err == nil {
			t.Fatal("control accepted login-only config source")
		}
	}
}

// Execute the production shell with a CLI stand-in. Only the config invocation
// may mask interpolation keys. The action must retain the client's credentials.
func TestComposeClientEnvironment(t *testing.T) {
	sh, err := exec.LookPath("sh")
	if err != nil {
		t.Skip("requires sh")
	}
	dir := t.TempDir()
	files := map[string]string{"env": "# Managed by StackPier\nHOME='workload-home'\nLC_ALL='workload-locale'\nCOLLIDE='file'\n", "docker": `#!/bin/sh
case " $* ${DOCKER_HOST-} " in *unix:///run/user/1000/docker.sock*) ;; *) exit 41;; esac
case " $* " in *' config '*)
 [ -z "${HOME+x}${LC_ALL+x}${COLLIDE+x}" ] || exit 42
 if [ -n "${DOCKER_CONFIG-}" ]; then
  case " $* " in *' --config client-config '*) ;; *) exit 43;; esac
 else
  case " $* " in *' --config '*) exit 43;; esac
 fi
 printf '%s\n' '{"services":{"web":{"image":"example"}}}' ;;
 *' pull '*) [ "$HOME" = client-home ] && [ "$DOCKER_CONFIG" = client-config ] && grep -q '"services"' resolved.json || exit 44;;
esac
`}
	for name, body := range files {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0700); err != nil {
			t.Fatal(err)
		}
	}
	ns := ComposeNamespace{WorkloadDir: ".", EnvPath: "env", ComposePath: "compose.yaml", ProjectName: "stackpier-demo"}
	priv := dockerPrivilege{engine: ComposeEngine{Endpoint: "unix:///run/user/1000/docker.sock"}}
	t.Run("client discovers its defaults when HOME and DOCKER_CONFIG are unset", func(t *testing.T) {
		cmd := exec.Command(sh, "-c", `export PATH="$PWD:$PATH"; unset HOME DOCKER_CONFIG; `+composeConfigCmd(priv, ns, ""))
		cmd.Dir = dir
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("default client config lookup failed: %v %s", err, out)
		}
	})
	for _, action := range []string{composeConfigCmd(priv, ns, "resolved.json"), (composeModel{file: "resolved.json"}).command(priv, ns, "pull")} {
		cmd := exec.Command(sh, "-c", `export PATH="$PWD:$PATH" HOME=client-home DOCKER_CONFIG=client-config LC_ALL=C COLLIDE=ssh DOCKER_CONTEXT=foreign; `+action)
		cmd.Dir = dir
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("%s lost client or interpolation environment: %v %s", action, err, out)
		}
	}
}
