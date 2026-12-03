package driver

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/kongshan4219/stackpier/internal/remote"
)

// A second dial could land on a different Engine. Record actual HTTP requests,
// including any sent after a veto or a lost receipt, not just the final state.
type boundPipeFake struct {
	remote.Executor          // only the initial endpoint/privilege probe
	replies         []string // one wire response per request, on a single connection
	transportErr    error
	cmds, requests  []string
}

func (f *boundPipeFake) ExecDuplex(ctx context.Context, _ remote.Target, cmd string, exchange func(io.ReadWriter) error) error {
	f.cmds = append(f.cmds, cmd)
	if len(f.cmds) != 1 {
		return errors.New("unexpected redial PRIVATE")
	}
	c, engine := net.Pipe()
	_ = c.SetDeadline(time.Now().Add(3 * time.Second))
	stop := context.AfterFunc(ctx, func() { _ = c.Close() })
	defer stop()
	done := make(chan struct{})
	go func() {
		defer close(done)
		defer engine.Close()
		r := bufio.NewReader(engine)
		for _, res := range append(f.replies, "") {
			req, err := http.ReadRequest(r)
			if err != nil {
				return
			}
			f.requests = append(f.requests, req.Method+" "+req.RequestURI)
			if res == "" { // peer vanished without a receipt
				return
			}
			if _, err := io.WriteString(engine, res); err != nil || !strings.Contains(res, "\r\n\r\n") {
				return
			}
		}
	}()
	err := exchange(c)
	_ = c.Close()
	<-done
	if f.transportErr != nil {
		return f.transportErr
	}
	return err
}

func wireReply(status int, body string) string {
	return fmt.Sprintf("HTTP/1.1 %d %s\r\nContent-Type: application/json\r\nContent-Length: %d\r\n\r\n%s", status, http.StatusText(status), len(body), body)
}

// The CLI probe still reports the deployment Engine. A later CLI miss would
// be from the replacement daemon, not an observation of the recorded volume.
func TestBoundVolumeRejectsReplacementAbsence(t *testing.T) {
	for _, remove := range []bool{false, true} {
		cli := &stubPreflightExec{fn: func(cmd string) (remote.CommandResult, error) {
			switch {
			case strings.Contains(cmd, "probe_client DIRECT"):
				return remote.CommandResult{Stdout: inventoryProbe}, nil
			case strings.Contains(cmd, "docker container ls -aq"):
				return remote.CommandResult{}, nil // empty replacement Engine
			case strings.Contains(cmd, "docker volume inspect"):
				return remote.CommandResult{ExitCode: 1, Stderr: "Error: No such volume: abc123"}, nil
			default:
				t.Fatalf("unexpected command: %s", cmd)
				return remote.CommandResult{}, nil
			}
		}}
		duplex := &boundPipeFake{Executor: cli, replies: []string{wireReply(200, `{"ID":"replacement"}`), wireReply(200, `[]`), wireReply(404, `{"message":"get abc123: no such volume"}`)}}
		d := NewDockerComposeDriver(duplex, nil)
		check := d.VolumeState
		if remove {
			check = d.DeleteVolume
		}
		state, err := check(t.Context(), inventoryRef(), "abc123")
		if state != "unknown" || err == nil || !slices.Equal(duplex.requests, []string{"GET /v1.41/info"}) {
			t.Errorf("remove=%t: state=%s error=%v requests=%v", remove, state, err, duplex.requests)
		}
	}
}

