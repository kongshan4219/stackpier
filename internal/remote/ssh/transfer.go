package ssh

import (
	"context"
	"errors"
	"io"
	"sync"

	"github.com/kongshan4219/stackpier/internal/config"
	"github.com/kongshan4219/stackpier/internal/remote"
	"github.com/pkg/sftp"
	gossh "golang.org/x/crypto/ssh"
)

var (
	_ remote.Uploader       = (*Client)(nil)
	_ remote.StreamExecutor = (*Client)(nil)
)

func (c *Client) Upload(ctx context.Context, target remote.Target, path string, src io.Reader) error {
	if src == nil {
		return errors.New("missing upload source")
	}
	return c.withSession(ctx, target, func(session *gossh.Session) error {
		rd, err := session.StdoutPipe()
		if err != nil {
			return err
		}
		wr, err := session.StdinPipe()
		if err != nil {
			return err
		}
		if err = session.RequestSubsystem("sftp"); err != nil {
			return &remote.ConnectError{Message: "failed to open sftp subsystem", Err: err}
		}
		client, err := sftp.NewClientPipe(rd, wr)
		if err != nil {
			return &remote.ConnectError{Message: "failed to initialize sftp", Err: err}
		}
		defer client.Close()
		file, err := client.Create(path)
		if err == nil {
			_, copyErr := io.Copy(file, src)
			err = errors.Join(copyErr, file.Close())
		}
		if errors.Is(err, sftp.ErrSSHFxConnectionLost) || errors.Is(err, sftp.ErrSSHFxNoConnection) {
			return &remote.ConnectError{Message: "sftp connection lost", Err: err}
		}
		return err
	})
}

func (c *Client) execTo(ctx context.Context, target remote.Target, cmd string, stdout, stderr io.Writer) (int, error) {
	code := 0
	err := c.withSession(ctx, target, func(session *gossh.Session) error {
		session.Stdout, session.Stderr = stdout, stderr
		err := session.Run(cmd)
		var exit *gossh.ExitError
		if errors.As(err, &exit) {
			code = exit.ExitStatus()
			return nil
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
	if out.err != nil {
		err = out.err
	}
	return string(out.buf[out.start:]) + string(out.buf[:out.start]), code, err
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
