package ssh_test

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/kongshan4219/stackpier/internal/config"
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

type writerFunc func([]byte) (int, error)

func (f writerFunc) Write(p []byte) (int, error) { return f(p) }

func TestTransportCanceledExecStreamSlowWriterKeepsSharedConn(t *testing.T) {
	srv, client, target := setupTransport(t)
	ctx, stop := context.WithTimeout(t.Context(), 5*time.Second)
	defer stop()
	streamCtx, cancelStream := context.WithCancel(ctx)
	defer cancelStream()
	payload := strings.Repeat("a", 96*1024) + "tail"
	sent := make(chan struct{})
	srv.setExecHandler(func(cmd string) execResponse {
		switch cmd {
		case "stream":
			return execResponse{stdout: payload, beforeExit: func() { close(sent); <-streamCtx.Done() }}
		case "peer":
			// This command already shares the transport when cancellation starts.
			cancelStream()
			return execResponse{delay: 500 * time.Millisecond, stdout: "peer-ok"}
		default:
			return execResponse{stdout: "after-ok"}
		}
	})

	entered, resume := make(chan struct{}), make(chan struct{})
	resumeWrite := sync.OnceFunc(func() { close(resume) })
	defer resumeWrite()
	blockFirstWrite := sync.OnceFunc(func() { close(entered); <-resume })
	var output bytes.Buffer
	dst := writerFunc(func(p []byte) (int, error) {
		blockFirstWrite()
		return output.Write(p)
	})
	done := make(chan error, 1)
	var tail string
	go func() {
		var err error
		tail, _, err = client.ExecStream(streamCtx, target, "stream", dst, 4)
		done <- err
	}()
	for _, ready := range []chan struct{}{entered, sent} {
		select {
		case <-ready:
		case <-ctx.Done():
			t.Fatal("stream did not deliver output to the blocked writer")
		}
	}
	peer, err := client.Exec(ctx, target, "peer")
	if err != nil || peer.Stdout != "peer-ok" || peer.ExitCode != 0 {
		t.Fatalf("concurrent Exec interrupted during local Write: result=%+v err=%v", peer, err)
	}
	select {
	case err := <-done:
		t.Fatalf("ExecStream returned %v while its writer was blocked", err)
	default:
	}
	resumeWrite()
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) || tail != "tail" || output.String() != payload {
			t.Fatalf("drained %d/%d bytes, tail=%q err=%v", output.Len(), len(payload), tail, err)
		}
	case <-ctx.Done():
		t.Fatal("ExecStream did not return after the writer was released")
	}
	after, err := client.Exec(ctx, target, "after")
	if err != nil || after.Stdout != "after-ok" || srv.AcceptCount() != 1 {
		t.Fatalf("connection reuse: result=%+v err=%v accepts=%d", after, err, srv.AcceptCount())
	}
}

