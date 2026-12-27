package ssh

import (
	"bytes"
	"context"
	"crypto/sha256"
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

const (
	defaultIdleTTL           = 5 * time.Minute
	defaultReapInterval      = 1 * time.Minute
	sessionCloseGraceTimeout = 250 * time.Millisecond
)

var (
	_ remote.Executor = (*Client)(nil)

	errHostKeyCaptured = errors.New("ssh host key captured")
)

// ClientOptions configures connection pooling and idle reclamation for Client.
type ClientOptions struct {
	IdleTTL      time.Duration
	ReapInterval time.Duration
}

type connSpec struct {
	host                string
	port                int
	username            string
	authType            string
	secretHash          [32]byte
	passphraseHash      [32]byte
	verifiedFingerprint string
}

type pooledConn struct {
	spec      connSpec
	sshClient *gossh.Client
	done      chan struct{}

	inFlight  int64
	lastUsed  time.Time
	closed    bool
	closeOnce sync.Once
}

func (p *pooledConn) isDisconnected() bool {
	if p == nil || p.done == nil {
		return false
	}
	select {
	case <-p.done:
		return true
	default:
		return false
	}
}

func (p *pooledConn) closeClient() {
	if p == nil {
		return
	}
	p.closeOnce.Do(func() {
		if p.sshClient != nil {
			_ = p.sshClient.Close()
		}
	})
}

// Client is a pure-Go SSH implementation of remote.Executor backed by a
// per-target persistent connection pool with idle reclamation and reconnection.
type Client struct {
	idleTTL      time.Duration
	reapInterval time.Duration

	mu            sync.Mutex
	pool          map[string]*pooledConn
	invalidateGen uint64
	closed        bool
	stopCh        chan struct{}
	reapDone      chan struct{}
	closeOnce     sync.Once
}

// NewClient constructs a pure-Go SSH executor with default pool options.
func NewClient() *Client {
	return NewClientWithOptions(ClientOptions{})
}

// NewClientWithOptions constructs a pure-Go SSH executor with custom pool options.
func NewClientWithOptions(opts ClientOptions) *Client {
	idleTTL := opts.IdleTTL
	if idleTTL <= 0 {
		idleTTL = defaultIdleTTL
	}
	reapInterval := opts.ReapInterval
	if reapInterval <= 0 {
		reapInterval = defaultReapInterval
	}

	c := &Client{
		idleTTL:      idleTTL,
		reapInterval: reapInterval,
		pool:         make(map[string]*pooledConn),
		stopCh:       make(chan struct{}),
		reapDone:     make(chan struct{}),
	}
	go c.reapLoop()
	return c
}

// Invalidate evicts and closes any pooled SSH connection for serverID.
// It is concurrency-safe and idempotent.
func (c *Client) Invalidate(serverID string) {
	if c == nil {
		return
	}
	key := strings.TrimSpace(serverID)
	if key == "" {
		return
	}

	c.mu.Lock()
	c.invalidateGen++
	pc, ok := c.pool[key]
	if ok {
		delete(c.pool, key)
		pc.closed = true
	}
	c.mu.Unlock()

	if ok {
		pc.closeClient()
	}
}

// Close stops the background idle reaper and closes all pooled SSH connections.
// It is concurrency-safe and idempotent.
func (c *Client) Close() error {
	if c == nil {
		return nil
	}
	c.closeOnce.Do(func() {
		c.mu.Lock()
		c.closed = true
		conns := make([]*pooledConn, 0, len(c.pool))
		for k, pc := range c.pool {
			pc.closed = true
			conns = append(conns, pc)
			delete(c.pool, k)
		}
		stopCh := c.stopCh
		reapDone := c.reapDone
		c.mu.Unlock()

		if stopCh != nil {
			close(stopCh)
		}
		for _, pc := range conns {
			pc.closeClient()
		}
		if reapDone != nil {
			<-reapDone
		}
	})
	return nil
}

// Exec dials or reuses a verified SSH connection to target and executes cmd
// non-interactively while honoring ctx cancellation and deadline.
func (c *Client) Exec(ctx context.Context, target remote.Target, cmd string) (remote.CommandResult, error) {
	var stdout, stderr bytes.Buffer
	var code int
	err := c.withSession(ctx, target, sessionOwnedIO, func(session *gossh.Session, _ *pooledConn) error {
		session.Stdout, session.Stderr = &stdout, &stderr
		var err error
		code, err = commandExitStatus(session.Run(cmd))
		return err
	})
	if err != nil {
		return remote.CommandResult{}, err
	}
	return remote.CommandResult{Stdout: stdout.String(), Stderr: stderr.String(), ExitCode: code}, nil
}

// Only callbacks with session-owned I/O may outlive a canceled call.
type sessionIOOwnership bool

const (
	callerOwnedIO  sessionIOOwnership = false
	sessionOwnedIO sessionIOOwnership = true
)

func (c *Client) withSession(ctx context.Context, target remote.Target, ownership sessionIOOwnership, run func(*gossh.Session, *pooledConn) error) error {
	if ctx == nil {
		ctx = context.Background()
	}

	addr, err := targetAddress(target)
	if err != nil {
		return err
	}

	if ctxErr := ctx.Err(); ctxErr != nil {
		if errors.Is(ctxErr, context.DeadlineExceeded) {
			return &remote.TimeoutError{
				Message: "ssh operation timed out",
				Err:     ctxErr,
			}
		}
		return ctxErr
	}

	key := poolSlotKey(target)
	expectedFP := strings.TrimSpace(target.HostKeyFingerprint)
	wantSpec := buildConnSpec(target, expectedFP)

	currentPC, reused, dialGen := c.tryAcquirePooled(key, expectedFP, wantSpec)
	if currentPC == nil {
		currentPC, err = c.dialAndPool(ctx, target, addr, key, dialGen)
		if err != nil {
			return err
		}
	}
	defer func() {
		c.releaseConn(currentPC)
	}()

	session, err := c.openSession(ctx, key, currentPC)
	if err != nil && reused && ctx.Err() == nil {
		// Reused pooled connection became stale; evict it and retry once on a fresh dial.
		c.evictAndClose(key, currentPC)
		c.releaseConn(currentPC)
		currentPC = nil

		freshPC, dialErr := c.dialAndPool(ctx, target, addr, key, dialGen)
		if dialErr != nil {
			return dialErr
		}
		currentPC = freshPC
		session, err = c.openSession(ctx, key, currentPC)
	}
	if err != nil {
		if isTimeoutError(ctx, err) {
			return &remote.TimeoutError{
				Message: "ssh session setup timed out",
				Err:     err,
			}
		}
		if errors.Is(ctx.Err(), context.Canceled) {
			return ctx.Err()
		}
		c.evictAndClose(key, currentPC)
		return &remote.ConnectError{
			Message: "failed to open ssh session",
			Err:     err,
		}
	}
	return c.runSession(ctx, key, currentPC, session, ownership, run)
}

func poolSlotKey(target remote.Target) string {
	if id := strings.TrimSpace(target.ServerID); id != "" {
		return id
	}
	return net.JoinHostPort(strings.TrimSpace(target.Host), strconv.Itoa(target.Port))
}

func buildConnSpec(target remote.Target, verifiedFingerprint string) connSpec {
	return connSpec{
		host:                strings.TrimSpace(target.Host),
		port:                target.Port,
		username:            target.Username,
		authType:            target.AuthType,
		secretHash:          sha256.Sum256([]byte(target.Secret)),
		passphraseHash:      sha256.Sum256([]byte(target.Passphrase)),
		verifiedFingerprint: strings.TrimSpace(verifiedFingerprint),
	}
}

func (c *Client) tryAcquirePooled(key, expectedFP string, wantSpec connSpec) (*pooledConn, bool, uint64) {
	var toClose *pooledConn

	c.mu.Lock()
	gen := c.invalidateGen
	existing := c.pool[key]
	if expectedFP != "" && !c.closed && existing != nil && !existing.closed && existing.spec == wantSpec {
		existing.inFlight++
		existing.lastUsed = time.Now()
		c.mu.Unlock()
		return existing, true, gen
	}
	// First-trust mode (empty expectedFP) or changed connection spec must evict
	// any stale entry and never bypass OnHostKeyLearned / fresh verification.
	if existing != nil {
		delete(c.pool, key)
		existing.closed = true
		toClose = existing
	}
	c.mu.Unlock()

	if toClose != nil {
		toClose.closeClient()
	}
	return nil, false, gen
}

func (c *Client) dialAndPool(ctx context.Context, target remote.Target, addr, key string, dialGen uint64) (*pooledConn, error) {
	authMethods, err := buildAuthMethods(target)
	if err != nil {
		return nil, err
	}

	sshClient, observedFP, err := dialSSH(ctx, target, addr, authMethods)
	if err != nil {
		return nil, err
	}

	spec := buildConnSpec(target, observedFP)
	return c.storeDialedConn(key, spec, sshClient, dialGen), nil
}

func (c *Client) storeDialedConn(key string, spec connSpec, sshClient *gossh.Client, dialGen uint64) *pooledConn {
	pc := &pooledConn{
		spec:      spec,
		sshClient: sshClient,
		done:      make(chan struct{}),
		inFlight:  1,
		lastUsed:  time.Now(),
	}
	go func() {
		_ = sshClient.Wait()
		close(pc.done)
	}()

	var toClose *pooledConn
	c.mu.Lock()
	if c.closed || c.invalidateGen != dialGen {
		pc.closed = true
	} else {
		if c.pool == nil {
			c.pool = make(map[string]*pooledConn)
		}
		if existing, ok := c.pool[key]; ok && !existing.closed {
			if existing.spec == spec {
				// Another concurrent dial already populated the slot with the same spec;
				// keep this connection ephemeral for the current Exec without disrupting existing.
				pc.closed = true
			} else {
				existing.closed = true
				c.pool[key] = pc
				toClose = existing
			}
		} else {
			c.pool[key] = pc
		}
	}
	c.mu.Unlock()

	if toClose != nil {
		toClose.closeClient()
	}
	return pc
}

func (c *Client) releaseConn(pc *pooledConn) {
	if pc == nil {
		return
	}
	var shouldClose bool
	c.mu.Lock()
	if pc.inFlight > 0 {
		pc.inFlight--
	}
	pc.lastUsed = time.Now()
	if pc.closed && pc.inFlight == 0 {
		shouldClose = true
	}
	c.mu.Unlock()

	if shouldClose {
		pc.closeClient()
	}
}

func (c *Client) evictAndClose(key string, target *pooledConn) {
	if target == nil {
		return
	}
	c.mu.Lock()
	if cur, ok := c.pool[key]; ok && cur == target {
		delete(c.pool, key)
	}
	target.closed = true
	c.mu.Unlock()

	target.closeClient()
}

func (c *Client) reapLoop() {
	defer close(c.reapDone)

	ticker := time.NewTicker(c.reapInterval)
	defer ticker.Stop()

	for {
		select {
		case <-c.stopCh:
			return
		case <-ticker.C:
			c.reapIdle(time.Now())
		}
	}
}

func (c *Client) reapIdle(now time.Time) {
	var expired []*pooledConn

	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		return
	}
	for k, pc := range c.pool {
		if pc.inFlight == 0 && now.Sub(pc.lastUsed) >= c.idleTTL {
			pc.closed = true
			expired = append(expired, pc)
			delete(c.pool, k)
		}
	}
	c.mu.Unlock()

	for _, pc := range expired {
		pc.closeClient()
	}
}

