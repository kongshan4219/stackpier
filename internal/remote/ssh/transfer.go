package ssh

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"strings"
	"sync"
	"syscall"

	"github.com/kongshan4219/stackpier/internal/config"
	"github.com/kongshan4219/stackpier/internal/remote"
	"github.com/pkg/sftp"
	gossh "golang.org/x/crypto/ssh"
)

const sshSubsystemRejectedMsg = "ssh: subsystem request failed"

var (
	_ remote.Uploader       = (*Client)(nil)
	_ remote.StreamExecutor = (*Client)(nil)
)

func (c *Client) Upload(ctx context.Context, target remote.Target, path string, src io.Reader) error {
	if strings.TrimSpace(path) == "" {
		return errors.New("missing upload path")
	}
	if src == nil {
		return errors.New("missing upload source")
	}
	return c.withSession(ctx, target, func(session *gossh.Session, pc *pooledConn) error {
		rd, err := session.StdoutPipe()
		if err != nil {
			return err
		}
		wr, err := session.StdinPipe()
		if err != nil {
			return err
		}
		stderr, err := session.StderrPipe()
		if err != nil {
			return err
		}

		stderrDone := make(chan struct{})
		go func() {
			defer close(stderrDone)
			_, _ = io.Copy(io.Discard, stderr)
		}()
		defer func() {
			_ = session.Close()
			<-stderrDone
		}()

		if err = session.RequestSubsystem("sftp"); err != nil {
			if isSFTPSubsystemRejected(err, pc) {
				return fmt.Errorf("sftp subsystem rejected: %w", err)
			}
			return &remote.ConnectError{Message: "failed to open sftp subsystem", Err: err}
		}

		client, err := sftp.NewClientPipe(rd, wr)
		if err != nil {
			return &remote.ConnectError{Message: "failed to initialize sftp", Err: err}
		}
		defer client.Close()

		file, err := client.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_TRUNC)
		if err != nil {
			return classifySFTPError("sftp open failed", err, pc)
		}

		readErr, writeErr := copyUpload(file, src)
		closeErr := file.Close()
		if writeErr != nil {
			if isSFTPDisconnectError(writeErr, pc) || isSFTPDisconnectError(closeErr, pc) {
				return &remote.ConnectError{Message: "sftp connection lost", Err: errors.Join(writeErr, closeErr)}
			}
			return errors.Join(writeErr, closeErr)
		}
		if readErr != nil {
			if isSFTPDisconnectError(closeErr, pc) {
				return &remote.ConnectError{Message: "sftp connection lost", Err: errors.Join(readErr, closeErr)}
			}
			return readErr
		}
		if closeErr != nil {
			return classifySFTPError("sftp close failed", closeErr, pc)
		}
		return nil
	})
}

func isSFTPSubsystemRejected(err error, pc *pooledConn) bool {
	if err == nil || pc.isDisconnected() {
		return false
	}
	return err.Error() == sshSubsystemRejectedMsg
}

func copyUpload(dst io.Writer, src io.Reader) (readErr, writeErr error) {
	buf := make([]byte, 32*1024)
	for {
		nr, er := src.Read(buf)
		if nr > 0 {
			nw, ew := dst.Write(buf[:nr])
			if ew != nil {
				return nil, ew
			}
			if nw != nr {
				return nil, io.ErrShortWrite
			}
		}
		if er != nil {
			if errors.Is(er, io.EOF) {
				return nil, nil
			}
			return er, nil
		}
	}
}

func classifySFTPError(msg string, err error, pc *pooledConn) error {
	if err == nil {
		return nil
	}
	if isSFTPDisconnectError(err, pc) {
		return &remote.ConnectError{Message: msg, Err: err}
	}
	return err
}

func isSFTPDisconnectError(err error, pc *pooledConn) bool {
	if err == nil {
		return false
	}
	if pc.isDisconnected() {
		return true
	}
	if errors.Is(err, sftp.ErrSSHFxConnectionLost) || errors.Is(err, sftp.ErrSSHFxNoConnection) {
		return true
	}
	var statusErr *sftp.StatusError
	if errors.As(err, &statusErr) {
		code := statusErr.FxCode()
		if code == sftp.ErrSSHFxConnectionLost || code == sftp.ErrSSHFxNoConnection {
			return true
		}
	}
	if errors.Is(err, io.EOF) ||
		errors.Is(err, io.ErrUnexpectedEOF) ||
		errors.Is(err, io.ErrClosedPipe) ||
		errors.Is(err, net.ErrClosed) ||
		errors.Is(err, syscall.EPIPE) ||
		errors.Is(err, syscall.ECONNRESET) ||
		errors.Is(err, syscall.ECONNABORTED) {
		return true
	}
	var netErr net.Error
	return errors.As(err, &netErr)
}

func (c *Client) execTo(ctx context.Context, target remote.Target, cmd string, stdout, stderr io.Writer) (int, error) {
	code := 0
	err := c.withSession(ctx, target, func(session *gossh.Session, _ *pooledConn) error {
		session.Stdout, session.Stderr = stdout, stderr
		err := session.Run(cmd)
		var exit *gossh.ExitError
		if errors.As(err, &exit) {
			code = exit.ExitStatus()
			return nil
		}
		if out, ok := stdout.(*streamOutput); ok {
			if sinkErr := out.sinkErr(); sinkErr != nil {
				return sinkErr
			}
		}
		if err != nil {
			return &remote.ConnectError{Message: "ssh command execution failed", Err: err}
		}
		return nil
	})
	return code, err
}

func (c *Client) ExecStream(ctx context.Context, target remote.Target, cmd string, dst io.Writer, maxBytes int) (string, int, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	if maxBytes <= 0 {
		maxBytes = config.DefaultTaskOutputMaxBytes
	}
	out := &streamOutput{dst: dst, limit: maxBytes, cancel: cancel}
	code, err := c.execTo(ctx, target, cmd, out, out)
	if sinkErr := out.sinkErr(); sinkErr != nil {
		err = sinkErr
	}
	return out.tail(), code, err
}

// The SSH package copies stdout and stderr concurrently. Serialize delivery to
// the caller and keep a circular buffer of their combined output in that order.
type streamOutput struct {
	mu     sync.Mutex
	dst    io.Writer
	limit  int
	cancel context.CancelFunc
	err    error
	buf    []byte
	start  int
}

func (o *streamOutput) Write(p []byte) (int, error) {
	o.mu.Lock()
	defer o.mu.Unlock()
	if o.err != nil {
		return 0, o.err
	}
	n := len(p)
	if n >= o.limit {
		o.buf = append(o.buf[:0], p[n-o.limit:]...)
		o.start = 0
	} else {
		fill := min(o.limit-len(o.buf), n)
		o.buf = append(o.buf, p[:fill]...)
		rest := p[fill:]
		if len(rest) > 0 {
			k := copy(o.buf[o.start:], rest)
			copy(o.buf, rest[k:])
			o.start = (o.start + len(rest)) % o.limit
		}
	}
	if o.dst != nil {
		var err error
		n, err = o.dst.Write(p)
		if err == nil && n != len(p) {
			err = io.ErrShortWrite
		}
		if err != nil {
			o.err = err
			o.cancel()
			return n, err
		}
	}
	return n, nil
}

func (o *streamOutput) sinkErr() error {
	o.mu.Lock()
	defer o.mu.Unlock()
	return o.err
}

func (o *streamOutput) tail() string {
	o.mu.Lock()
	defer o.mu.Unlock()
	return string(o.buf[o.start:]) + string(o.buf[:o.start])
}
