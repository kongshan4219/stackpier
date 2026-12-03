package driver

import (
	"errors"
	"slices"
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

// A missing local volume must not trigger a lookup at a newer API version
// or any DELETE (on a manager the same prefix could identify a cluster volume).
func TestVolumeInventorySudoLocalInspect(t *testing.T) {
	probe := "UID=1000\nCAP_SUDO=true\n" + strings.ReplaceAll(strings.TrimPrefix(inventoryProbe, "UID=0\n"), "DIRECT_", "SUDO_")
	duplex := &boundPipeFake{Executor: volumeProbeExec(t, probe), replies: []string{wireReply(200, `{"ID":"fixture"}`), wireReply(200, `[]`), wireReply(404, `{"message":"get abc123: no such volume"}`)}}
	ref := inventoryRef()
	ref.Target.UseSudo = true
	state, err := NewDockerComposeDriver(duplex, nil).DeleteVolume(t.Context(), ref, "abc123")
	if state != "absent" || err != nil || !slices.Equal(duplex.cmds, []string{"LC_ALL=C sudo -n env -u DOCKER_CONTEXT DOCKER_HOST='unix:///run/test-engine.sock' docker system dial-stdio"}) || !slices.Equal(duplex.requests, []string{"GET /v1.41/info", "GET /v1.41/containers/json?all=1", "GET /v1.41/volumes/abc123"}) {
		t.Fatalf("state=%s err=%v commands=%q requests=%q", state, err, duplex.cmds, duplex.requests)
	}
}