func dialSSH(ctx context.Context, target remote.Target, addr string, authMethods []gossh.AuthMethod) (*gossh.Client, string, error) {
	conn, err := dialTCP(ctx, addr)
	if err != nil {
		return nil, "", err
	}

	stopWatch := watchContextClose(ctx, conn)

	expectedFP := strings.TrimSpace(target.HostKeyFingerprint)
	var (
		cbMu       sync.Mutex
		mismatch   *remote.HostKeyMismatchError
		learnedErr error
		observedFP string
	)

	sshCfg := &gossh.ClientConfig{
		User: target.Username,
		Auth: authMethods,
		HostKeyCallback: func(_ string, _ net.Addr, key gossh.PublicKey) error {
			fp := gossh.FingerprintSHA256(key)
			if expectedFP == "" {
				if target.OnHostKeyLearned != nil {
					if err := target.OnHostKeyLearned(ctx, fp); err != nil {
						cbMu.Lock()
						learnedErr = err
						cbMu.Unlock()
						return err
					}
				}
				cbMu.Lock()
				observedFP = fp
				cbMu.Unlock()
				return nil
			}
			if fp != expectedFP {
				mErr := &remote.HostKeyMismatchError{
					ExpectedFingerprint: expectedFP,
					ObservedFingerprint: fp,
				}
				cbMu.Lock()
				mismatch = mErr
				cbMu.Unlock()
				return mErr
			}
			cbMu.Lock()
			observedFP = fp
			cbMu.Unlock()
			return nil
		},
	}

	sshConn, chans, reqs, err := gossh.NewClientConn(conn, addr, sshCfg)
	// Detach the per-call context watcher immediately after handshake completes so
	// subsequent cancellation of this request's ctx cannot kill the shared connection.
	stopWatch()

	if err != nil {
		_ = conn.Close()

		cbMu.Lock()
		mErr := mismatch
		lErr := learnedErr
		cbMu.Unlock()

		if mErr != nil {
			return nil, "", mErr
		}
		if lErr != nil {
			return nil, "", lErr
		}
		if isTimeoutError(ctx, err) {
			return nil, "", &remote.TimeoutError{
				Message: "ssh handshake timed out",
				Err:     err,
			}
		}
		if errors.Is(ctx.Err(), context.Canceled) {
			return nil, "", ctx.Err()
		}
		if isAuthFailure(err) {
			return nil, "", &remote.AuthError{
				Message: "ssh authentication failed",
			}
		}
		return nil, "", &remote.ConnectError{
			Message: fmt.Sprintf("ssh handshake failed for %s", addr),
			Err:     err,
		}
	}

	sshClient := gossh.NewClient(sshConn, chans, reqs)

	// If ctx was canceled or expired right around handshake completion, watchContextClose
	// may have closed or set a deadline on conn; close and never pool it.
	if ctxErr := ctx.Err(); ctxErr != nil {
		_ = sshClient.Close()
		if errors.Is(ctxErr, context.DeadlineExceeded) {
			return nil, "", &remote.TimeoutError{
				Message: "ssh handshake timed out",
				Err:     ctxErr,
			}
		}
		return nil, "", ctxErr
	}

	cbMu.Lock()
	fp := observedFP
	cbMu.Unlock()
	if fp == "" {
		_ = sshClient.Close()
		return nil, "", &remote.ConnectError{
			Message: fmt.Sprintf("ssh handshake for %s completed without host key verification", addr),
		}
	}

	// Validate the actual account on this transport before any user command
	// or SFTP subsystem is opened. Bound the verification by the dial context.
	stopVerify := watchContextClose(ctx, conn)
	session, verifyErr := sshClient.NewSession()
	var uid []byte
	if verifyErr == nil {
		uid, verifyErr = session.Output("LC_ALL=C id -u")
		_ = session.Close()
	}
	stopVerify()
	if verifyErr != nil || strings.TrimSpace(string(uid)) != "0" {
		_ = sshClient.Close()
		if ctx.Err() != nil {
			if errors.Is(ctx.Err(), context.DeadlineExceeded) {
				return nil, "", &remote.TimeoutError{Message: "ssh identity check timed out", Err: ctx.Err()}
			}
			return nil, "", ctx.Err()
		}
		return nil, "", remote.RootRequired()
	}
	return sshClient, fp, nil
}

