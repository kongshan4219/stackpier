package ssh

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/kongshan4219/stackpier/internal/remote"
	gossh "golang.org/x/crypto/ssh"
)

var (
	_ remote.Executor = (*Client)(nil)

	errHostKeyCaptured = errors.New("ssh host key captured")
)

// Client is a pure-Go SSH implementation of remote.Executor.
type Client struct{}

// NewClient constructs a new pure-Go SSH executor.
func NewClient() *Client {
	return &Client{}
}

// Exec dials target over SSH, verifies or learns its host key, authenticates,
// and executes cmd non-interactively while honoring ctx cancellation/deadline.
func (c *Client) Exec(ctx context.Context, target remote.Target, cmd string) (remote.CommandResult, error) {
	if ctx == nil {
		ctx = context.Background()
	}

	authMethods, err := buildAuthMethods(target)
	if err != nil {
		return remote.CommandResult{}, err
	}

	addr, err := targetAddress(target)
	if err != nil {
		return remote.CommandResult{}, err
	}

	conn, err := dialTCP(ctx, addr)
	if err != nil {
		return remote.CommandResult{}, err
	}

	stopWatch := watchContextClose(ctx, conn)
	defer func() {
		stopWatch()
		_ = conn.Close()
	}()

	expectedFP := strings.TrimSpace(target.HostKeyFingerprint)
	var (
		cbMu       sync.Mutex
		mismatch   *remote.HostKeyMismatchError
		learnedErr error
	)

	sshCfg := &gossh.ClientConfig{
		User: target.Username,
		Auth: authMethods,
		HostKeyCallback: func(_ string, _ net.Addr, key gossh.PublicKey) error {
			observedFP := gossh.FingerprintSHA256(key)
			if expectedFP == "" {
				if target.OnHostKeyLearned != nil {
					if err := target.OnHostKeyLearned(ctx, observedFP); err != nil {
						cbMu.Lock()
						learnedErr = err
						cbMu.Unlock()
						return err
					}
				}
				return nil
			}
			if observedFP != expectedFP {
				mErr := &remote.HostKeyMismatchError{
					ExpectedFingerprint: expectedFP,
					ObservedFingerprint: observedFP,
				}
				cbMu.Lock()
				mismatch = mErr
				cbMu.Unlock()
				return mErr
			}
			return nil
		},
	}

	sshConn, chans, reqs, err := gossh.NewClientConn(conn, addr, sshCfg)
	if err != nil {
		cbMu.Lock()
		mErr := mismatch
		lErr := learnedErr
		cbMu.Unlock()

		if mErr != nil {
			return remote.CommandResult{}, mErr
		}
		if lErr != nil {
			return remote.CommandResult{}, lErr
		}
		if isTimeoutError(ctx, err) {
			return remote.CommandResult{}, &remote.TimeoutError{
				Message: "ssh handshake timed out",
				Err:     err,
			}
		}
		if errors.Is(ctx.Err(), context.Canceled) {
			return remote.CommandResult{}, ctx.Err()
		}
		if isAuthFailure(err) {
			return remote.CommandResult{}, &remote.AuthError{
				Message: "ssh authentication failed",
			}
		}
		return remote.CommandResult{}, &remote.ConnectError{
			Message: fmt.Sprintf("ssh handshake failed for %s", addr),
			Err:     err,
		}
	}

	sshClient := gossh.NewClient(sshConn, chans, reqs)
	defer func() {
		_ = sshClient.Close()
	}()

	session, err := sshClient.NewSession()
	if err != nil {
		if isTimeoutError(ctx, err) {
			return remote.CommandResult{}, &remote.TimeoutError{
				Message: "ssh session setup timed out",
				Err:     err,
			}
		}
		if errors.Is(ctx.Err(), context.Canceled) {
			return remote.CommandResult{}, ctx.Err()
		}
		return remote.CommandResult{}, &remote.ConnectError{
			Message: "failed to open ssh session",
			Err:     err,
		}
	}
	defer func() {
		_ = session.Close()
	}()

	var stdoutBuf, stderrBuf bytes.Buffer
	session.Stdout = &stdoutBuf
	session.Stderr = &stderrBuf

	err = session.Run(cmd)
	if err == nil {
		return remote.CommandResult{
			Stdout:   stdoutBuf.String(),
			Stderr:   stderrBuf.String(),
			ExitCode: 0,
		}, nil
	}

	if isTimeoutError(ctx, err) {
		return remote.CommandResult{}, &remote.TimeoutError{
			Message: "ssh command timed out",
			Err:     err,
		}
	}

	var exitErr *gossh.ExitError
	if errors.As(err, &exitErr) {
		return remote.CommandResult{
			Stdout:   stdoutBuf.String(),
			Stderr:   stderrBuf.String(),
			ExitCode: exitErr.ExitStatus(),
		}, nil
	}

	if errors.Is(ctx.Err(), context.Canceled) {
		return remote.CommandResult{}, ctx.Err()
	}

	return remote.CommandResult{}, &remote.ConnectError{
		Message: "ssh command execution failed",
		Err:     err,
	}
}