func TestTransportCanceledExecStreamEvictsBlackhole(t *testing.T) {
	srv, client, target := setupTransport(t)
	ctx, stop := context.WithTimeout(t.Context(), 3*time.Second)
	defer stop()
	streamCtx, cancelStream := context.WithCancel(ctx)
	defer cancelStream()
	srv.setExecHandler(func(cmd string) execResponse {
		if cmd == "stream" {
			srv.BlackholeActiveConns()
			cancelStream()
		}
		return execResponse{stdout: "ok"}
	})
	done := make(chan error, 1)
	go func() {
		_, _, err := client.ExecStream(streamCtx, target, "stream", io.Discard, 4)
		done <- err
	}()
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("blackholed ExecStream returned %v", err)
		}
	case <-ctx.Done():
		t.Fatal("blackholed ExecStream did not terminate")
	}
	after, err := client.Exec(ctx, target, "after")
	if err != nil || after.Stdout != "ok" || srv.AcceptCount() != 2 {
		t.Fatalf("redial after blackhole: result=%+v err=%v accepts=%d", after, err, srv.AcceptCount())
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

func TestTransportSFTPSubsystemRejectedKeepsSharedConn(t *testing.T) {
	t.Run("rejected subsystem does not evict shared connection or interrupt concurrent command", func(t *testing.T) {
		srv, client, target := setupTransport(t)
		target.ServerID = "srv-sftp-rejected"
		// sftpHandler intentionally left nil so server replies false to subsystem "sftp".

		cmdStarted := make(chan struct{})
		releaseCmd := make(chan struct{})
		var releaseOnce sync.Once
		release := func() { releaseOnce.Do(func() { close(releaseCmd) }) }
		t.Cleanup(release)

		srv.setExecHandler(func(cmd string) execResponse {
			if cmd == "long-running" {
				return execResponse{
					stdout: "stream-ok\n",
					beforeExit: func() {
						close(cmdStarted)
						<-releaseCmd
					},
				}
			}
			return execResponse{stdout: "ok:" + cmd + "\n"}
		})

		ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
		defer cancel()

		var (
			streamTail string
			streamCode int
			streamErr  error
			wg         sync.WaitGroup
		)
		wg.Add(1)
		go func() {
			defer wg.Done()
			streamTail, streamCode, streamErr = client.ExecStream(ctx, target, "long-running", nil, 64)
		}()

		select {
		case <-cmdStarted:
		case <-time.After(3 * time.Second):
			t.Fatal("timed out waiting for long-running command to start")
		}

		uploadErr := client.Upload(ctx, target, "/tmp/staging.bin", strings.NewReader("payload"))
		if uploadErr == nil {
			t.Fatal("expected error when SFTP subsystem is rejected, got nil")
		}
		var connErr *remote.ConnectError
		if errors.As(uploadErr, &connErr) {
			t.Fatalf("rejected SFTP subsystem must not return *remote.ConnectError, got %T (%v)", uploadErr, uploadErr)
		}

		release()
		wg.Wait()

		if streamErr != nil || streamCode != 0 || streamTail != "stream-ok\n" {
			t.Fatalf("concurrent ExecStream interrupted: tail=%q code=%d err=%v", streamTail, streamCode, streamErr)
		}

		res, err := client.Exec(ctx, target, "after")
		if err != nil || res.Stdout != "ok:after\n" {
			t.Fatalf("subsequent Exec failed: res=%+v err=%v", res, err)
		}
		if got := srv.AcceptCount(); got != 1 {
			t.Fatalf("AcceptCount = %d, want 1 (shared healthy connection must not be evicted)", got)
		}
	})

	t.Run("transport disconnect during subsystem request returns ConnectError and evicts conn", func(t *testing.T) {
		srv, client, target := setupTransport(t)
		target.ServerID = "srv-sftp-sub-disconnect"

		ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
		defer cancel()

		if _, err := client.Exec(ctx, target, "warm"); err != nil {
			t.Fatalf("warm Exec failed: %v", err)
		}
		if got := srv.AcceptCount(); got != 1 {
			t.Fatalf("AcceptCount after warm = %d, want 1", got)
		}

		var dropped atomic.Bool
		srv.mu.Lock()
		srv.subsystemHook = func(name string, req *gossh.Request, ch gossh.Channel) bool {
			if name == "sftp" && dropped.CompareAndSwap(false, true) {
				srv.CloseAllConns()
				return true
			}
			return false
		}
		srv.mu.Unlock()

		err := client.Upload(ctx, target, "/tmp/staging.bin", strings.NewReader("payload"))
		var connErr *remote.ConnectError
		if !errors.As(err, &connErr) {
			t.Fatalf("disconnect during RequestSubsystem err = %T (%v), want *remote.ConnectError", err, err)
		}

		res, err := client.Exec(ctx, target, "redial")
		if err != nil || res.Stdout != "ok:redial\n" {
			t.Fatalf("Exec after subsystem disconnect failed: res=%+v err=%v", res, err)
		}
		if got := srv.AcceptCount(); got != 2 {
			t.Fatalf("AcceptCount = %d, want 2 (dead conn evicted and redialed)", got)
		}
	})
}

func TestTransportUploadDrainsLargeStderr(t *testing.T) {
	srv, client, target := setupTransport(t)
	dir := t.TempDir()

	// Exceed the 2 MiB SSH channel flow-control window (64 * 32 KiB) via stderr
	// before starting the SFTP protocol handshake.
	const stderrBytes = 2*1024*1024 + 512*1024 + 64*1024
	chunk := bytes.Repeat([]byte("E"), 32*1024)

	srv.mu.Lock()
	srv.sftpHandler = func(ch gossh.Channel) {
		for written := 0; written < stderrBytes; {
			n := min(len(chunk), stderrBytes-written)
			if _, err := ch.Stderr().Write(chunk[:n]); err != nil {
				return
			}
			written += n
		}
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

	payload := bytes.Repeat([]byte("upload-data-"), 4096)
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()

	if err := client.Upload(ctx, target, "after-stderr.bin", bytes.NewReader(payload)); err != nil {
		t.Fatalf("Upload blocked or failed when remote SFTP wrote >2.5 MiB stderr: %v", err)
	}
	got, err := os.ReadFile(filepath.Join(dir, "after-stderr.bin"))
	if err != nil || !bytes.Equal(got, payload) {
		t.Fatalf("uploaded bytes = %d (want %d), read err = %v", len(got), len(payload), err)
	}

	assertNoGoroutineMatching(t, []string{"internal/remote/ssh.(*Client).Upload.func"}, 500*time.Millisecond)
}

type testSFTPFileWriter struct {
	onOpen func(*sftp.Request) (io.WriterAt, error)
}

func (h *testSFTPFileWriter) Filewrite(r *sftp.Request) (io.WriterAt, error) {
	return h.onOpen(r)
}

type hookWriterAt struct {
	mu          sync.Mutex
	buf         bytes.Buffer
	writeCalls  int
	onWrite     func(call int, p []byte, off int64) error
	onClose     func() error
}

func (w *hookWriterAt) WriteAt(p []byte, off int64) (int, error) {
	w.mu.Lock()
	w.writeCalls++
	call := w.writeCalls
	w.mu.Unlock()
	if w.onWrite != nil {
		if err := w.onWrite(call, p, off); err != nil {
			return 0, err
		}
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	if int(off)+len(p) > w.buf.Len() {
		grown := make([]byte, int(off)+len(p))
		copy(grown, w.buf.Bytes())
		w.buf.Reset()
		w.buf.Write(grown)
	}
	copy(w.buf.Bytes()[off:], p)
	return len(p), nil
}

func (w *hookWriterAt) Close() error {
	if w.onClose != nil {
		return w.onClose()
	}
	return nil
}

func TestTransportUploadMidTransferDisconnectAndBusinessError(t *testing.T) {
	t.Run("mid-transfer disconnect returns ConnectError and evicts connection for redial", func(t *testing.T) {
		srv, client, target := setupTransport(t)
		target.ServerID = "srv-sftp-mid-drop"

		ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
		defer cancel()

		if _, err := client.Exec(ctx, target, "warm"); err != nil {
			t.Fatalf("warm Exec failed: %v", err)
		}
		if got := srv.AcceptCount(); got != 1 {
			t.Fatalf("AcceptCount after warm = %d, want 1", got)
		}

		var writesBeforeDrop atomic.Int32
		srv.mu.Lock()
		srv.sftpHandler = func(ch gossh.Channel) {
			writer := &hookWriterAt{
				onWrite: func(call int, _ []byte, _ int64) error {
					writesBeforeDrop.Store(int32(call))
					if call == 2 {
						srv.CloseAllConns()
					}
					return nil
				},
			}
			reqSrv := sftp.NewRequestServer(ch, sftp.Handlers{
				FilePut: &testSFTPFileWriter{
					onOpen: func(_ *sftp.Request) (io.WriterAt, error) {
						return writer, nil
					},
				},
			})
			defer reqSrv.Close()
			_ = reqSrv.Serve()
		}
		srv.mu.Unlock()

		payload := bytes.Repeat([]byte("M"), 512*1024)
		err := client.Upload(ctx, target, "/staging/mid.bin", bytes.NewReader(payload))
		var connErr *remote.ConnectError
		if !errors.As(err, &connErr) {
			t.Fatalf("mid-transfer disconnect err = %T (%v), want *remote.ConnectError", err, err)
		}
		if writesBeforeDrop.Load() < 2 {
			t.Fatalf("expected at least 2 SFTP write packets before disconnect, got %d", writesBeforeDrop.Load())
		}

		// Replace handler with a healthy server and verify redial succeeds cleanly.
		dir := t.TempDir()
		srv.mu.Lock()
		srv.sftpHandler = func(ch gossh.Channel) {
			server, sErr := sftp.NewServer(ch, sftp.WithServerWorkingDirectory(dir))
			if sErr != nil {
				t.Error(sErr)
				return
			}
			defer server.Close()
			_ = server.Serve()
		}
		srv.mu.Unlock()

		if err := client.Upload(ctx, target, "recovered.bin", strings.NewReader("recovered")); err != nil {
			t.Fatalf("subsequent Upload after mid-transfer disconnect failed: %v", err)
		}
		if got := srv.AcceptCount(); got != 2 {
			t.Fatalf("AcceptCount = %d, want 2 (dead conn evicted and redialed)", got)
		}
	})

	t.Run("disconnect during remote file close returns ConnectError and evicts connection", func(t *testing.T) {
		srv, client, target := setupTransport(t)
		target.ServerID = "srv-sftp-close-drop"

		ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
		defer cancel()

		if _, err := client.Exec(ctx, target, "warm"); err != nil {
			t.Fatalf("warm Exec failed: %v", err)
		}

		var closeReached atomic.Bool
		srv.mu.Lock()
		srv.sftpHandler = func(ch gossh.Channel) {
			writer := &hookWriterAt{
				onClose: func() error {
					closeReached.Store(true)
					srv.CloseAllConns()
					return nil
				},
			}
			reqSrv := sftp.NewRequestServer(ch, sftp.Handlers{
				FilePut: &testSFTPFileWriter{
					onOpen: func(_ *sftp.Request) (io.WriterAt, error) {
						return writer, nil
					},
				},
			})
			defer reqSrv.Close()
			_ = reqSrv.Serve()
		}
		srv.mu.Unlock()

		err := client.Upload(ctx, target, "/staging/close-drop.bin", strings.NewReader("payload"))
		var connErr *remote.ConnectError
		if !errors.As(err, &connErr) {
			t.Fatalf("close-phase disconnect err = %T (%v), want *remote.ConnectError", err, err)
		}
		if !closeReached.Load() {
			t.Fatal("expected SFTP server file Close to be reached before disconnect")
		}

		res, err := client.Exec(ctx, target, "redial")
		if err != nil || res.Stdout != "ok:redial\n" {
			t.Fatalf("Exec after close-phase disconnect failed: res=%+v err=%v", res, err)
		}
		if got := srv.AcceptCount(); got != 2 {
			t.Fatalf("AcceptCount = %d, want 2 (dead conn evicted and redialed)", got)
		}
	})

	t.Run("remote SFTP business error does not evict healthy connection", func(t *testing.T) {
		srv, client, target := setupTransport(t)
		target.ServerID = "srv-sftp-biz-err"

		ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
		defer cancel()

		if _, err := client.Exec(ctx, target, "warm"); err != nil {
			t.Fatalf("warm Exec failed: %v", err)
		}

		srv.mu.Lock()
		srv.sftpHandler = func(ch gossh.Channel) {
			reqSrv := sftp.NewRequestServer(ch, sftp.Handlers{
				FilePut: &testSFTPFileWriter{
					onOpen: func(r *sftp.Request) (io.WriterAt, error) {
						if strings.Contains(r.Filepath, "perm") {
							return nil, sftp.ErrSSHFxPermissionDenied
						}
						return nil, sftp.ErrSSHFxFailure
					},
				},
			})
			defer reqSrv.Close()
			_ = reqSrv.Serve()
		}
		srv.mu.Unlock()

		// 1. Permission denied error (normalised to os.ErrPermission by pkg/sftp).
		permErr := client.Upload(ctx, target, "/root/perm.bin", strings.NewReader("data"))
		var connErr *remote.ConnectError
		if errors.As(permErr, &connErr) {
			t.Fatalf("permission error must not be *remote.ConnectError, got %T (%v)", permErr, permErr)
		}
		if !errors.Is(permErr, os.ErrPermission) {
			t.Fatalf("permErr = %v, want os.ErrPermission", permErr)
		}

		// 2. General SFTP *sftp.StatusError (SSH_FX_FAILURE).
		statusErr := client.Upload(ctx, target, "/tmp/fail.bin", strings.NewReader("data"))
		if errors.As(statusErr, &connErr) {
			t.Fatalf("status error must not be *remote.ConnectError, got %T (%v)", statusErr, statusErr)
		}
		var sftpStatus *sftp.StatusError
		if !errors.As(statusErr, &sftpStatus) {
			t.Fatalf("statusErr = %T (%v), want *sftp.StatusError", statusErr, statusErr)
		}

		// Shared connection must still be healthy and reused.
		res, err := client.Exec(ctx, target, "still-alive")
		if err != nil || res.Stdout != "ok:still-alive\n" {
			t.Fatalf("Exec after SFTP business errors failed: res=%+v err=%v", res, err)
		}
		if got := srv.AcceptCount(); got != 1 {
			t.Fatalf("AcceptCount = %d, want 1 (healthy shared conn must not be evicted)", got)
		}
	})
}

// delayedDoneContext flips Err() without closing Done() so tests can
// deterministically observe select taking case err := <-runErrCh with err == nil
// while ctx.Err() is already non-nil.
type delayedDoneContext struct {
	context.Context
	errVal atomic.Pointer[error]
}

func (c *delayedDoneContext) Done() <-chan struct{} { return nil }

func (c *delayedDoneContext) Err() error {
	if p := c.errVal.Load(); p != nil {
		return *p
	}
	return nil
}

func (c *delayedDoneContext) setErr(err error) {
	c.errVal.Store(&err)
}

func TestTransportRunSessionPreservesCompletedResultWhenCtxExpires(t *testing.T) {
	for _, tc := range []struct {
		name   string
		ctxErr error
	}{
		{name: "deadline_exceeded", ctxErr: context.DeadlineExceeded},
		{name: "canceled", ctxErr: context.Canceled},
	} {
		t.Run("exec/"+tc.name, func(t *testing.T) {
			srv, client, target := setupTransport(t)
			ctx := &delayedDoneContext{Context: context.Background()}

			srv.setExecHandler(func(string) execResponse {
				return execResponse{
					stdout: "completed-ok\n",
					beforeExit: func() {
						ctx.setErr(tc.ctxErr)
					},
				}
			})

			res, err := client.Exec(ctx, target, "finish-before-done")
			if err != nil {
				t.Fatalf("completed Exec overwritten by ctx.Err(): err=%v (want nil)", err)
			}
			if res.ExitCode != 0 || res.Stdout != "completed-ok\n" {
				t.Fatalf("res=%+v, want stdout=%q exitCode=0", res, "completed-ok\n")
			}
		})

		t.Run("upload/"+tc.name, func(t *testing.T) {
			srv, client, target := setupTransport(t)
			dir := t.TempDir()
			ctx := &delayedDoneContext{Context: context.Background()}

			srv.mu.Lock()
			srv.sftpHandler = func(ch gossh.Channel) {
				server, err := sftp.NewServer(ch, sftp.WithServerWorkingDirectory(dir))
				if err != nil {
					t.Error(err)
					return
				}
				defer server.Close()
				_ = server.Serve()
			}
			srv.mu.Unlock()

			// Flip ctx.Err() right as the reader hits EOF, before upload finishes cleanly.
			payload := []byte("upload-completed-ok")
			src := &eofHookReader{
				r: bytes.NewReader(payload),
				onEOF: func() {
					ctx.setErr(tc.ctxErr)
				},
			}
			if err := client.Upload(ctx, target, "done.bin", src); err != nil {
				t.Fatalf("completed Upload overwritten by ctx.Err(): err=%v (want nil)", err)
			}
			got, err := os.ReadFile(filepath.Join(dir, "done.bin"))
			if err != nil || !bytes.Equal(got, payload) {
				t.Fatalf("uploaded file = %q (err=%v), want %q", got, err, payload)
			}
		})
	}
}

type eofHookReader struct {
	r     io.Reader
	onEOF func()
	once  sync.Once
}

func (e *eofHookReader) Read(p []byte) (int, error) {
	n, err := e.r.Read(p)
	if errors.Is(err, io.EOF) && e.onEOF != nil {
		e.once.Do(e.onEOF)
	}
	return n, err
}

func TestTransportCanceledUploadWaitsForSourceRead(t *testing.T) {
	t.Run("healthy shared connection", func(t *testing.T) { testCanceledUploadDuringRead(t, false) })
	t.Run("blackholed shared connection", func(t *testing.T) { testCanceledUploadDuringRead(t, true) })
}

func testCanceledUploadDuringRead(t *testing.T, blackhole bool) {
	dir := t.TempDir()
	srv, client, target := setupTransport(t)
	srv.mu.Lock()
	srv.sftpHandler = func(ch gossh.Channel) {
		s, err := sftp.NewServer(ch, sftp.WithServerWorkingDirectory(dir))
		if err != nil {
			t.Error(err)
			return
		}
		defer s.Close()
		_ = s.Serve()
	}
	srv.mu.Unlock()

	entered, resume := make(chan struct{}), make(chan struct{})
	resumeRead := sync.OnceFunc(func() { close(resume) })
	defer resumeRead()
	src := &eofHookReader{r: bytes.NewReader(nil), onEOF: func() {
		close(entered)
		<-resume
	}}
	ctx, stop := context.WithTimeout(t.Context(), 3*time.Second)
	defer stop()
	uploadCtx, cancelUpload := context.WithCancel(ctx)
	defer cancelUpload()
	srv.setExecHandler(func(cmd string) execResponse {
		if cmd == "peer" {
			if blackhole {
				srv.BlackholeActiveConns()
			}
			cancelUpload()
			return execResponse{delay: 500 * time.Millisecond, stdout: "peer-ok"}
		}
		return execResponse{stdout: "after-ok"}
	})
	done := make(chan error, 1)
	go func() { done <- client.Upload(uploadCtx, target, "upload", src) }()
	select {
	case <-entered:
	case <-ctx.Done():
		t.Fatal("upload did not reach the caller's reader")
	}
	// The peer is already on the upload's transport when its handler cancels Upload.
	peer, err := client.Exec(ctx, target, "peer")
	wantAccepts := int64(1)
	if blackhole {
		var connErr *remote.ConnectError
		if !errors.As(err, &connErr) {
			t.Fatalf("expected eviction while Read was blocked, peer error = %v", err)
		}
		wantAccepts = 2
	} else if err != nil || peer.Stdout != "peer-ok" || peer.ExitCode != 0 {
		t.Fatalf("concurrent Exec interrupted during local Read: result=%+v err=%v", peer, err)
	}
	select {
	case err := <-done:
		t.Fatalf("Upload returned %v with a source Read still in progress", err)
	default:
	}
	resumeRead()
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("Upload returned %v, want context.Canceled", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("Upload did not return after its source Read finished")
	}
	after, err := client.Exec(ctx, target, "after")
	if err != nil || after.Stdout != "after-ok" || srv.AcceptCount() != wantAccepts {
		t.Fatalf("subsequent Exec: result=%+v err=%v accepts=%d want %d", after, err, srv.AcceptCount(), wantAccepts)
	}
}

func TestTransportDeadlineExceededReturnsTimeoutError(t *testing.T) {
	t.Run("upload", func(t *testing.T) {
		srv, client, target := setupTransport(t)
		release := make(chan struct{})
		defer close(release)

		srv.mu.Lock()
		srv.sftpHandler = func(ch gossh.Channel) {
			<-release
		}
		srv.mu.Unlock()

		ctx, cancel := context.WithTimeout(t.Context(), 100*time.Millisecond)
		defer cancel()

		err := client.Upload(ctx, target, "/tmp/slow.bin", strings.NewReader("data"))
		var timeoutErr *remote.TimeoutError
		if !errors.As(err, &timeoutErr) {
			t.Fatalf("Upload deadline err = %T (%v), want *remote.TimeoutError", err, err)
		}
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("Upload deadline err = %v, want wrapped context.DeadlineExceeded", err)
		}
	})

	t.Run("stream", func(t *testing.T) {
		srv, client, target := setupTransport(t)
		release := make(chan struct{})
		defer close(release)

		srv.setExecHandler(func(string) execResponse {
			return execResponse{beforeExit: func() { <-release }}
		})

		ctx, cancel := context.WithTimeout(t.Context(), 100*time.Millisecond)
		defer cancel()

		_, _, err := client.ExecStream(ctx, target, "hang", nil, 64)
		var timeoutErr *remote.TimeoutError
		if !errors.As(err, &timeoutErr) {
			t.Fatalf("ExecStream deadline err = %T (%v), want *remote.TimeoutError", err, err)
		}
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("ExecStream deadline err = %v, want wrapped context.DeadlineExceeded", err)
		}
	})
}

func TestTransportUploadValidationAndWriteOnlyMode(t *testing.T) {
	t.Run("empty or whitespace path fails without dialing or evicting", func(t *testing.T) {
		srv, client, target := setupTransport(t)
		target.ServerID = "srv-sftp-empty-path"

		ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
		defer cancel()

		for _, badPath := range []string{"", "   \t\n"} {
			err := client.Upload(ctx, target, badPath, strings.NewReader("data"))
			if err == nil {
				t.Fatalf("Upload(%q) = nil, want error", badPath)
			}
			var connErr *remote.ConnectError
			if errors.As(err, &connErr) {
				t.Fatalf("Upload(%q) returned ConnectError %v, want parameter error", badPath, err)
			}
		}
		if got := srv.AcceptCount(); got != 0 {
			t.Fatalf("AcceptCount = %d, want 0 (empty path must not dial)", got)
		}

		// Warm up a pooled connection and ensure empty path does not evict it.
		if _, err := client.Exec(ctx, target, "warm"); err != nil {
			t.Fatalf("warm Exec failed: %v", err)
		}
		if err := client.Upload(ctx, target, "   ", strings.NewReader("data")); err == nil {
			t.Fatal("Upload(whitespace) = nil, want error")
		}
		if _, err := client.Exec(ctx, target, "reuse"); err != nil {
			t.Fatalf("Exec after empty-path Upload failed: %v", err)
		}
		if got := srv.AcceptCount(); got != 1 {
			t.Fatalf("AcceptCount = %d, want 1 (empty path must not evict pooled conn)", got)
		}
	})

	t.Run("opens remote file write-only without read flag", func(t *testing.T) {
		srv, client, target := setupTransport(t)

		var (
			mu       sync.Mutex
			gotFlags sftp.FileOpenFlags
			opened   bool
			sink     = &hookWriterAt{}
		)
		srv.mu.Lock()
		srv.sftpHandler = func(ch gossh.Channel) {
			// Capture the raw SFTP open pflags sent by Upload.
			reqSrv := sftp.NewRequestServer(ch, sftp.Handlers{
				FilePut: &testSFTPFileWriter{
					onOpen: func(r *sftp.Request) (io.WriterAt, error) {
						mu.Lock()
						gotFlags = r.Pflags()
						opened = true
						mu.Unlock()
						return sink, nil
					},
				},
			})
			defer reqSrv.Close()
			_ = reqSrv.Serve()
		}
		srv.mu.Unlock()

		ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
		defer cancel()

		payload := []byte("write-only-artifact")
		if err := client.Upload(ctx, target, "/staging/wo.bin", bytes.NewReader(payload)); err != nil {
			t.Fatalf("Upload with write-only SFTP server failed: %v", err)
		}
		mu.Lock()
		flags := gotFlags
		wasOpened := opened
		mu.Unlock()
		if !wasOpened {
			t.Fatal("SFTP Filewrite was not called")
		}
		if flags.Read || !flags.Write || !flags.Creat || !flags.Trunc {
			t.Fatalf("open pflags = %+v, want Write=true Creat=true Trunc=true Read=false", flags)
		}
		if got := sink.buf.Bytes(); !bytes.Equal(got, payload) {
			t.Fatalf("uploaded payload = %q, want %q", got, payload)
		}
	})
}

func TestTransportExecStreamDefaultMaxBytes(t *testing.T) {
	srv, client, target := setupTransport(t)

	const wantLimit = 524288
	if config.DefaultTaskOutputMaxBytes != wantLimit {
		t.Fatalf("config.DefaultTaskOutputMaxBytes = %d, want %d", config.DefaultTaskOutputMaxBytes, wantLimit)
	}
	fullOutput := "HEAD" + strings.Repeat("x", wantLimit+4088) + "TAIL"
	wantTail := fullOutput[len(fullOutput)-wantLimit:]

	srv.setExecHandler(func(string) execResponse {
		return execResponse{stdout: fullOutput}
	})

	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()

	for _, maxBytes := range []int{0, -1} {
		tail, code, err := client.ExecStream(ctx, target, "big-output", nil, maxBytes)
		if err != nil || code != 0 {
			t.Fatalf("ExecStream(maxBytes=%d) code=%d err=%v", maxBytes, code, err)
		}
		if len(tail) != wantLimit {
			t.Fatalf("ExecStream(maxBytes=%d) len(tail) = %d, want %d", maxBytes, len(tail), wantLimit)
		}
		if tail != wantTail {
			t.Fatalf("ExecStream(maxBytes=%d) tail mismatch (head=%q, end=%q)", maxBytes, tail[:16], tail[len(tail)-16:])
		}
	}
}