type sessionOpenResult struct {
	session *gossh.Session
	err     error
}

func (c *Client) openSession(ctx context.Context, key string, pc *pooledConn) (*gossh.Session, error) {
	if ctxErr := ctx.Err(); ctxErr != nil {
		return nil, ctxErr
	}

	resCh := make(chan sessionOpenResult, 1)
	go func() {
		s, err := pc.sshClient.NewSession()
		resCh <- sessionOpenResult{session: s, err: err}
	}()

	select {
	case res := <-resCh:
		return res.session, res.err
	case <-ctx.Done():
		c.finishCanceledSession(key, pc, sessionOwnedIO, func() {
			if res := <-resCh; res.session != nil {
				_ = res.session.Close()
			}
		})
		return nil, ctx.Err()
	}
}

// Give the SSH channel time to close before evicting a stalled transport.
// Keep a pool reference through asynchronous cleanup, including late NewSession results.
func (c *Client) finishCanceledSession(key string, pc *pooledConn, ownership sessionIOOwnership, cleanup func()) {
	finish := func() {
		grace := time.AfterFunc(sessionCloseGraceTimeout, func() { c.evictAndClose(key, pc) })
		defer grace.Stop()
		cleanup()
	}
	if ownership == callerOwnedIO {
		finish()
		return
	}

	c.mu.Lock()
	pc.inFlight++
	c.mu.Unlock()
	go func() {
		defer c.releaseConn(pc)
		finish()
	}()
}

