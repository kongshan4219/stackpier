package ssh

import (
	"context"
	"errors"
	"io"

	"github.com/kongshan4219/stackpier/internal/remote"
	gossh "golang.org/x/crypto/ssh"
)

var _ remote.DuplexExecutor = (*Client)(nil)

type duplexPipes struct {
	io.Reader
	io.Writer
}

// A stale pooled SSH transport may be replaced by withSession during channel
// setup, before Start. Once the command starts, these two pipes never change.
func (c *Client) ExecDuplex(ctx context.Context, target remote.Target, cmd string, exchange func(io.ReadWriter) error) error {
	return c.withSession(ctx, target, callerOwnedIO, func(s *gossh.Session, _ *pooledConn) error {
		in, err := s.StdinPipe()
		if err != nil {
			return err
		}
		out, err := s.StdoutPipe()
		if err != nil {
			return err
		}
		s.Stderr = io.Discard // drain separately, including on early rejection
		if err := s.Start(cmd); err != nil {
			return &remote.ConnectError{Message: "failed to start duplex command"}
		}
		if err := exchange(duplexPipes{out, in}); err != nil {
			return err // withSession closes the channel without draining untrusted stdout
		}
		if err := in.Close(); err != nil && !errors.Is(err, io.EOF) {
			return err
		}
		if err := s.Wait(); err != nil {
			return errors.New("duplex command did not exit successfully")
		}
		return nil
	})
}
