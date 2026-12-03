package driver

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/kongshan4219/stackpier/internal/apperr"
	"github.com/kongshan4219/stackpier/internal/remote"
)

func TestVolumeInventoryBoundEngineAndName(t *testing.T) {
	for _, tc := range []struct {
		name          string
		engine        *ComposeEngine
		volume, probe string
	}{
		{"unbound", nil, "abc123", ""},
		{"draft", &ComposeEngine{}, "abc123", ""},
		{"partial binding", &ComposeEngine{ID: "fixture"}, "abc123", ""},
		{"Engine changed", &ComposeEngine{"unix:///run/test-engine.sock", "old"}, "abc123", inventoryProbe},
		{"socket changed", &ComposeEngine{"unix:///var/run/docker.sock", "fixture"}, "abc123", inventoryProbe},
		{"nonlocal endpoint", &ComposeEngine{"tcp://elsewhere", "fixture"}, "abc123", strings.ReplaceAll(inventoryProbe, "unix:///run/test-engine.sock", "tcp://elsewhere")},
		{"option", inventoryRef().ComposeEngine, "--force", ""},
		{"path", inventoryRef().ComposeEngine, "../abc123", ""},
		{"shell token", inventoryRef().ComposeEngine, "abc123;PRIVATE", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ref := inventoryRef()
			ref.ComposeEngine = tc.engine
			d := NewDockerComposeDriver(&stubPreflightExec{fn: func(cmd string) (remote.CommandResult, error) {
				if tc.probe == "" || !strings.Contains(cmd, "probe_client DIRECT") {
					t.Fatalf("unsound reference allowed command: %s", cmd)
				}
				return remote.CommandResult{Stdout: tc.probe}, nil
			}}, nil)
			got, err := d.DeleteVolume(t.Context(), ref, tc.volume)
			if got != "unknown" || err == nil {
				t.Fatalf("got %q, %v", got, err)
			}
			assertInventorySafeError(t, err)
		})
	}
}

func TestVolumeInventoryNoProbeSecret(t *testing.T) {
	d := NewDockerComposeDriver(&stubPreflightExec{fn: func(string) (remote.CommandResult, error) { return remote.CommandResult{}, errors.New("PRIVATE") }}, nil)
	state, err := d.VolumeState(t.Context(), inventoryRef(), "abc123")
	if state != "unknown" || err == nil {
		t.Fatalf("got %q, %v", state, err)
	}
	assertInventorySafeError(t, err)
}

func TestVolumeInventoryPreservesHostKeyVeto(t *testing.T) {
	d := NewDockerComposeDriver(&stubPreflightExec{fn: func(string) (remote.CommandResult, error) {
		return remote.CommandResult{}, &remote.HostKeyMismatchError{ObservedFingerprint: "PRIVATE"}
	}}, nil)
	state, err := d.DeleteVolume(t.Context(), inventoryRef(), "abc123")
	var app *apperr.AppError
	if state != "unknown" || !errors.As(err, &app) || app.Code != apperr.CodeSSHHostKeyMismatch {
		t.Fatalf("lost SSH host key veto: %s, %v", state, err)
	}
	assertInventorySafeError(t, err)
}

// With no local volume, a new API on a manager could select a cluster object.
// Exercise the effective CLI version override (including its position after sudo).
func TestVolumeInventorySudoLocalInspect(t *testing.T) {
	sh, err := exec.LookPath("sh")
	if err != nil {
		t.Skip("requires POSIX sh")
	}
	dir := t.TempDir()
	for name, body := range map[string]string{
		"sudo": `#!/bin/sh
[ "$1" = -n ] || exit 1
shift
unset DOCKER_API_VERSION DOCKER_HOST
exec "$@"`,
		"docker": `#!/bin/sh
[ "$DOCKER_HOST" = unix:///run/test-engine.sock ] && [ -z "$DOCKER_CONTEXT" ] || exit 11
case "$*" in
 'container ls -aq --no-trunc') exit 0;;
 'volume inspect --format {{.Name}} -- abc123')
  if [ "$DOCKER_API_VERSION" = 1.41 ]; then
   echo 'Error: No such volume: abc123' >&2; exit 1
  fi
  echo abc123-different;;
 'volume rm '*) rm cluster-volume; exit 10;;
 *) exit 12;;
esac`,
	} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0700); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(dir, "cluster-volume"), []byte("abc123-different"), 0600); err != nil {
		t.Fatal(err)
	}
	ref := inventoryRef()
	ref.Target.UseSudo = true
	d := NewDockerComposeDriver(&stubPreflightExec{fn: func(cmd string) (remote.CommandResult, error) {
		if strings.Contains(cmd, "probe_client DIRECT") {
			return remote.CommandResult{Stdout: "UID=1000\nCAP_SUDO=true\n" + strings.ReplaceAll(strings.TrimPrefix(inventoryProbe, "UID=0\n"), "DIRECT_", "SUDO_")}, nil
		}
		c := exec.Command(sh, "-c", `export PATH="$PWD:$PATH" DOCKER_CONTEXT=foreign DOCKER_API_VERSION=1.50; `+cmd)
		c.Dir = dir
		var stderr strings.Builder
		c.Stderr = &stderr
		out, err := c.Output()
		r := remote.CommandResult{Stdout: string(out), Stderr: stderr.String()}
		var exit *exec.ExitError
		if errors.As(err, &exit) {
			r.ExitCode = exit.ExitCode()
			err = nil
		}
		return r, err
	}}, nil)
	got, err := d.DeleteVolume(t.Context(), ref, "abc123")
	if got != "absent" || err != nil {
		t.Fatalf("got %q, %v", got, err)
	}
	if _, err := os.Stat(filepath.Join(dir, "cluster-volume")); err != nil {
		t.Fatal("deleted a different cluster volume")
	}
}
