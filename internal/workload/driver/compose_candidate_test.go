package driver

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/kongshan4219/stackpier/internal/remote"
)

// Adapter for staged-file differential tests, including the independent review
// overlay. Production always uses the exact caller-provided Compose YAML.
func (d *DockerComposeDriver) candidateConfigInput(ctx context.Context, target remote.Target, priv dockerPrivilege, ns ComposeNamespace) (ComposeNamespace, error) {
	res, err := d.exec.Exec(ctx, target, "cat -- "+ShellQuote(ns.ComposePath))
	if err != nil {
		return ns, safeComposeExecError(err)
	}
	if res.ExitCode != 0 {
		return ns, invalidComposeConfig()
	}
	return d.candidateConfigYAML(ctx, target, priv, ns, res.Stdout)
}

type failingCandidateUpload struct{}

func (failingCandidateUpload) Upload(context.Context, remote.Target, string, io.Reader) error {
	return errors.New("transport-secret")
}
func TestCandidatePrivateErrors(t *testing.T) {
	ns := ComposeNamespace{WorkloadDir: "/pub", ComposePath: "/stage/compose.yaml", EnvPath: "/stage/env"}
	stub := &stubPreflightExec{fn: func(string) (remote.CommandResult, error) {
		return remote.CommandResult{}, errors.New("transport-secret")
	}}
	d := NewDockerComposeDriver(stub, failingCandidateUpload{})
	_, err := d.candidateConfigYAML(t.Context(), remote.Target{Username: "root"}, dockerPrivilege{}, ns, `services: {app: {env_file: .env}}`)
	if err == nil || strings.Contains(err.Error(), "transport-secret") {
		t.Fatal("unsafe upload error")
	}
	_, err = d.candidateConfigInput(t.Context(), remote.Target{Username: "root"}, dockerPrivilege{}, ns)
	if err == nil || strings.Contains(err.Error(), "transport-secret") {
		t.Fatal("unsafe exec error")
	}
}

func TestCandidateRefusesBeforeRemoteRead(t *testing.T) {
	d := NewDockerComposeDriver(&stubPreflightExec{fn: func(string) (remote.CommandResult, error) {
		t.Fatal("unisolated remote command")
		return remote.CommandResult{}, nil
	}}, nil)
	ns := ComposeNamespace{WorkloadDir: "/pub", ComposePath: "/stage/compose.yaml", EnvPath: "/stage/env"}
	for _, raw := range []string{
		`include: [compose.yaml]`, `include: [{path: main.yaml, env_file: .env}]`, `include: ['https://example.invalid/file']`,
		`services: {app: {extends: {file: ../base.yaml, service: base}}}`, `services: {app: {env_file: '~/.env'}}`,
		`configs: {cfg: {file: compose.yaml}}`, `secrets: {token: {file: .env}}`,
		"services: {}\n---\ninclude: [compose.yaml]", `!!binary aW5jbHVkZQ==: [compose.yaml]`,
		`services: {app: !override {label_file: !reset .env}}`, `services: {app: {extends: {file: compose.yaml, service: base}}}`,
	} {
		if _, err := d.candidateConfigYAML(t.Context(), remote.Target{Username: "root"}, dockerPrivilege{}, ns, raw); err == nil {
			t.Error("unsafe form accepted")
		}
	}
}