func TestBoundVolumeDelete(t *testing.T) {
	info := wireReply(200, `{"ID":"fixture","Other":"PRIVATE"}`)
	ok := "HTTP/1.1 204 No Content\r\n\r\n"
	missing := wireReply(404, `{"message":"get abc123: no such volume"}`)
	busy := wireReply(409, `{"message":"remove abc123: volume is in use - [PRIVATE]"}`)
	for _, tc := range []struct {
		name, info, receipt, state string
		deleteSent                 bool
	}{
		{"ordinary Engine", info, ok, "deleted", true},
		{"chunked info", "HTTP/1.1 200 OK\r\nTransfer-Encoding: chunked\r\n\r\n10\r\n{\"ID\":\"fixture\"}\r\n0\r\n\r\n", ok, "deleted", true},
		{"Engine swapped at the same socket", wireReply(200, `{"ID":"PRIVATE"}`), ok, "unknown", false},
		{"empty ID", wireReply(200, `{}`), ok, "unknown", false},
		{"ambiguous ID", wireReply(200, `{"ID":"other","ID":"fixture"}`), ok, "unknown", false},
		{"malformed info", wireReply(200, `{"ID":"fixture"}PRIVATE`), ok, "unknown", false},
		{"oversized info", wireReply(200, `{"ID":"fixture","Other":"`+strings.Repeat("x", 2<<20)+`"}`), ok, "unknown", false},
		{"info 404 is not absence", missing, ok, "unknown", false},
		{"info 409 is not occupancy", busy, ok, "unknown", false},
		{"incompatible minimum version", wireReply(400, `{"message":"client too old"}`), ok, "unknown", false},
		{"info connection cannot persist", strings.Replace(info, "Content-Type:", "Connection: close\r\nContent-Type:", 1), ok, "unknown", false},
		{"no redirect", wireReply(307, ""), ok, "unknown", false},
		{"local miss on manager", info, missing, "absent", true},
		{"occupied since bound GET", info, busy, "in_use", true},
		{"foreign missing", info, wireReply(404, `{"message":"get PRIVATE: no such volume"}`), "unknown", true},
		{"ambiguous absence", info, wireReply(404, `{"message":"PRIVATE","message":"get abc123: no such volume"}`), "unknown", true},
		{"daemon rejects DELETE", info, wireReply(500, `{"message":"PRIVATE"}`), "failed", true},
		{"unstructured error", info, wireReply(500, "PRIVATE"), "unknown", true},
		{"foreign conflict", info, wireReply(409, `{"message":"remove other: volume is in use"}`), "unknown", true},
		{"oversized receipt", info, wireReply(500, `{"message":"`+strings.Repeat("x", 64<<10)+`"}`), "unknown", true},
		{"204 with invalid framing", info, "HTTP/1.1 204 No Content\r\nContent-Length: 1\r\n\r\n", "unknown", true},
		{"unexpected success code", info, wireReply(200, `{}`), "unknown", true},
		{"lost DELETE response", info, "", "unknown", true},
		{"truncated receipt", info, "HTTP/1.1 204 No Content\r\n", "unknown", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			duplex := &boundPipeFake{Executor: volumeProbeExec(t, inventoryProbe), replies: []string{tc.info, wireReply(200, `[]`), wireReply(200, `{"Name":"abc123"}`), tc.receipt}}
			d := NewDockerComposeDriver(duplex, nil)
			got, err := d.DeleteVolume(t.Context(), inventoryRef(), "abc123")
			want := []string{"GET /v1.41/info"}
			if tc.deleteSent {
				want = append(want, "GET /v1.41/containers/json?all=1", "GET /v1.41/volumes/abc123", "DELETE /v1.41/volumes/abc123")
			}
			if got != tc.state || (err == nil) != (got == "deleted" || got == "absent") {
				t.Fatalf("got %q, %v", got, err)
			}
			if !slices.Equal(duplex.requests, want) || !slices.Equal(duplex.cmds, []string{"LC_ALL=C env -u DOCKER_CONTEXT DOCKER_HOST='unix:///run/test-engine.sock' docker system dial-stdio"}) {
				t.Fatalf("commands %q, requests %q", duplex.cmds, duplex.requests)
			}
			assertInventorySafeError(t, err)
			if got == "in_use" {
				assertVolumeConflict(t, err)
			}
		})
	}
}

func TestBoundVolumeDeleteSudoAndLostSSHReceipt(t *testing.T) {
	probe := "UID=1000\nCAP_SUDO=true\n" + strings.ReplaceAll(strings.TrimPrefix(inventoryProbe, "UID=0\n"), "DIRECT_", "SUDO_")
	ref := inventoryRef()
	ref.Target.UseSudo = true
	duplex := &boundPipeFake{Executor: volumeProbeExec(t, probe), replies: []string{wireReply(200, `{"ID":"fixture"}`), wireReply(200, `[]`), wireReply(200, `{"Name":"abc123"}`), wireReply(204, "")}, transportErr: errors.New("PRIVATE")}
	state, err := NewDockerComposeDriver(duplex, nil).DeleteVolume(t.Context(), ref, "abc123")
	if state != "unknown" || err == nil || !slices.Equal(duplex.cmds, []string{"LC_ALL=C sudo -n env -u DOCKER_CONTEXT DOCKER_HOST='unix:///run/test-engine.sock' docker system dial-stdio"}) || !slices.Equal(duplex.requests, []string{"GET /v1.41/info", "GET /v1.41/containers/json?all=1", "GET /v1.41/volumes/abc123", "DELETE /v1.41/volumes/abc123"}) {
		t.Fatalf("state=%s err=%v commands=%q requests=%q", state, err, duplex.cmds, duplex.requests)
	}
	assertInventorySafeError(t, err)
}

// Even an exact GET miss cannot be published when the enclosing SSH command
// fails. The same rule applies whether this was a refresh or a delete request.
func TestBoundVolumeLostAbsence(t *testing.T) {
	for _, remove := range []bool{false, true} {
		duplex := &boundPipeFake{Executor: volumeProbeExec(t, inventoryProbe), replies: []string{wireReply(200, `{"ID":"fixture"}`), wireReply(200, `[]`), wireReply(404, `{"message":"get abc123: no such volume"}`)}, transportErr: errors.New("PRIVATE")}
		d := NewDockerComposeDriver(duplex, nil)
		check := d.VolumeState
		if remove {
			check = d.DeleteVolume
		}
		state, err := check(t.Context(), inventoryRef(), "abc123")
		if state != "unknown" || err == nil || !slices.Equal(duplex.requests, []string{"GET /v1.41/info", "GET /v1.41/containers/json?all=1", "GET /v1.41/volumes/abc123"}) {
			t.Fatalf("remove=%t: state=%s err=%v requests=%v", remove, state, err, duplex.requests)
		}
		assertInventorySafeError(t, err)
	}
}

func TestBoundVolumeDeleteRequiresDuplex(t *testing.T) {
	d := NewDockerComposeDriver(volumeProbeExec(t, inventoryProbe), nil)
	state, err := d.DeleteVolume(t.Context(), inventoryRef(), "abc123")
	if state != "unknown" || err == nil {
		t.Fatalf("%s, %v", state, err)
	}
}
