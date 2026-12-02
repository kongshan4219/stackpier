package ssh

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"strings"
	"syscall"
	"testing"

	"github.com/kongshan4219/stackpier/internal/remote"
	"github.com/pkg/sftp"
)

func TestStreamCommandCancellationOrder(t *testing.T) {
	for _, tc := range []struct {
		name             string
		sessionErr       error
		cancelDuringCopy bool
	}{
		{name: "cancel after output"},
		{name: "cancel during session cleanup", sessionErr: context.Canceled},
		{name: "cancel before output drains", cancelDuringCopy: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			stream := streamCommand{out: streamOutput{limit: 4}}
			stdout, writer := io.Pipe()
			defer stdout.Close()
			if err := stream.run(ctx, stdout, strings.NewReader(""), func() error { return nil }); err != nil {
				t.Fatal(err)
			}
			var wantErr error
			if tc.cancelDuringCopy {
				cancel()
				wantErr = context.Canceled
			}
			if _, err := io.WriteString(writer, "tail"); err != nil {
				t.Fatal(err)
			}
			writer.Close()
			stream.copies.Wait()
			cancel()

			tail, code, err := stream.result(tc.sessionErr)
			if tail != "tail" || code != 0 || !errors.Is(err, wantErr) {
				t.Fatalf("tail=%q code=%d err=%v, want tail, 0, %v", tail, code, err, wantErr)
			}
		})
	}
}

func TestStreamCommandCanceledWaitingForExit(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	stream := streamCommand{out: streamOutput{limit: 4}}
	sessionErr := stream.run(ctx, strings.NewReader("tail"), strings.NewReader(""), func() error {
		stream.copies.Wait()
		cancel()
		return nil
	})
	tail, code, err := stream.result(sessionErr)
	if tail != "tail" || code != 0 || !errors.Is(err, context.Canceled) {
		t.Fatalf("tail=%q code=%d err=%v, want tail, 0, context.Canceled", tail, code, err)
	}
}

func TestTransportClassifySFTPError(t *testing.T) {
	livePC := &pooledConn{done: make(chan struct{})}
	deadCh := make(chan struct{})
	close(deadCh)
	deadPC := &pooledConn{done: deadCh}

	disconnectCases := []struct {
		name string
		err  error
		pc   *pooledConn
	}{
		{name: "raw EOF", err: io.EOF, pc: livePC},
		{name: "wrapped sendPacket EOF", err: fmt.Errorf("failed to send packet: %w", io.EOF), pc: livePC},
		{name: "unexpected EOF", err: io.ErrUnexpectedEOF, pc: livePC},
		{name: "closed pipe", err: io.ErrClosedPipe, pc: livePC},
		{name: "net ErrClosed", err: net.ErrClosed, pc: livePC},
		{name: "net OpError", err: &net.OpError{Op: "write", Net: "tcp", Err: errors.New("broken")}, pc: livePC},
		{name: "syscall EPIPE", err: syscall.EPIPE, pc: livePC},
		{name: "syscall ECONNRESET", err: syscall.ECONNRESET, pc: livePC},
		{name: "sftp ErrSSHFxConnectionLost", err: sftp.ErrSSHFxConnectionLost, pc: livePC},
		{name: "sftp ErrSSHFxNoConnection", err: sftp.ErrSSHFxNoConnection, pc: livePC},
		{name: "sftp StatusError connection lost", err: &sftp.StatusError{Code: uint32(sftp.ErrSSHFxConnectionLost)}, pc: livePC},
		{name: "underlying ssh conn already dead", err: errors.New("channel write failed"), pc: deadPC},
	}

	for _, tc := range disconnectCases {
		t.Run("disconnect/"+tc.name, func(t *testing.T) {
			got := classifySFTPError("sftp connection lost", tc.err, tc.pc)
			var connErr *remote.ConnectError
			if !errors.As(got, &connErr) {
				t.Fatalf("classifySFTPError(%v) = %T (%v), want *remote.ConnectError", tc.err, got, got)
			}
			if !errors.Is(got, tc.err) {
				t.Fatalf("classifySFTPError(%v) does not wrap original error: %v", tc.err, got)
			}
		})
	}

	businessCases := []struct {
		name string
		err  error
	}{
		{name: "permission denied", err: os.ErrPermission},
		{name: "not exist", err: os.ErrNotExist},
		{name: "sftp status failure", err: &sftp.StatusError{Code: uint32(sftp.ErrSSHFxFailure)}},
		{name: "sftp status op unsupported", err: &sftp.StatusError{Code: uint32(sftp.ErrSSHFxOpUnsupported)}},
	}

	for _, tc := range businessCases {
		t.Run("business/"+tc.name, func(t *testing.T) {
			got := classifySFTPError("sftp failed", tc.err, livePC)
			var connErr *remote.ConnectError
			if errors.As(got, &connErr) {
				t.Fatalf("classifySFTPError(%v) returned ConnectError %v, want original business error", tc.err, got)
			}
			if !errors.Is(got, tc.err) {
				t.Fatalf("classifySFTPError(%v) = %v, want %v", tc.err, got, tc.err)
			}
		})
	}
}

func TestTransportCopyUploadSeparatesReadAndWriteErrors(t *testing.T) {
	t.Run("write EOF is returned as writeErr and not swallowed", func(t *testing.T) {
		writeErrSent := fmt.Errorf("failed to send packet: %w", io.EOF)
		readErr, writeErr := copyUpload(errWriter{err: writeErrSent}, bytes.NewReader([]byte("payload")))
		if readErr != nil {
			t.Fatalf("readErr = %v, want nil", readErr)
		}
		if !errors.Is(writeErr, io.EOF) {
			t.Fatalf("writeErr = %v, want wrapped io.EOF", writeErr)
		}
	})

	t.Run("source read error is returned as readErr not writeErr", func(t *testing.T) {
		srcErr := errors.New("local disk read failed")
		var dst bytes.Buffer
		readErr, writeErr := copyUpload(&dst, errReader{err: srcErr})
		if writeErr != nil {
			t.Fatalf("writeErr = %v, want nil", writeErr)
		}
		if !errors.Is(readErr, srcErr) {
			t.Fatalf("readErr = %v, want %v", readErr, srcErr)
		}
	})
}

type errWriter struct{ err error }

func (w errWriter) Write([]byte) (int, error) { return 0, w.err }

type errReader struct{ err error }

func (r errReader) Read([]byte) (int, error) { return 0, r.err }