// Port of the independent old/new overlay: record both the native control
// (with OLD published files) and its poisoned-discovery counterexample. The
// acceptance oracle is ordinary Compose on the same project with NEW files
// installed, not the output of our YAML transformation.
func TestOfflineComposeCandidateDifferential(t *testing.T) {
	bin := os.Getenv("STACKPIER_TEST_COMPOSE")
	if bin == "" {
		t.Skip("requires standalone Compose v2")
	}
	sh, err := exec.LookPath("sh")
	if err != nil {
		t.Skip("requires POSIX sh")
	}
	const base = `services: {base: {image: wanted, env_file: .env}}`
	const ext = `services: {app: {extends: {file: "${F}", service: base}}}`
	for _, tc := range []struct {
		name, raw, env, old string
		files               map[string]string
		reject              bool
	}{
		{"typed", `services: {app: {image: example, deploy: {replicas: "${N:-2}"}, ports: ["${P:-8001}:80"], env_file: [{path: .env, required: "${R:-true}"}]}}`, "", "STALE", nil, false},
		{"self", `services: {base: {image: new}, app: {extends: {file: "${F}",service: base}}}`, "F=compose.yaml\n", "old-image", nil, true},
		{"relative", ext, "F=base.yaml\n", "STALE", map[string]string{"base.yaml": base}, false},
		{"nested", `services: {app: {extends: {file: base.yaml, service: mid}}}`, "", "", map[string]string{"base.yaml": `services: {base: {image: example}, mid: {extends: "${REF:-base}"}}`}, false},
		{"absolute-base", `services: {app: {extends: {file: parts/base.yaml, service: base}}}`, "E=PUBABS/.env\n", "STALE", map[string]string{"parts/base.yaml": `services: {base: {image: example, env_file: "${E}"}}`}, false},
		{"absolute-base-expr", ext, "F=parts/base.yaml\nE=PUBABS/.env\n", "STALE", map[string]string{"parts/base.yaml": `services: {base: {image: example, env_file: "${E}"}}`}, false},
		{"include-implicit-env", `include: [more.yaml]
services: {app: {image: example}}`, "", "STALE", map[string]string{"more.yaml": `services: {other: {image: example, environment: {VALUE: "${OLD_ONLY:-not-old}"}}}`}, false},
		{"include-expr", `include: ["${FILE:-parts/more.yaml}"]
services: {app: {image: example}}`, "", "", map[string]string{"parts/more.yaml": `services: {other: {image: example, volumes: [./data:/data]}}`}, false},
		{"include-separate-env", `include: [parts/more.yaml]`, "", "", map[string]string{"parts/more.yaml": `services: {other: {image: example}}`, "parts/.env": "OWN=1\n"}, true},
		{"label", `services: {app: {image: example, label_file: .env}}`, "", "STALE", nil, false},
		{"inactive", `services: {app: {image: example}, dev: {image: example, profiles: [dev], env_file: missing}}`, "", "", nil, false},
		{"merge", `x-ref: &ref {service: "${REF:-base}"}
x-template: &template {extends: {<<: *ref}}
services:
  base: {image: example, env_file: .env}
  app: {<<: *template}
  reset: {<<: *template, env_file: !reset []}
  dev: {<<: *template, profiles: [dev], env_file: !override [missing]}`, "", "STALE", nil, false},
		{"reset-ignored", `services: {base: {image: example}, app: {extends: "${REF:-base}"}, dev: {image: example, profiles: [dev], extends: !reset "${NO_SUCH_KEY:?}"}}`, "", "", nil, false},
		{"shared", `x-source: &file "${F}"
x-extends: &ext {file: *file, service: base}
services: {app: {extends: {<<: *ext}, env_file: [*file, .env], labels: {source: *file}}}`, "F='private-sentinel$SUFFIX'\nSUFFIX=X\n", "STALE", map[string]string{"private-sentinel$SUFFIX": "services:\n  base:\n    image: scratch\n", "private-sentinelX": "ALIAS=BAD\n"}, false},
		{"capture", ext, "F=base.yaml\n", "STALE", map[string]string{"${F}": `services: {base: {image: wrong}}`, "base.yaml": base}, false},
		{"home", `services: {app: {image: example, env_file: '~/.env'}}`, "", "STALE", nil, true},
		{"config-control-expr", `services: {app: {image: example, configs: [cfg]}}
configs: {cfg: {file: "${F}"}}`, "F=compose.yaml\n", "", nil, true},
		{"secret-control-expr", `services: {app: {image: example, secrets: [token]}}
secrets: {token: {file: "${F}"}}`, "F=.env\n", "", nil, true},
		{"persistent-files", `services: {app: {image: example, secrets: [token], configs: [cfg]}}
configs: {cfg: {file: "${F}"}}
secrets: {token: {file: token.txt}}`, "F=private-sentinel-cfg\n", "", map[string]string{"private-sentinel-cfg": "config bytes", "token.txt": "token bytes"}, false},
		{"base-relative-bind", ext, "F=parts/base.yaml\n", "", map[string]string{"parts/base.yaml": `services: {base: {image: example, volumes: [./data:/data]}}`}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			local := func(p string) string { return filepath.ToSlash(filepath.Join(dir, p)) }
			write := func(p, txt string) {
				t.Helper()
				p = local(p)
				if err := os.MkdirAll(filepath.Dir(p), 0700); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(p, []byte(strings.ReplaceAll(txt, "PUBABS", local("pub"))), 0700); err != nil {
					t.Fatal(err)
				}
			}
			for p, txt := range tc.files {
				write("pub/"+p, txt)
			}
			write("docker", `#!/bin/sh
if [ "$1" = --host ]; then shift 2; fi
if [ "$1" = --config ]; then shift 2; fi
[ "$1" = compose ] || exit 41
shift
case " $* " in *' config --format json '*) exec "$STACKPIER_TEST_COMPOSE" "$@";; *) exit 42;; esac`)
			const oldCompose = `services: {base: {image: old-image}}`
			write("pub/compose.yaml", oldCompose)
			write("pub/.env", "OLD_ONLY=STALE\nMARK=OLD\n")
			write("stage/compose.yaml", tc.raw)
			env := tc.env + "MARK=NEW\n"
			write("stage/env", env)
			priv := dockerPrivilege{engine: ComposeEngine{Endpoint: "unix:///never"}}
			ns := ComposeNamespace{WorkloadDir: local("pub"), ComposePath: local("stage/compose.yaml"), EnvPath: local("stage/env"), ProjectName: "stackpier-differential"}
			run := func(s string) (remote.CommandResult, error) {
				if strings.Contains(s, "private-sentinel") {
					t.Fatal("private filename in command")
				}
				cmd := exec.Command(sh, "-c", `unset F E N P R FILE REF OLD_ONLY NO_SUCH_KEY COMPOSE_PROFILES; export PATH="$PWD:$PATH" HOME="$PWD/pub" USERPROFILE="$PWD/pub"; `+s)
				cmd.Dir = dir
				cmd.Env = append(os.Environ(), "STACKPIER_TEST_COMPOSE="+filepath.ToSlash(bin))
				out, err := cmd.Output()
				var x *exec.ExitError
				if errors.As(err, &x) {
					return remote.CommandResult{ExitCode: x.ExitCode(), Stderr: string(x.Stderr)}, nil
				}
				return remote.CommandResult{Stdout: string(out)}, err
			}
			old, err := run(composeConfigCmd(priv, ns, ""))
			if err != nil || old.ExitCode != 0 || (tc.old != "" && !strings.Contains(old.Stdout, tc.old)) {
				t.Fatal("native OLD control did not reproduce expected result")
			}
			const poison = "GUARD=${NO_SUCH_KEY:?published-env-opened}\n"
			write("pub/.env", poison)
			if tc.name == "include-implicit-env" {
				r, err := run(composeConfigCmd(priv, ns, "") + " --no-interpolate --no-normalize --no-path-resolution")
				if err != nil || r.ExitCode == 0 || !strings.Contains(r.Stderr, "published-env-opened") {
					t.Fatal("expected legacy discovery itself to open the published env")
				}
			}
			d := NewDockerComposeDriver(&stubPreflightExec{fn: func(cmd string) (remote.CommandResult, error) {
				if strings.Contains(cmd, " config --format json") && !strings.Contains(cmd, "candidate-expressions.json") {
					t.Fatal("non-scratch Compose before private view")
				}
				return run(cmd)
			}}, localUpload{})
			input, err := d.candidateConfigYAML(t.Context(), remote.Target{Username: "root"}, priv, ns, tc.raw)
			for name, want := range map[string]string{"pub/compose.yaml": oldCompose, "pub/.env": poison, "stage/compose.yaml": tc.raw} {
				b, e := os.ReadFile(local(name))
				if e != nil || string(b) != want {
					t.Fatal("candidate modified control or source")
				}
			}
			if tc.reject {
				if err == nil || !strings.Contains(err.Error(), "candidate") {
					t.Fatal("expected explicit, pre-read compatibility rejection")
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			got, err := run(composeConfigCmd(priv, input, ""))
			if err != nil || got.ExitCode != 0 {
				t.Fatal("isolated configuration failed")
			}
			if tc.name == "persistent-files" {
				cfg, err := NewDockerComposeDriver(&stubPreflightExec{fn: run}, localUpload{}).effectiveConfig(t.Context(), remote.Target{Username: "root"}, priv, input, local("stage/replay.json"))
				if err != nil {
					t.Fatal(err)
				}
				got, err = run(cfg.model.command(priv, ns, "config --format json"))
				if err != nil || got.ExitCode != 0 {
					t.Fatal("persistent resource replay failed")
				}
			}
			write("pub/.env", env)
			write("pub/compose.yaml", tc.raw)
			ns.EnvPath = local("pub/.env")
			ns.ComposePath = local("pub/compose.yaml")
			want, err := run(composeConfigCmd(priv, ns, ""))
			if err != nil || want.ExitCode != 0 {
				t.Fatal("native NEW oracle failed")
			}
			var g, w struct{ Services, Configs, Secrets map[string]any }
			if json.Unmarshal([]byte(got.Stdout), &g) != nil || json.Unmarshal([]byte(want.Stdout), &w) != nil || g.Services == nil || !reflect.DeepEqual(g, w) {
				t.Fatal("private view differs from native NEW services")
			}
		})
	}
}