func (c *Client) runSession(ctx context.Context, key string, pc *pooledConn, session *gossh.Session, ownership sessionIOOwnership, run func(*gossh.Session, *pooledConn) error) error {
	if ctxErr := ctx.Err(); ctxErr != nil {
		c.finishCanceledSession(key, pc, sessionOwnedIO, func() { _ = session.Close() })
		if errors.Is(ctxErr, context.DeadlineExceeded) {
			return &remote.TimeoutError{
				Message: "ssh command timed out",
				Err:     ctxErr,
			}
		}
		return ctxErr
	}

	runErrCh := make(chan error, 1)
	go func() {
		err := run(session, pc)
		_ = session.Close()
		runErrCh <- err
	}()

	select {
	case err := <-runErrCh:
		if err == nil {
			return nil
		}
		if isTimeoutErr(err) {
			return &remote.TimeoutError{Message: "ssh session timed out", Err: err}
		}
		var connErr *remote.ConnectError
		if errors.As(err, &connErr) {
			c.evictAndClose(key, pc)
		}
		return err
	case <-ctx.Done():
		c.finishCanceledSession(key, pc, ownership, func() {
			_ = session.Close()
			<-runErrCh
		})
		ctxErr := ctx.Err()
		if errors.Is(ctxErr, context.DeadlineExceeded) {
			return &remote.TimeoutError{Message: "ssh session timed out", Err: ctxErr}
		}
		return ctxErr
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

	user := "root"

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
	if err := remote.RequireRootSSH(target); err != nil {
		return "", err
	}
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

func isTimeoutErr(err error) bool {
	if errors.Is(err, context.DeadlineExceeded) {
		return true
	}
	var netErr net.Error
	return errors.As(err, &netErr) && netErr.Timeout()
}

func isTimeoutError(ctx context.Context, err error) bool {
	if errors.Is(ctx.Err(), context.DeadlineExceeded) {
		return true
	}
	return isTimeoutErr(err)
}

func isAuthFailure(err error) bool {
	if err == nil {
		return false
	}
	msg := err.Error()
	return strings.Contains(msg, "unable to authenticate") || strings.Contains(msg, "no supported methods remain")
}
