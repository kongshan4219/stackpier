package ssh_test

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/kongshan4219/stackpier/internal/remote"
	remotessh "github.com/kongshan4219/stackpier/internal/remote/ssh"
	"github.com/pkg/sftp"
	gossh "golang.org/x/crypto/ssh"
)

func setupTransport(t *testing.T) (*testSSHServer, *remotessh.Client, remote.Target) {
	t.Helper()
	srv := startTestSSHServer(t, "ops", "pass", nil)
	client := remotessh.NewClient()
	t.Cleanup(func() { client.Close() })
	return srv, client, remote.Target{Host: srv.host, Port: srv.port, Username: "ops", Secret: "pass", AuthType: remote.AuthTypePassword, HostKeyFingerprint: srv.fingerprint()}
}

func TestTransportUploadAndStream(t *testing.T) {
	srv, trx, target := setupTransport(t)
	dir := t.TempDir()
	srv.mu.Lock()
	srv.sftpHandler = func(ch gossh.Channel) {
		server, err := sftp.NewServer(ch, sftp.WithServerWorkingDirectory(dir))
		if err != nil {
			t.Error(err)
			return
		}
		defer server.Close()
		if err := server.Serve(); err != nil && !errors.Is(err, io.EOF) {
			t.Error(err)
		}
	}
	srv.mu.Unlock()
	data := bytes.Repeat([]byte{0, 255, 1, 2}, 70000)
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	if err := trx.Upload(ctx, target, "artifact", bytes.NewReader(data)); err != nil {
		t.Fatal(err)
	}
	got, err := os.ReadFile(filepath.Join(dir, "artifact"))
	if err != nil || !bytes.Equal(got, data) {
		t.Fatalf("upload = %d bytes, error %v", len(got), err)
	}
	srv.setExecHandler(func(string) execResponse {
		return execResponse{stdout: strings.Repeat("a", 100000) + "XYZ", stderr: "warning", exitCode: 17}
	})
	var stream bytes.Buffer
	tail, code, err := trx.ExecStream(ctx, target, "logs", &stream, 9)
	if err != nil || code != 17 || !strings.Contains(stream.String(), "warning") || stream.Len() != 100010 || tail != stream.String()[stream.Len()-9:] {
		t.Fatalf("tail %q, streamed %d bytes, exit %d, err %v", tail, stream.Len(), code, err)
	}
	if srv.AcceptCount() != 1 {
		t.Fatalf("connections = %d", srv.AcceptCount())
	}
}

type failingWriter struct{ err error }

func (w failingWriter) Write([]byte) (int, error) { return 0, w.err }

// The server withholds exit-status until the call returns. Delivery and sink
// error propagation must therefore happen while the command is still running.
func TestTransportLiveOutput(t *testing.T) {
	srv, client, target := setupTransport(t)
	release := make(chan struct{})
	defer close(release)
	srv.setExecHandler(func(string) execResponse { return execResponse{stderr: "live", beforeExit: func() { <-release }} })
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	sinkErr := errors.New("sink closed")
	tail, _, err := client.ExecStream(ctx, target, "follow", failingWriter{sinkErr}, 3)
	if ctx.Err() != nil || !errors.Is(err, sinkErr) || tail != "ive" {
		t.Fatalf("tail %q, error %v, context %v", tail, err, ctx.Err())
	}
}

func TestTransportCancelAndDisconnect(t *testing.T) {
	for _, operation := range []string{"upload", "stream"} {
		for _, disconnect := range []bool{false, true} {
			name := "cancel"
			if disconnect {
				name = "disconnect"
			}
			t.Run(operation+"/"+name, func(t *testing.T) {
				srv, trx, target := setupTransport(t)
				ctx, cancel := context.WithTimeout(t.Context(), 4*time.Second)
				defer cancel()
				arrive := func() {
					if disconnect {
						srv.CloseAllConns()
					} else {
						cancel()
					}
				}
				srv.mu.Lock()
				srv.sftpHandler = func(ch gossh.Channel) { arrive(); io.Copy(io.Discard, ch) }
				srv.mu.Unlock()
				release := make(chan struct{})
				defer close(release)
				srv.setExecHandler(func(string) execResponse { arrive(); <-release; return execResponse{} })
				var err error
				if operation == "upload" {
					err = trx.Upload(ctx, target, "file", strings.NewReader("data"))
				} else {
					_, _, err = trx.ExecStream(ctx, target, "wait", nil, 32)
				}
				if disconnect {
					var connErr *remote.ConnectError
					if !errors.As(err, &connErr) {
						t.Fatalf("want ConnectError, got %v", err)
					}
				} else if !errors.Is(err, context.Canceled) {
					t.Fatalf("want canceled, got %v", err)
				}
			})
		}
	}
}