// FetchHostKey connects to target, reads and cryptographically verifies the remote
// host public key during SSH key exchange, and immediately closes the connection
// without opening a session or executing any command.
func (c *Client) FetchHostKey(ctx context.Context, target remote.Target) (string, error) {
	if ctx == nil {
		ctx = context.Background()
	}

	addr, err := targetAddress(target)
	if err != nil {
		return "", err
	}

	conn, err := dialTCP(ctx, addr)
	if err != nil {
		return "", err
	}

	stopWatch := watchContextClose(ctx, conn)
	defer func() {
		stopWatch()
		_ = conn.Close()
	}()

	var (
		mu         sync.Mutex
		observedFP string
	)

	user := strings.TrimSpace(target.Username)
	if user == "" {
		user = "stackpier"
	}

	sshCfg := &gossh.ClientConfig{
		User: user,
		HostKeyCallback: func(_ string, _ net.Addr, key gossh.PublicKey) error {
			mu.Lock()
			observedFP = gossh.FingerprintSHA256(key)
			mu.Unlock()
			return errHostKeyCaptured
		},
	}

	sshConn, _, _, err := gossh.NewClientConn(conn, addr, sshCfg)
	if sshConn != nil {
		_ = sshConn.Close()
	}

	mu.Lock()
	fp := observedFP
	mu.Unlock()
	if fp != "" {
		return fp, nil
	}

	if isTimeoutError(ctx, err) {
		return "", &remote.TimeoutError{
			Message: "ssh host key fetch timed out",
			Err:     err,
		}
	}
	if errors.Is(ctx.Err(), context.Canceled) {
		return "", ctx.Err()
	}
	return "", &remote.ConnectError{
		Message: fmt.Sprintf("failed to fetch ssh host key from %s", addr),
		Err:     err,
	}
}

func targetAddress(target remote.Target) (string, error) {
	host := strings.TrimSpace(target.Host)
	if host == "" {
		return "", &remote.ConnectError{Message: "ssh target host must not be empty"}
	}
	if target.Port < 1 || target.Port > 65535 {
		return "", &remote.ConnectError{Message: "ssh target port must be between 1 and 65535"}
	}
	return net.JoinHostPort(host, strconv.Itoa(target.Port)), nil
}

func buildAuthMethods(target remote.Target) ([]gossh.AuthMethod, error) {
	if strings.TrimSpace(target.Username) == "" {
		return nil, &remote.AuthError{Message: "ssh username must not be empty"}
	}

	switch target.AuthType {
	case remote.AuthTypePassword:
		if target.Secret == "" {
			return nil, &remote.AuthError{Message: "ssh password must not be empty"}
		}
		return []gossh.AuthMethod{gossh.Password(target.Secret)}, nil

	case remote.AuthTypePrivateKey:
		if strings.TrimSpace(target.Secret) == "" {
			return nil, &remote.AuthError{Message: "ssh private key must not be empty"}
		}
		var (
			signer gossh.Signer
			err    error
		)
		if target.Passphrase != "" {
			signer, err = gossh.ParsePrivateKeyWithPassphrase([]byte(target.Secret), []byte(target.Passphrase))
			if err != nil {
				return nil, &remote.AuthError{Message: "failed to parse encrypted ssh private key with passphrase"}
			}
		} else {
			signer, err = gossh.ParsePrivateKey([]byte(target.Secret))
			if err != nil {
				var missingPassErr *gossh.PassphraseMissingError
				if errors.As(err, &missingPassErr) {
					return nil, &remote.AuthError{Message: "ssh private key requires a passphrase"}
				}
				return nil, &remote.AuthError{Message: "failed to parse ssh private key"}
			}
		}
		return []gossh.AuthMethod{gossh.PublicKeys(signer)}, nil

	default:
		return nil, &remote.AuthError{Message: "unsupported ssh authentication type"}
	}
}

func dialTCP(ctx context.Context, addr string) (net.Conn, error) {
	var dialer net.Dialer
	conn, err := dialer.DialContext(ctx, "tcp", addr)
	if err != nil {
		if isTimeoutError(ctx, err) {
			return nil, &remote.TimeoutError{
				Message: fmt.Sprintf("ssh dial timed out for %s", addr),
				Err:     err,
			}
		}
		if errors.Is(ctx.Err(), context.Canceled) {
			return nil, ctx.Err()
		}
		return nil, &remote.ConnectError{
			Message: fmt.Sprintf("failed to dial ssh target %s", addr),
			Err:     err,
		}
	}

	// Rely on watchContextClose (driven strictly by <-ctx.Done()) to abort the
	// connection on deadline/cancellation, guaranteeing ctx.Err() is already set
	// before ssh.Session.Run observes a closed transport (avoiding ExitMissingError races).
	return conn, nil
}

func watchContextClose(ctx context.Context, conn net.Conn) func() {
	if ctx.Done() == nil {
		return func() {}
	}

	done := make(chan struct{})
	watchDone := make(chan struct{})
	go func() {
		defer close(watchDone)
		select {
		case <-ctx.Done():
			_ = conn.SetDeadline(time.Now())
			_ = conn.Close()
		case <-done:
		}
	}()

	var once sync.Once
	return func() {
		once.Do(func() {
			close(done)
			<-watchDone
		})
	}
}

func isTimeoutError(ctx context.Context, err error) bool {
	if errors.Is(ctx.Err(), context.DeadlineExceeded) {
		return true
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return true
	}
	var netErr net.Error
	return errors.As(err, &netErr) && netErr.Timeout()
}

func isAuthFailure(err error) bool {
	if err == nil {
		return false
	}
	msg := err.Error()
	return strings.Contains(msg, "unable to authenticate") || strings.Contains(msg, "no supported methods remain")
}
