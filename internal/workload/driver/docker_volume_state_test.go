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
	state, err := d.VolumeState(t.Context(), inventoryRef(), "abc123")
	if state != "unknown" || err == nil || !slices.Equal(duplex.requests, []string{"GET /v1.41/info"}) {
		t.Errorf("state=%s error=%v requests=%v", state, err, duplex.requests)
	}
}

func TestBoundVolumeLostAbsence(t *testing.T) {
	duplex := &boundPipeFake{Executor: volumeProbeExec(t, inventoryProbe), replies: []string{wireReply(200, `{"ID":"fixture"}`), wireReply(200, `[]`), wireReply(404, `{"message":"get abc123: no such volume"}`)}, transportErr: errors.New("PRIVATE")}
	d := NewDockerComposeDriver(duplex, nil)
	state, err := d.VolumeState(t.Context(), inventoryRef(), "abc123")
	if state != "unknown" || err == nil || !slices.Equal(duplex.requests, []string{"GET /v1.41/info", "GET /v1.41/containers/json?all=1", "GET /v1.41/volumes/abc123"}) {
		t.Fatalf("state=%s err=%v requests=%v", state, err, duplex.requests)
	}
	assertInventorySafeError(t, err)
}

func TestBoundVolumeRequiresDuplex(t *testing.T) {
	d := NewDockerComposeDriver(volumeProbeExec(t, inventoryProbe), nil)
	state, err := d.VolumeState(t.Context(), inventoryRef(), "abc123")
	if state != "unknown" || err == nil {
		t.Fatalf("%s, %v", state, err)
	}
}
