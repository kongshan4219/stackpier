package remote

import (
	"context"
	"io"
)

// DuplexExecutor optionally runs one non-interactive command and lends its
// stdout (Read) and stdin (Write) to exchange. Stderr is never protocol data.
// Invoke exchange at most once, never reconnect/replay it, and join it before
// returning. Cancellation must interrupt pipe I/O. The callback must not keep
// the stream or block on work unrelated to it. Propagate its error and abort;
// on nil, close stdin and require a successful command exit.
type DuplexExecutor interface {
	ExecDuplex(ctx context.Context, target Target, cmd string, exchange func(io.ReadWriter) error) error
}
