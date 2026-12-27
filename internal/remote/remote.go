package remote

import (
	"context"
	"fmt"
	"github.com/kongshan4219/stackpier/internal/apperr"
	"io"
	"net/http"
)

// Supported SSH authentication modes.
const (
	AuthTypePassword   = "password"
	AuthTypePrivateKey = "private_key"
)

// Target describes a remote Linux host and SSH connection parameters.
// Secret and Passphrase must never be logged or included in error messages.
type Target struct {
	ServerID           string
	Host               string
	Port               int
	Username           string
	AuthType           string
	Secret             string
	Passphrase         string
	HostKeyFingerprint string
	UseSudo            bool // Deprecated identity evidence; true is rejected for connections.
	OnHostKeyLearned   func(ctx context.Context, fingerprint string) error
}

// CommandResult captures stdout, stderr, and exit status from a remote command.
type CommandResult struct {
	Stdout   string
	Stderr   string
	ExitCode int
}

// Executor abstracts remote command execution and SSH host key retrieval.
type Executor interface {
	Exec(ctx context.Context, target Target, cmd string) (CommandResult, error)
	FetchHostKey(ctx context.Context, target Target) (string, error)
}

// Uploader streams src to a caller-owned remote staging path. The caller cleans
// up partial files and supplies a reader whose Read returns promptly on cancellation.
type Uploader interface {
	Upload(ctx context.Context, target Target, path string, src io.Reader) error
}

// StreamExecutor forwards merged stdout/stderr to dst as it arrives and returns
// the last maxBytes bytes and command exit status. A nonpositive limit selects
// the configured package default (512 KiB). dst may be nil. Its writes are
// serialized and must return promptly on cancellation.
type StreamExecutor interface {
	ExecStream(ctx context.Context, target Target, cmd string, dst io.Writer, maxBytes int) (tail string, exitCode int, err error)
}

// SplitStreamExecutor optionally preserves pipe identity for record-oriented consumers.
// Writes to stdout and stderr are serialized with each other and finish before
// return. Either destination may be nil. The private tail and exit semantics
// are identical to StreamExecutor, including the combined delivery order.
// A merged stream cannot be adapted to this interface by guessing boundaries.
type SplitStreamExecutor interface {
	ExecStreamSplit(ctx context.Context, target Target, cmd string, stdout, stderr io.Writer, maxBytes int) (tail string, exitCode int, err error)
}

// HostKeyMismatchError is returned when the remote host key differs from the stored fingerprint.
type HostKeyMismatchError struct {
	ExpectedFingerprint string
	ObservedFingerprint string
}

func (e *HostKeyMismatchError) Error() string {
	if e == nil {
		return ""
	}
	return fmt.Sprintf("ssh host key mismatch: expected %s, observed %s", e.ExpectedFingerprint, e.ObservedFingerprint)
}

// AuthError indicates SSH credential parsing or remote authentication failure.
// Its Message must always be sanitized and never contain secret material.
type AuthError struct {
	Message string
}

func (e *AuthError) Error() string {
	if e == nil || e.Message == "" {
		return "ssh authentication failed"
	}
	return e.Message
}

// ConnectError indicates TCP dial, SSH transport handshake, or channel setup failure.
type ConnectError struct {
	Message string
	Err     error
}

func (e *ConnectError) Error() string {
	if e == nil {
		return ""
	}
	if e.Message == "" {
		if e.Err != nil {
			return e.Err.Error()
		}
		return "ssh connection failed"
	}
	if e.Err != nil {
		return e.Message + ": " + e.Err.Error()
	}
	return e.Message
}

func (e *ConnectError) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.Err
}

// TimeoutError indicates a dial, handshake, or command exceeded its context deadline.
type TimeoutError struct {
	Message string
	Err     error
}

func (e *TimeoutError) Error() string {
	if e == nil {
		return ""
	}
	if e.Message == "" {
		return "ssh operation timed out"
	}
	return e.Message
}

func (e *TimeoutError) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.Err
}

// RequireRootSSH prevents any managed connection from using a non-root
// account or the removed escalation mode. The transport also verifies UID 0.
func RequireRootSSH(target Target) error {
	if target.Username != "root" || target.UseSudo {
		return RootRequired()
	}
	return nil
}

func RootRequired() *apperr.AppError {
	return apperr.New(http.StatusUnprocessableEntity, apperr.CodeRemotePermissionDenied,
		"目标机必须使用 root SSH 登录（UID 0）", map[string]any{"reason": "root_required", "required": "root"})
}
