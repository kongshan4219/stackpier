package driver

import (
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/kongshan4219/stackpier/internal/apperr"
	"github.com/kongshan4219/stackpier/internal/remote"
)

// Only config is delegated to the standalone parser. No Engine or real sudo.
func TestOfflineComposeExplicitPWD(t *testing.T) {
	bin := os.Getenv("STACKPIER_TEST_COMPOSE")
	if bin == "" {
		t.Skip("requires standalone Compose v2")
	}
	sh, err := exec.LookPath("sh")
	if err != nil {
		t.Skip("requires POSIX sh")
	}
	dir := t.TempDir()
	file := func(name string) string { return filepath.ToSlash(filepath.Join(dir, name)) }
	write := func(name, body string) {
		t.Helper()
		if err := os.WriteFile(file(name), []byte(body), 0700); err != nil {
			t.Fatal(err)
		}
	}
	const secret = "pwd-argv-sentinel"
	write("docker", `#!/bin/sh
for a do case "$a" in *pwd-argv-sentinel*) exit 91;; */compose.yaml) : > workload-read;; esac; done
[ "$1" != --host ] || shift 2
[ "$1" != --config ] || shift 2
[ "$1" = compose ] || exit 92
shift
case " $* " in *' config --format json ') exec "$STACKPIER_TEST_COMPOSE" "$@";; *) exit 93;; esac`)
	write("env", `#!/bin/sh
for a do case "$a" in *pwd-argv-sentinel*) exit 91;; esac; done
exec /usr/bin/env "$@"`)
	write("sudo", `#!/bin/sh
for a do case "$a" in *pwd-argv-sentinel*) exit 91;; esac; done
[ "$1" = -n ] || exit 94
shift
unset PWD
: > sudo-called
exec "$@"`)
	write("compose.yaml", `services: {web: {image: scratch, environment: {VALUE: "${PWD}", PWD: service-only, LOGIN: "${literal:?client env lost}"}}}`)
	ns := ComposeNamespace{WorkloadDir: file("."), ComposePath: file("compose.yaml"), EnvPath: file("managed.env"), ProjectName: "stackpier-pwd"}
	run := func(s string) (remote.CommandResult, error) {
		if strings.Contains(s, secret) {
			t.Fatal("workload PWD in command")
		}
		cmd := exec.Command(sh, "-c", `export PATH="$PWD:$PATH" literal=login; `+s)
		cmd.Dir = dir
		cmd.Env = append(os.Environ(), "STACKPIER_TEST_COMPOSE="+filepath.ToSlash(bin))
		out, err := cmd.Output()
		var x *exec.ExitError
		if errors.As(err, &x) {
			return remote.CommandResult{ExitCode: x.ExitCode(), Stdout: string(out), Stderr: string(x.Stderr)}, nil
		}
		return remote.CommandResult{Stdout: string(out)}, err
	}
	checkMismatch := func(err error) {
		t.Helper()
		var appErr *apperr.AppError
		if !errors.As(err, &appErr) || appErr.Code != apperr.CodeValidationError || strings.Contains(err.Error(), secret) {
			t.Fatal("expected value-free validation error")
		}
		details, _ := appErr.Details.(map[string]any)
		if details["field"] != "env.PWD" || details["reason"] != "compose_pwd_mismatch" {
			t.Fatal("expected explicit PWD mismatch")
		}
	}
	for _, sudo := range []bool{false, true} {
		priv := dockerPrivilege{dockerSudo: sudo, engine: ComposeEngine{Endpoint: "unix:///never"}}
		write("managed.env", "")
		readValue := func() string {
			t.Helper()
			r, err := run(composeConfigCmd(priv, ns, ""))
			var cfg struct {
				Services map[string]struct{ Environment map[string]string }
			}
			if err != nil || r.ExitCode != 0 || json.Unmarshal([]byte(r.Stdout), &cfg) != nil || cfg.Services["web"].Environment["PWD"] != "service-only" {
				t.Fatal("valid config did not resolve")
			}
			return cfg.Services["web"].Environment["VALUE"]
		}
		cwd := readValue()
		if cwd == "" {
			t.Fatal("expected Compose's native working directory")
		}
		for _, value := range []string{cwd, "", secret + `='$HOME\`} {
			env, err := RenderComposeEnvFile(map[string]string{"PWD": value})
			if err != nil {
				t.Fatal(err)
			}
			write("managed.env", env)
			if value == cwd {
				if readValue() != value {
					t.Error("matching explicit PWD changed")
				}
				if err := os.Remove(file("workload-read")); err != nil {
					t.Fatal(err)
				}
				continue
			}
			d := NewDockerComposeDriver(&stubPreflightExec{fn: run}, localUpload{})
			model := file("resolved.json")
			_, err = d.effectiveConfig(t.Context(), remote.Target{}, priv, ns, model)
			checkMismatch(err)
			if value != "" {
				// File-reference interpolation also runs config before effectiveConfig.
				_, err = d.prepareCandidate(t.Context(), remote.Target{}, priv, ns, `services: {web: {image: scratch, env_file: "${PWD}"}}`)
				checkMismatch(err)
			}
			if _, err := os.Stat(model); !os.IsNotExist(err) {
				t.Error("incorrect model reached snapshot")
			}
			if _, err := os.Stat(file("workload-read")); !os.IsNotExist(err) {
				t.Error("workload model opened before PWD check")
			}
		}
	}
	if _, err := os.Stat(file("sudo-called")); err != nil {
		t.Fatal("sudo path not exercised")
	}
}
