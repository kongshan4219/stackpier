package ssh_test

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"net"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/kongshan4219/stackpier/internal/remote"
	remotessh "github.com/kongshan4219/stackpier/internal/remote/ssh"
	gossh "golang.org/x/crypto/ssh"
)

type execResponse struct {
	stdout     string
	stderr     string
	exitCode   uint32
	delay      time.Duration
	beforeExit func()
}

type blackholeConn struct {
	net.Conn
	blocked   atomic.Bool
	closeOnce sync.Once
	closeCh   chan struct{}
}

func newBlackholeConn(c net.Conn) *blackholeConn {
	return &blackholeConn{
		Conn:    c,
		closeCh: make(chan struct{}),
	}
}

func (b *blackholeConn) enableBlackhole() {
	b.blocked.Store(true)
}

func (b *blackholeConn) Read(p []byte) (int, error) {
	if b.blocked.Load() {
		<-b.closeCh
		return 0, net.ErrClosed
	}
	n, err := b.Conn.Read(p)
	if b.blocked.Load() {
		<-b.closeCh
		return 0, net.ErrClosed
	}
	return n, err
}

func (b *blackholeConn) Write(p []byte) (int, error) {
	if b.blocked.Load() {
		<-b.closeCh
		return 0, net.ErrClosed
	}
	return b.Conn.Write(p)
}

func (b *blackholeConn) Close() error {
	b.closeOnce.Do(func() {
		close(b.closeCh)
	})
	return b.Conn.Close()
}

type testSSHServer struct {
	t        *testing.T
	listener net.Listener
	host     string
	port     int

	mu              sync.Mutex
	hostSigner      gossh.Signer
	password        string
	username        string
	authorizedPub   gossh.PublicKey
	handshakeDelay  time.Duration
	handshakeHook   func(stop <-chan struct{})
	execHandler     func(cmd string) execResponse
	identityUID     string
	sftpHandler     func(gossh.Channel)
	subsystemHook   func(name string, req *gossh.Request, ch gossh.Channel) bool
	sessionOpenHook func(stop <-chan struct{})
	activeConns     map[*blackholeConn]struct{}
	closed          bool

	acceptCount      atomic.Int64
	sessionOpenCount atomic.Int64
	execCount        atomic.Int64
	wg               sync.WaitGroup
}

func generateTestSigner(t *testing.T) (gossh.Signer, ed25519.PrivateKey) {
	t.Helper()
	_, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatalf("generate ed25519 key: %v", err)
	}
	signer, err := gossh.NewSignerFromKey(priv)
	if err != nil {
		t.Fatalf("create ssh signer: %v", err)
	}
	return signer, priv
}

func startTestSSHServer(t *testing.T, username, password string, authorizedPub gossh.PublicKey) *testSSHServer {
	t.Helper()

	signer, _ := generateTestSigner(t)
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen tcp: %v", err)
	}

	host, portStr, err := net.SplitHostPort(ln.Addr().String())
	if err != nil {
		_ = ln.Close()
		t.Fatalf("split host port: %v", err)
	}
	port, err := strconv.Atoi(portStr)
	if err != nil {
		_ = ln.Close()
		t.Fatalf("parse port: %v", err)
	}

	srv := &testSSHServer{
		t:             t,
		listener:      ln,
		host:          host,
		port:          port,
		hostSigner:    signer,
		username:      username,
		identityUID:   "0",
		password:      password,
		authorizedPub: authorizedPub,
		activeConns:   make(map[*blackholeConn]struct{}),
		execHandler: func(cmd string) execResponse {
			if cmd == "echo hello" {
				return execResponse{stdout: "hello\n", exitCode: 0}
			}
			return execResponse{stdout: "ok:" + cmd + "\n", exitCode: 0}
		},
	}

	srv.wg.Add(1)
	go srv.acceptLoop()

	t.Cleanup(func() {
		srv.mu.Lock()
		srv.closed = true
		srv.mu.Unlock()
		_ = ln.Close()
		srv.CloseAllConns()
		srv.wg.Wait()
	})

	return srv
}

func (s *testSSHServer) AcceptCount() int64 {
	return s.acceptCount.Load()
}

func (s *testSSHServer) SessionOpenCount() int64 {
	return s.sessionOpenCount.Load()
}

func (s *testSSHServer) ActiveConnCount() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.activeConns)
}

func (s *testSSHServer) CloseAllConns() {
	s.mu.Lock()
	conns := make([]*blackholeConn, 0, len(s.activeConns))
	for conn := range s.activeConns {
		conns = append(conns, conn)
	}
	s.mu.Unlock()

	for _, conn := range conns {
		_ = conn.Close()
	}
}

func (s *testSSHServer) BlackholeActiveConns() {
	s.mu.Lock()
	conns := make([]*blackholeConn, 0, len(s.activeConns))
	for conn := range s.activeConns {
		conns = append(conns, conn)
	}
	s.mu.Unlock()

	for _, conn := range conns {
		conn.enableBlackhole()
	}
}

func (s *testSSHServer) setSessionOpenHook(fn func(stop <-chan struct{})) {
	s.mu.Lock()
	s.sessionOpenHook = fn
	s.mu.Unlock()
}

func (s *testSSHServer) fingerprint() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return gossh.FingerprintSHA256(s.hostSigner.PublicKey())
}

func (s *testSSHServer) rotateHostKey() string {
	signer, _ := generateTestSigner(s.t)
	s.mu.Lock()
	s.hostSigner = signer
	fp := gossh.FingerprintSHA256(signer.PublicKey())
	s.mu.Unlock()
	s.CloseAllConns()
	return fp
}

func (s *testSSHServer) setHandshakeDelay(d time.Duration) {
	s.mu.Lock()
	s.handshakeDelay = d
	s.mu.Unlock()
}

func (s *testSSHServer) setHandshakeHook(fn func(stop <-chan struct{})) {
	s.mu.Lock()
	s.handshakeHook = fn
	s.mu.Unlock()
}

func (s *testSSHServer) setExecHandler(fn func(cmd string) execResponse) {
	s.mu.Lock()
	s.execHandler = fn
	s.mu.Unlock()
}

func (s *testSSHServer) acceptLoop() {
	defer s.wg.Done()
	for {
		conn, err := s.listener.Accept()
		if err != nil {
			return
		}
		bc := newBlackholeConn(conn)
		s.mu.Lock()
		if s.closed {
			s.mu.Unlock()
			_ = bc.Close()
			return
		}
		s.activeConns[bc] = struct{}{}
		s.mu.Unlock()

		s.acceptCount.Add(1)
		s.wg.Add(1)
		go s.handleConn(bc)
	}
}

func (s *testSSHServer) handleConn(conn *blackholeConn) {
	defer s.wg.Done()
	defer func() {
		s.mu.Lock()
		delete(s.activeConns, conn)
		s.mu.Unlock()
		_ = conn.Close()
	}()

	s.mu.Lock()
	delay := s.handshakeDelay
	handshakeHook := s.handshakeHook
	hostSigner := s.hostSigner
	wantUser := s.username
	wantPass := s.password
	wantPub := s.authorizedPub
	s.mu.Unlock()

	if handshakeHook != nil {
		handshakeHook(conn.closeCh)
	}
	if delay > 0 {
		timer := time.NewTimer(delay)
		defer timer.Stop()
		// Poll conn close by waiting up to delay; if client closes early we still finish cleanly.
		<-timer.C
	}

	cfg := &gossh.ServerConfig{
		PasswordCallback: func(c gossh.ConnMetadata, pass []byte) (*gossh.Permissions, error) {
			if wantPass != "" && c.User() == wantUser && string(pass) == wantPass {
				return &gossh.Permissions{}, nil
			}
			return nil, errors.New("invalid credentials")
		},
		PublicKeyCallback: func(c gossh.ConnMetadata, key gossh.PublicKey) (*gossh.Permissions, error) {
			if wantPub != nil && c.User() == wantUser && bytes.Equal(key.Marshal(), wantPub.Marshal()) {
				return &gossh.Permissions{}, nil
			}
			return nil, errors.New("unauthorized public key")
		},
	}
	cfg.AddHostKey(hostSigner)

	sshConn, chans, reqs, err := gossh.NewServerConn(conn, cfg)
	if err != nil {
		return
	}
	defer func() {
		_ = sshConn.Close()
	}()

	go gossh.DiscardRequests(reqs)

	identitySession := true
	for newChannel := range chans {
		if newChannel.ChannelType() != "session" {
			_ = newChannel.Reject(gossh.UnknownChannelType, "unknown channel type")
			continue
		}
		verify := identitySession
		identitySession = false
		if !verify {
			s.sessionOpenCount.Add(1)
		}

		s.mu.Lock()
		openHook := s.sessionOpenHook
		s.mu.Unlock()

		s.wg.Add(1)
		go func(nc gossh.NewChannel) {
			defer s.wg.Done()
			if openHook != nil && !verify {
				openHook(conn.closeCh)
			}
			ch, chReqs, err := nc.Accept()
			if err != nil {
				return
			}
			if verify {
				defer ch.Close()
				req := <-chReqs
				var p struct{ Command string }
				if req == nil || req.Type != "exec" || gossh.Unmarshal(req.Payload, &p) != nil || p.Command != "LC_ALL=C id -u" {
					return
				}
				_ = req.Reply(true, nil)
				s.mu.Lock()
				uid := s.identityUID
				s.mu.Unlock()
				_, _ = io.WriteString(ch, uid+"\n")
				_, _ = ch.SendRequest("exit-status", false, gossh.Marshal(struct{ Status uint32 }{0}))
				return
			}
			s.handleSession(ch, chReqs)
		}(newChannel)
	}
}

func (s *testSSHServer) handleSession(ch gossh.Channel, reqs <-chan *gossh.Request) {
	defer func() {
		_ = ch.Close()
	}()

	for req := range reqs {
		if req.Type == "subsystem" {
			var payload struct{ Name string }
			s.mu.Lock()
			handler := s.sftpHandler
			subHook := s.subsystemHook
			s.mu.Unlock()
			if gossh.Unmarshal(req.Payload, &payload) == nil {
				if subHook != nil && subHook(payload.Name, req, ch) {
					return
				}
				if payload.Name == "sftp" && handler != nil {
					_ = req.Reply(true, nil)
					handler(ch)
					return
				}
			}
		}
		if req.Type != "exec" {
			if req.WantReply {
				_ = req.Reply(false, nil)
			}
			continue
		}

		var payload struct {
			Command string
		}
		if err := gossh.Unmarshal(req.Payload, &payload); err != nil {
			if req.WantReply {
				_ = req.Reply(false, nil)
			}
			return
		}

		s.execCount.Add(1)
		if req.WantReply {
			_ = req.Reply(true, nil)
		}

		s.mu.Lock()
		handler := s.execHandler
		s.mu.Unlock()

		resp := handler(payload.Command)
		if resp.delay > 0 {
			time.Sleep(resp.delay)
		}
		if resp.stdout != "" {
			_, _ = io.WriteString(ch, resp.stdout)
		}
		if resp.stderr != "" {
			_, _ = io.WriteString(ch.Stderr(), resp.stderr)
		}

		if resp.beforeExit != nil {
			resp.beforeExit()
		}
		exitPayload := gossh.Marshal(struct{ Status uint32 }{Status: resp.exitCode})
		_, _ = ch.SendRequest("exit-status", false, exitPayload)
		return
	}
}

func TestClient_FirstConnectLearnsHostKeyAndSubsequentVerifies(t *testing.T) {
	t.Parallel()

	srv := startTestSSHServer(t, "root", "s3cr3t-password", nil)
	oldFP := srv.fingerprint()

	client := remotessh.NewClient()
	t.Cleanup(func() { _ = client.Close() })
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	var learnedFP string
	learnedCalls := 0
	target := remote.Target{
		ServerID: "srv-1",
		Host:     srv.host,
		Port:     srv.port,
		Username: "root",
		AuthType: remote.AuthTypePassword,
		Secret:   "s3cr3t-password",
		OnHostKeyLearned: func(_ context.Context, fp string) error {
			learnedCalls++
			learnedFP = fp
			return nil
		},
	}

	// 1. First connection with empty HostKeyFingerprint automatically trusts and learns fingerprint.
	res, err := client.Exec(ctx, target, "echo hello")
	if err != nil {
		t.Fatalf("first Exec failed: %v", err)
	}
	if res.Stdout != "hello\n" || res.ExitCode != 0 {
		t.Fatalf("first Exec result = %+v, want stdout=%q exitCode=0", res, "hello\n")
	}
	if learnedCalls != 1 {
		t.Fatalf("OnHostKeyLearned calls = %d, want 1", learnedCalls)
	}
	if !strings.HasPrefix(learnedFP, "SHA256:") || learnedFP != oldFP {
		t.Fatalf("learned fingerprint = %q, want %q", learnedFP, oldFP)
	}

	// 2. Second connection carrying learned fingerprint succeeds without re-invoking OnHostKeyLearned.
	target.HostKeyFingerprint = learnedFP
	res, err = client.Exec(ctx, target, "echo hello")
	if err != nil {
		t.Fatalf("second Exec failed: %v", err)
	}
	if res.Stdout != "hello\n" || res.ExitCode != 0 {
		t.Fatalf("second Exec result = %+v, want stdout=%q exitCode=0", res, "hello\n")
	}
	if learnedCalls != 1 {
		t.Fatalf("OnHostKeyLearned should not be called when fingerprint already known, got %d", learnedCalls)
	}

	// 3. Server rotates host key -> old fingerprint must fail with *remote.HostKeyMismatchError and execute nothing.
	newFP := srv.rotateHostKey()
	if newFP == oldFP {
		t.Fatal("rotated host key fingerprint unexpectedly matched old fingerprint")
	}
	execBefore := srv.execCount.Load()

	_, err = client.Exec(ctx, target, "echo hello")
	if err == nil {
		t.Fatal("Exec after host key rotation = nil, want HostKeyMismatchError")
	}
	var mismatchErr *remote.HostKeyMismatchError
	if !errors.As(err, &mismatchErr) {
		t.Fatalf("Exec error = %T (%v), want *remote.HostKeyMismatchError", err, err)
	}
	if mismatchErr.ExpectedFingerprint != oldFP {
		t.Fatalf("ExpectedFingerprint = %q, want %q", mismatchErr.ExpectedFingerprint, oldFP)
	}
	if mismatchErr.ObservedFingerprint != newFP {
		t.Fatalf("ObservedFingerprint = %q, want %q", mismatchErr.ObservedFingerprint, newFP)
	}
	if got := srv.execCount.Load(); got != execBefore {
		t.Fatalf("server execCount = %d after mismatch, want unchanged %d", got, execBefore)
	}
}

func TestClient_FirstConnectAbortsWhenCallbackFails(t *testing.T) {
	t.Parallel()

	srv := startTestSSHServer(t, "root", "s3cr3t-password", nil)
	client := remotessh.NewClient()
	t.Cleanup(func() { _ = client.Close() })
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	persistErr := errors.New("sqlite write failed")
	target := remote.Target{
		ServerID: "srv-ar02",
		Host:     srv.host,
		Port:     srv.port,
		Username: "root",
		AuthType: remote.AuthTypePassword,
		Secret:   "s3cr3t-password",
		OnHostKeyLearned: func(_ context.Context, _ string) error {
			return persistErr
		},
	}

	_, err := client.Exec(ctx, target, "echo hello")
	if err == nil {
		t.Fatal("Exec with failing OnHostKeyLearned = nil, want error")
	}
	if !errors.Is(err, persistErr) {
		t.Fatalf("Exec error = %v, want wrapping %v", err, persistErr)
	}
	if got := srv.SessionOpenCount(); got != 0 {
		t.Fatalf("server received %d session open requests after callback failure, want 0", got)
	}
	if got := srv.execCount.Load(); got != 0 {
		t.Fatalf("server execCount = %d, want 0 (AR-02: must abort handshake without executing any command)", got)
	}
}

func TestClient_PrivateKeyWithPassphraseAuthAndNoSecretLeak(t *testing.T) {
	t.Parallel()

	clientSigner, clientPriv := generateTestSigner(t)
	const (
		goodPassphrase  = "super-secret-passphrase-9918"
		wrongPassphrase = "wrong-secret-passphrase-4421"
		wrongPassword   = "wrong-secret-password-7733"
	)

	encBlock, err := gossh.MarshalPrivateKeyWithPassphrase(clientPriv, "test key", []byte(goodPassphrase))
	if err != nil {
		t.Fatalf("MarshalPrivateKeyWithPassphrase: %v", err)
	}
	encPEM := string(pem.EncodeToMemory(encBlock))

	plainBlock, err := gossh.MarshalPrivateKey(clientPriv, "plain key")
	if err != nil {
		t.Fatalf("MarshalPrivateKey: %v", err)
	}
	plainPEM := string(pem.EncodeToMemory(plainBlock))

	srv := startTestSSHServer(t, "root", "real-password", clientSigner.PublicKey())
	fp := srv.fingerprint()
	client := remotessh.NewClient()
	t.Cleanup(func() { _ = client.Close() })
	// Give each authentication attempt its own deadline so key decryption
	// cannot consume the time available to later attempts.
	exec := func(target remote.Target) (remote.CommandResult, error) {
		ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
		defer cancel()
		return client.Exec(ctx, target, "echo hello")
	}

	// 1. Encrypted private key with correct passphrase succeeds.
	res, err := exec(remote.Target{
		Host:               srv.host,
		Port:               srv.port,
		Username:           "root",
		AuthType:           remote.AuthTypePrivateKey,
		Secret:             encPEM,
		Passphrase:         goodPassphrase,
		HostKeyFingerprint: fp,
	})
	if err != nil {
		t.Fatalf("Exec with encrypted private key failed: %v", err)
	}
	if res.Stdout != "hello\n" || res.ExitCode != 0 {
		t.Fatalf("Exec result = %+v, want stdout=%q exitCode=0", res, "hello\n")
	}

	// 2. Unencrypted private key without passphrase succeeds.
	res, err = exec(remote.Target{
		Host:               srv.host,
		Port:               srv.port,
		Username:           "root",
		AuthType:           remote.AuthTypePrivateKey,
		Secret:             plainPEM,
		HostKeyFingerprint: fp,
	})
	if err != nil {
		t.Fatalf("Exec with unencrypted private key failed: %v", err)
	}
	if res.Stdout != "hello\n" || res.ExitCode != 0 {
		t.Fatalf("Exec result = %+v, want stdout=%q exitCode=0", res, "hello\n")
	}

	// 3. Encrypted private key with wrong passphrase returns *remote.AuthError without leaking PEM or passphrase.
	_, err = exec(remote.Target{
		Host:               srv.host,
		Port:               srv.port,
		Username:           "root",
		AuthType:           remote.AuthTypePrivateKey,
		Secret:             encPEM,
		Passphrase:         wrongPassphrase,
		HostKeyFingerprint: fp,
	})
	var authErr *remote.AuthError
	if !errors.As(err, &authErr) {
		t.Fatalf("wrong passphrase error = %T (%v), want *remote.AuthError", err, err)
	}
	assertNoCredentialLeak(t, err.Error(), encPEM, goodPassphrase, wrongPassphrase, "OPENSSH PRIVATE KEY")

	// 4. Encrypted private key with missing passphrase returns *remote.AuthError without leaking PEM.
	_, err = exec(remote.Target{
		Host:               srv.host,
		Port:               srv.port,
		Username:           "root",
		AuthType:           remote.AuthTypePrivateKey,
		Secret:             encPEM,
		HostKeyFingerprint: fp,
	})
	if !errors.As(err, &authErr) {
		t.Fatalf("missing passphrase error = %T (%v), want *remote.AuthError", err, err)
	}
	assertNoCredentialLeak(t, err.Error(), encPEM, goodPassphrase, "OPENSSH PRIVATE KEY")

	// 5. Wrong password returns *remote.AuthError without leaking password.
	_, err = exec(remote.Target{
		Host:               srv.host,
		Port:               srv.port,
		Username:           "root",
		AuthType:           remote.AuthTypePassword,
		Secret:             wrongPassword,
		HostKeyFingerprint: fp,
	})
	if !errors.As(err, &authErr) {
		t.Fatalf("wrong password error = %T (%v), want *remote.AuthError", err, err)
	}
	assertNoCredentialLeak(t, err.Error(), wrongPassword, "real-password")
}

func TestClient_FetchHostKeyReadsCurrentFingerprint(t *testing.T) {
	t.Parallel()

	srv := startTestSSHServer(t, "root", "s3cr3t-password", nil)
	oldFP := srv.fingerprint()
	newFP := srv.rotateHostKey()
	if newFP == oldFP {
		t.Fatal("rotated host key unexpectedly equal to old key")
	}

	client := remotessh.NewClient()
	t.Cleanup(func() { _ = client.Close() })
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	gotFP, err := client.FetchHostKey(ctx, remote.Target{
		Host:               srv.host,
		Port:               srv.port,
		Username:           "root",
		AuthType:           remote.AuthTypePassword,
		Secret:             "s3cr3t-password",
		HostKeyFingerprint: oldFP, // stale fingerprint must not block explicit FetchHostKey
	})
	if err != nil {
		t.Fatalf("FetchHostKey failed: %v", err)
	}
	if gotFP != newFP {
		t.Fatalf("FetchHostKey = %q, want %q", gotFP, newFP)
	}
	if got := srv.execCount.Load(); got != 0 {
		t.Fatalf("server execCount = %d after FetchHostKey, want 0", got)
	}
}

func TestClient_ContextTimeout(t *testing.T) {
	t.Parallel()

	t.Run("handshake timeout on Exec", func(t *testing.T) {
		t.Parallel()
		srv := startTestSSHServer(t, "root", "pass", nil)
		srv.setHandshakeDelay(500 * time.Millisecond)

		client := remotessh.NewClient()
		t.Cleanup(func() { _ = client.Close() })
		ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
		defer cancel()

		start := time.Now()
		_, err := client.Exec(ctx, remote.Target{
			Host:               srv.host,
			Port:               srv.port,
			Username:           "root",
			AuthType:           remote.AuthTypePassword,
			Secret:             "pass",
			HostKeyFingerprint: srv.fingerprint(),
		}, "echo hello")
		elapsed := time.Since(start)
		var timeoutErr *remote.TimeoutError
		if !errors.As(err, &timeoutErr) {
			t.Fatalf("Exec handshake timeout error = %T (%v), want *remote.TimeoutError", err, err)
		}
		if elapsed >= 400*time.Millisecond {
			t.Fatalf("Exec handshake timeout took %v, expected early abort near 100ms", elapsed)
		}
	})

	t.Run("command execution timeout on Exec", func(t *testing.T) {
		t.Parallel()
		srv := startTestSSHServer(t, "root", "pass", nil)
		srv.setExecHandler(func(_ string) execResponse {
			return execResponse{
				stdout:   "late",
				exitCode: 0,
				delay:    500 * time.Millisecond,
			}
		})

		client := remotessh.NewClient()
		t.Cleanup(func() { _ = client.Close() })
		ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
		defer cancel()

		start := time.Now()
		_, err := client.Exec(ctx, remote.Target{
			Host:               srv.host,
			Port:               srv.port,
			Username:           "root",
			AuthType:           remote.AuthTypePassword,
			Secret:             "pass",
			HostKeyFingerprint: srv.fingerprint(),
		}, "slow-cmd")
		elapsed := time.Since(start)
		var timeoutErr *remote.TimeoutError
		if !errors.As(err, &timeoutErr) {
			t.Fatalf("Exec command timeout error = %T (%v), want *remote.TimeoutError", err, err)
		}
		if elapsed >= 400*time.Millisecond {
			t.Fatalf("Exec command timeout took %v, expected early abort near 100ms", elapsed)
		}
	})

	t.Run("handshake timeout on FetchHostKey", func(t *testing.T) {
		t.Parallel()
		srv := startTestSSHServer(t, "root", "pass", nil)
		srv.setHandshakeDelay(500 * time.Millisecond)

		client := remotessh.NewClient()
		t.Cleanup(func() { _ = client.Close() })
		ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
		defer cancel()

		start := time.Now()
		_, err := client.FetchHostKey(ctx, remote.Target{
			Host:     srv.host,
			Port:     srv.port,
			Username: "root",
		})
		elapsed := time.Since(start)
		var timeoutErr *remote.TimeoutError
		if !errors.As(err, &timeoutErr) {
			t.Fatalf("FetchHostKey timeout error = %T (%v), want *remote.TimeoutError", err, err)
		}
		if elapsed >= 400*time.Millisecond {
			t.Fatalf("FetchHostKey timeout took %v, expected early abort near 100ms", elapsed)
		}
	})
}

func TestClient_NonZeroExitCodeAndStderr(t *testing.T) {
	t.Parallel()

	srv := startTestSSHServer(t, "root", "pass", nil)
	srv.setExecHandler(func(_ string) execResponse {
		return execResponse{
			stdout:   "partial\n",
			stderr:   "boom\n",
			exitCode: 42,
		}
	})

	client := remotessh.NewClient()
	t.Cleanup(func() { _ = client.Close() })
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	res, err := client.Exec(ctx, remote.Target{
		Host:               srv.host,
		Port:               srv.port,
		Username:           "root",
		AuthType:           remote.AuthTypePassword,
		Secret:             "pass",
		HostKeyFingerprint: srv.fingerprint(),
	}, "failing-cmd")
	if err != nil {
		t.Fatalf("Exec with non-zero exit code returned error: %v", err)
	}
	if res.ExitCode != 42 || res.Stdout != "partial\n" || res.Stderr != "boom\n" {
		t.Fatalf("Exec result = %+v, want exitCode=42 stdout=%q stderr=%q", res, "partial\n", "boom\n")
	}
}

func TestClient_ConnectRefusedReturnsConnectError(t *testing.T) {
	t.Parallel()

	// Bind and immediately close a local port so connecting gets connection refused quickly.
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen temp port: %v", err)
	}
	host, portStr, err := net.SplitHostPort(ln.Addr().String())
	if err != nil {
		_ = ln.Close()
		t.Fatalf("split host port: %v", err)
	}
	port, err := strconv.Atoi(portStr)
	if err != nil {
		_ = ln.Close()
		t.Fatalf("atoi port: %v", err)
	}
	_ = ln.Close()

	client := remotessh.NewClient()
	t.Cleanup(func() { _ = client.Close() })
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()

	_, err = client.Exec(ctx, remote.Target{
		Host:     host,
		Port:     port,
		Username: "root",
		AuthType: remote.AuthTypePassword,
		Secret:   "never-leak-password-8899",
	}, "echo hello")
	var connErr *remote.ConnectError
	if !errors.As(err, &connErr) {
		t.Fatalf("connect refused error = %T (%v), want *remote.ConnectError", err, err)
	}
	assertNoCredentialLeak(t, err.Error(), "never-leak-password-8899")
}

func assertNoCredentialLeak(t *testing.T, msg string, secrets ...string) {
	t.Helper()
	for _, secret := range secrets {
		if secret != "" && strings.Contains(msg, secret) {
			t.Fatalf("error message leaked sensitive material %q: %s", fmt.Sprintf("%.24s...", secret), msg)
		}
	}
}

func waitForActiveConns(t *testing.T, srv *testSSHServer, want int, timeout time.Duration) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if srv.ActiveConnCount() == want {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("server ActiveConnCount() = %d, want %d within %v", srv.ActiveConnCount(), want, timeout)
}

func TestClient_ReusesPooledConnectionAcrossExecs(t *testing.T) {
	t.Parallel()

	srv := startTestSSHServer(t, "root", "s3cr3t-password", nil)
	wantFP := srv.fingerprint()

	client := remotessh.NewClient()
	t.Cleanup(func() {
		_ = client.Close()
	})

	var (
		learnedCalls int
		learnedFP    string
	)
	target := remote.Target{
		ServerID: "srv-pool-reuse",
		Host:     srv.host,
		Port:     srv.port,
		Username: "root",
		AuthType: remote.AuthTypePassword,
		Secret:   "s3cr3t-password",
		OnHostKeyLearned: func(_ context.Context, fp string) error {
			learnedCalls++
			learnedFP = fp
			return nil
		},
	}

	// 1. First Exec with empty fingerprint learns host key and populates pool.
	ctx1, cancel1 := context.WithTimeout(context.Background(), 2*time.Second)
	res, err := client.Exec(ctx1, target, "echo hello")
	cancel1()
	if err != nil {
		t.Fatalf("first Exec failed: %v", err)
	}
	if res.Stdout != "hello\n" || res.ExitCode != 0 {
		t.Fatalf("first Exec result = %+v, want stdout=%q exitCode=0", res, "hello\n")
	}
	if learnedCalls != 1 || learnedFP != wantFP {
		t.Fatalf("learned = (calls=%d, fp=%q), want (1, %q)", learnedCalls, learnedFP, wantFP)
	}
	if got := srv.AcceptCount(); got != 1 {
		t.Fatalf("AcceptCount after first Exec = %d, want 1", got)
	}

	// 2. Two subsequent Execs with learned fingerprint and short per-call contexts
	// that are canceled immediately after each call must reuse the same TCP connection.
	target.HostKeyFingerprint = learnedFP
	for i := 0; i < 2; i++ {
		callCtx, cancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
		res, err := client.Exec(callCtx, target, fmt.Sprintf("cmd-%d", i+1))
		cancel()
		if err != nil {
			t.Fatalf("reused Exec #%d failed: %v", i+1, err)
		}
		wantOut := fmt.Sprintf("ok:cmd-%d\n", i+1)
		if res.Stdout != wantOut || res.ExitCode != 0 {
			t.Fatalf("reused Exec #%d result = %+v, want stdout=%q exitCode=0", i+1, res, wantOut)
		}
	}

	if learnedCalls != 1 {
		t.Fatalf("OnHostKeyLearned calls = %d, want 1", learnedCalls)
	}
	if got := srv.AcceptCount(); got != 1 {
		t.Fatalf("AcceptCount after 3 Execs = %d, want 1 (must reuse pooled connection and not kill it on prior cancel)", got)
	}
}

func TestClient_EvictsPoolOnConfigOrFingerprintChange(t *testing.T) {
	t.Parallel()

	const (
		goodPass  = "s3cr3t-password"
		wrongPass = "wrong-secret-password-7733"
	)
	srv := startTestSSHServer(t, "root", goodPass, nil)
	fp1 := srv.fingerprint()

	client := remotessh.NewClient()
	t.Cleanup(func() {
		_ = client.Close()
	})

	baseTarget := remote.Target{
		ServerID:           "srv-pool-evict",
		Host:               srv.host,
		Port:               srv.port,
		Username:           "root",
		AuthType:           remote.AuthTypePassword,
		Secret:             goodPass,
		HostKeyFingerprint: fp1,
	}

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	// Warm pooled connection and verify reuse.
	if _, err := client.Exec(ctx, baseTarget, "echo hello"); err != nil {
		t.Fatalf("initial Exec failed: %v", err)
	}
	if _, err := client.Exec(ctx, baseTarget, "echo hello"); err != nil {
		t.Fatalf("reused Exec failed: %v", err)
	}
	if got := srv.AcceptCount(); got != 1 {
		t.Fatalf("AcceptCount after warm reuse = %d, want 1", got)
	}

	// 1. Change password -> must evict old conn, redial (AcceptCount increments), and fail with *remote.AuthError.
	badPassTarget := baseTarget
	badPassTarget.Secret = wrongPass
	_, err := client.Exec(ctx, badPassTarget, "echo hello")
	var authErr *remote.AuthError
	if !errors.As(err, &authErr) {
		t.Fatalf("Exec with changed password error = %T (%v), want *remote.AuthError", err, err)
	}
	assertNoCredentialLeak(t, err.Error(), goodPass, wrongPass)
	if got := srv.AcceptCount(); got != 2 {
		t.Fatalf("AcceptCount after password change = %d, want 2", got)
	}

	// Re-establish pooled connection with valid config.
	if _, err := client.Exec(ctx, baseTarget, "echo hello"); err != nil {
		t.Fatalf("re-establish Exec after auth failure failed: %v", err)
	}
	if got := srv.AcceptCount(); got != 3 {
		t.Fatalf("AcceptCount after re-establish = %d, want 3", got)
	}

	// 2. Change expected fingerprint -> must evict old conn, redial, and fail with *remote.HostKeyMismatchError.
	wrongFPTarget := baseTarget
	wrongFPTarget.HostKeyFingerprint = "SHA256:0000000000000000000000000000000000000000000"
	_, err = client.Exec(ctx, wrongFPTarget, "echo hello")
	var mismatchErr *remote.HostKeyMismatchError
	if !errors.As(err, &mismatchErr) {
		t.Fatalf("Exec with changed expected fingerprint error = %T (%v), want *remote.HostKeyMismatchError", err, err)
	}
	if mismatchErr.ExpectedFingerprint != wrongFPTarget.HostKeyFingerprint || mismatchErr.ObservedFingerprint != fp1 {
		t.Fatalf("mismatch details = (%q, %q), want (%q, %q)", mismatchErr.ExpectedFingerprint, mismatchErr.ObservedFingerprint, wrongFPTarget.HostKeyFingerprint, fp1)
	}
	if got := srv.AcceptCount(); got != 4 {
		t.Fatalf("AcceptCount after expected fingerprint change = %d, want 4", got)
	}

	// Re-establish pooled connection again.
	if _, err := client.Exec(ctx, baseTarget, "echo hello"); err != nil {
		t.Fatalf("re-establish Exec after expected fp mismatch failed: %v", err)
	}
	if got := srv.AcceptCount(); got != 5 {
		t.Fatalf("AcceptCount after second re-establish = %d, want 5", got)
	}

	// 3. Rotate server HostKey -> must evict old conn, redial, and fail with *remote.HostKeyMismatchError.
	fp2 := srv.rotateHostKey()
	execBefore := srv.execCount.Load()
	_, err = client.Exec(ctx, baseTarget, "echo hello")
	mismatchErr = nil
	if !errors.As(err, &mismatchErr) {
		t.Fatalf("Exec after server host key rotation error = %T (%v), want *remote.HostKeyMismatchError", err, err)
	}
	if mismatchErr.ExpectedFingerprint != fp1 || mismatchErr.ObservedFingerprint != fp2 {
		t.Fatalf("rotated mismatch details = (%q, %q), want (%q, %q)", mismatchErr.ExpectedFingerprint, mismatchErr.ObservedFingerprint, fp1, fp2)
	}
	if got := srv.AcceptCount(); got != 6 {
		t.Fatalf("AcceptCount after server host key rotation = %d, want 6", got)
	}
	if got := srv.execCount.Load(); got != execBefore {
		t.Fatalf("server execCount = %d after host key mismatch, want unchanged %d", got, execBefore)
	}
}

func TestClient_ReconnectsWhenRemoteClosesPooledConn(t *testing.T) {
	t.Parallel()

	srv := startTestSSHServer(t, "root", "s3cr3t-password", nil)
	client := remotessh.NewClient()
	t.Cleanup(func() {
		_ = client.Close()
	})

	target := remote.Target{
		ServerID:           "srv-pool-reconnect",
		Host:               srv.host,
		Port:               srv.port,
		Username:           "root",
		AuthType:           remote.AuthTypePassword,
		Secret:             "s3cr3t-password",
		HostKeyFingerprint: srv.fingerprint(),
	}

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	// First Exec populates pool.
	res, err := client.Exec(ctx, target, "echo hello")
	if err != nil {
		t.Fatalf("first Exec failed: %v", err)
	}
	if res.Stdout != "hello\n" {
		t.Fatalf("first Exec stdout = %q, want %q", res.Stdout, "hello\n")
	}
	if got := srv.AcceptCount(); got != 1 {
		t.Fatalf("AcceptCount after first Exec = %d, want 1", got)
	}

	// Remote forcibly drops all active TCP connections.
	srv.CloseAllConns()
	waitForActiveConns(t, srv, 0, 500*time.Millisecond)

	// Next Exec must automatically evict dead connection and redial.
	res, err = client.Exec(ctx, target, "echo hello")
	if err != nil {
		t.Fatalf("Exec after remote disconnect failed: %v", err)
	}
	if res.Stdout != "hello\n" || res.ExitCode != 0 {
		t.Fatalf("Exec after reconnect result = %+v, want stdout=%q exitCode=0", res, "hello\n")
	}
	if got := srv.AcceptCount(); got != 2 {
		t.Fatalf("AcceptCount after reconnect = %d, want 2", got)
	}

	// Subsequent Exec reuses the newly established connection.
	if _, err := client.Exec(ctx, target, "echo hello"); err != nil {
		t.Fatalf("third Exec failed: %v", err)
	}
	if got := srv.AcceptCount(); got != 2 {
		t.Fatalf("AcceptCount after reusing reconnected conn = %d, want 2", got)
	}
}

func TestClient_ReapsIdleConnections(t *testing.T) {
	t.Parallel()

	srv := startTestSSHServer(t, "root", "s3cr3t-password", nil)
	client := remotessh.NewClientWithOptions(remotessh.ClientOptions{
		IdleTTL:      60 * time.Millisecond,
		ReapInterval: 20 * time.Millisecond,
	})
	t.Cleanup(func() {
		_ = client.Close()
	})

	target := remote.Target{
		ServerID:           "srv-pool-idle",
		Host:               srv.host,
		Port:               srv.port,
		Username:           "root",
		AuthType:           remote.AuthTypePassword,
		Secret:             "s3cr3t-password",
		HostKeyFingerprint: srv.fingerprint(),
	}

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	// 1. First Exec dials and caches connection.
	if _, err := client.Exec(ctx, target, "echo hello"); err != nil {
		t.Fatalf("first Exec failed: %v", err)
	}
	if got := srv.AcceptCount(); got != 1 {
		t.Fatalf("AcceptCount after first Exec = %d, want 1", got)
	}

	// 2. Wait beyond IdleTTL + 2*ReapInterval -> reaper must close idle connection.
	time.Sleep(130 * time.Millisecond)
	waitForActiveConns(t, srv, 0, 500*time.Millisecond)

	// Next Exec must dial a fresh connection.
	if _, err := client.Exec(ctx, target, "echo hello"); err != nil {
		t.Fatalf("Exec after idle reap failed: %v", err)
	}
	if got := srv.AcceptCount(); got != 2 {
		t.Fatalf("AcceptCount after idle reap = %d, want 2", got)
	}

	// 3. Invalidate(serverID) closes connection immediately and is idempotent.
	client.Invalidate(target.ServerID)
	client.Invalidate(target.ServerID)
	waitForActiveConns(t, srv, 0, 500*time.Millisecond)

	// Re-dial after Invalidate.
	if _, err := client.Exec(ctx, target, "echo hello"); err != nil {
		t.Fatalf("Exec after Invalidate failed: %v", err)
	}
	if got := srv.AcceptCount(); got != 3 {
		t.Fatalf("AcceptCount after Invalidate redial = %d, want 3", got)
	}

	// 4. Close() stops reaper, closes all cached connections, and is idempotent.
	if err := client.Close(); err != nil {
		t.Fatalf("first Close() failed: %v", err)
	}
	if err := client.Close(); err != nil {
		t.Fatalf("second Close() failed: %v", err)
	}
	waitForActiveConns(t, srv, 0, 500*time.Millisecond)
}

func TestClient_ConcurrentExecAndSingleTimeoutIsolation(t *testing.T) {
	t.Parallel()

	srv := startTestSSHServer(t, "root", "s3cr3t-password", nil)

	hangStarted := make(chan struct{})
	releaseHang := make(chan struct{})
	spanningStarted := make(chan struct{})
	allowSpanningFinish := make(chan struct{})
	var (
		hangStartedOnce     sync.Once
		releaseHangOnce     sync.Once
		spanningStartedOnce sync.Once
		releaseSpanningOnce sync.Once
	)
	releaseAll := func() {
		releaseHangOnce.Do(func() {
			close(releaseHang)
		})
		releaseSpanningOnce.Do(func() {
			close(allowSpanningFinish)
		})
	}
	// Release blocked server handlers before startTestSSHServer's wg.Wait cleanup.
	t.Cleanup(releaseAll)

	srv.setExecHandler(func(cmd string) execResponse {
		switch cmd {
		case "hang":
			hangStartedOnce.Do(func() {
				close(hangStarted)
			})
			select {
			case <-releaseHang:
			case <-time.After(2 * time.Second):
			}
			return execResponse{stdout: "never\n", exitCode: 0}
		case "spanning":
			spanningStartedOnce.Do(func() {
				close(spanningStarted)
			})
			select {
			case <-allowSpanningFinish:
			case <-time.After(2 * time.Second):
			}
			return execResponse{stdout: "span:ok\n", exitCode: 0}
		default:
			return execResponse{stdout: "fast:" + cmd + "\n", exitCode: 0}
		}
	})

	client := remotessh.NewClient()
	t.Cleanup(func() {
		_ = client.Close()
	})

	target := remote.Target{
		ServerID:           "srv-pool-concurrent",
		Host:               srv.host,
		Port:               srv.port,
		Username:           "root",
		AuthType:           remote.AuthTypePassword,
		Secret:             "s3cr3t-password",
		HostKeyFingerprint: srv.fingerprint(),
	}

	// Pre-warm pooled connection so all concurrent Execs share the same pooled client.
	warmCtx, warmCancel := context.WithTimeout(context.Background(), 3*time.Second)
	if _, err := client.Exec(warmCtx, target, "warm"); err != nil {
		warmCancel()
		t.Fatalf("warm Exec failed: %v", err)
	}
	warmCancel()
	if got := srv.AcceptCount(); got != 1 {
		t.Fatalf("AcceptCount after warm Exec = %d, want 1", got)
	}

	var (
		wg           sync.WaitGroup
		slowErr      error
		slowTook     time.Duration
		slowReturned = make(chan struct{})
		fastRes      remote.CommandResult
		fastErr      error
		spanningRes  remote.CommandResult
		spanningErr  error
	)

	// Start a healthy command that stays in flight across slow's timeout point.
	wg.Add(1)
	go func() {
		defer wg.Done()
		spanCtx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		spanningRes, spanningErr = client.Exec(spanCtx, target, "spanning")
	}()

	select {
	case <-spanningStarted:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for spanning command to reach server")
	}

	wg.Add(1)
	go func() {
		defer wg.Done()
		defer close(slowReturned)
		slowCtx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
		defer cancel()
		start := time.Now()
		_, slowErr = client.Exec(slowCtx, target, "hang")
		slowTook = time.Since(start)
	}()

	// Wait until hanging command is actively executing on the server before running fast command.
	select {
	case <-hangStarted:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for hanging command to reach server")
	}

	wg.Add(1)
	go func() {
		defer wg.Done()
		fastCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		fastRes, fastErr = client.Exec(fastCtx, target, "quick")
	}()

	// Wait for slow command to time out while spanning is still running on the shared connection.
	select {
	case <-slowReturned:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for hanging command timeout to return")
	}

	// Only release spanning AFTER slow has already timed out and returned.
	releaseSpanningOnce.Do(func() {
		close(allowSpanningFinish)
	})

	wg.Wait()

	if fastErr != nil {
		t.Fatalf("concurrent fast Exec failed: %v", fastErr)
	}
	if fastRes.Stdout != "fast:quick\n" || fastRes.ExitCode != 0 {
		t.Fatalf("concurrent fast Exec result = %+v, want stdout=%q exitCode=0", fastRes, "fast:quick\n")
	}
	if spanningErr != nil {
		t.Fatalf("concurrent spanning Exec across timeout failed: %v", spanningErr)
	}
	if spanningRes.Stdout != "span:ok\n" || spanningRes.ExitCode != 0 {
		t.Fatalf("concurrent spanning Exec result = %+v, want stdout=%q exitCode=0", spanningRes, "span:ok\n")
	}

	var timeoutErr *remote.TimeoutError
	if !errors.As(slowErr, &timeoutErr) {
		t.Fatalf("hanging Exec error = %T (%v), want *remote.TimeoutError", slowErr, slowErr)
	}
	if slowTook >= 600*time.Millisecond {
		t.Fatalf("hanging Exec took %v, expected prompt timeout abort without waiting for hang", slowTook)
	}

	// Subsequent Exec after timeout recovery must reuse the same shared TCP connection.
	afterCtx, afterCancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer afterCancel()
	afterRes, err := client.Exec(afterCtx, target, "after")
	if err != nil {
		t.Fatalf("subsequent Exec after timeout failed: %v", err)
	}
	if afterRes.Stdout != "fast:after\n" || afterRes.ExitCode != 0 {
		t.Fatalf("subsequent Exec result = %+v, want stdout=%q exitCode=0", afterRes, "fast:after\n")
	}
	if got := srv.AcceptCount(); got != 1 {
		t.Fatalf("AcceptCount after single timeout isolation = %d, want 1 (shared conn must not be evicted)", got)
	}
}

type countdownCancelContext struct {
	context.Context
	cancelAt atomic.Int32
	calls    atomic.Int32
	cancel   context.CancelFunc
}

func newCountdownCancelContext(parent context.Context, cancelOnErrCall int32) *countdownCancelContext {
	base, cancel := context.WithCancel(parent)
	c := &countdownCancelContext{
		Context: base,
		cancel:  cancel,
	}
	c.cancelAt.Store(cancelOnErrCall)
	return c
}

func (c *countdownCancelContext) Err() error {
	if c.calls.Add(1) >= c.cancelAt.Load() {
		c.cancel()
	}
	return c.Context.Err()
}

func TestClient_OpenSessionCancelAndGracePreservesPooledConn(t *testing.T) {
	t.Parallel()

	t.Run("pre-canceled context before openSession does not open channel or evict conn", func(t *testing.T) {
		t.Parallel()

		srv := startTestSSHServer(t, "root", "s3cr3t-password", nil)

		spanningStarted := make(chan struct{})
		allowSpanningFinish := make(chan struct{})
		var spanningStartedOnce sync.Once
		var releaseSpanningOnce sync.Once
		releaseSpanning := func() {
			releaseSpanningOnce.Do(func() {
				close(allowSpanningFinish)
			})
		}
		t.Cleanup(releaseSpanning)

		srv.setExecHandler(func(cmd string) execResponse {
			if cmd == "spanning" {
				spanningStartedOnce.Do(func() {
					close(spanningStarted)
				})
				select {
				case <-allowSpanningFinish:
				case <-time.After(2 * time.Second):
				}
				return execResponse{stdout: "span:ok\n", exitCode: 0}
			}
			return execResponse{stdout: "ok:" + cmd + "\n", exitCode: 0}
		})

		client := remotessh.NewClient()
		t.Cleanup(func() { _ = client.Close() })

		target := remote.Target{
			ServerID:           "srv-open-precancel",
			Host:               srv.host,
			Port:               srv.port,
			Username:           "root",
			AuthType:           remote.AuthTypePassword,
			Secret:             "s3cr3t-password",
			HostKeyFingerprint: srv.fingerprint(),
		}

		warmCtx, warmCancel := context.WithTimeout(context.Background(), 3*time.Second)
		if _, err := client.Exec(warmCtx, target, "warm"); err != nil {
			warmCancel()
			t.Fatalf("warm Exec failed: %v", err)
		}
		warmCancel()
		if got := srv.AcceptCount(); got != 1 {
			t.Fatalf("AcceptCount after warm Exec = %d, want 1", got)
		}

		var (
			wg          sync.WaitGroup
			spanningRes remote.CommandResult
			spanningErr error
		)
		wg.Add(1)
		go func() {
			defer wg.Done()
			ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
			defer cancel()
			spanningRes, spanningErr = client.Exec(ctx, target, "spanning")
		}()

		select {
		case <-spanningStarted:
		case <-time.After(2 * time.Second):
			t.Fatal("timed out waiting for spanning command to reach server")
		}

		opensBefore := srv.SessionOpenCount()

		// 1st ctx.Err() check at Exec entry returns nil; 2nd ctx.Err() at openSession entry cancels.
		preCancelCtx := newCountdownCancelContext(context.Background(), 2)
		defer preCancelCtx.cancel()

		_, err := client.Exec(preCancelCtx, target, "should-not-open")
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("pre-canceled openSession Exec error = %T (%v), want context.Canceled", err, err)
		}
		if got := srv.SessionOpenCount(); got != opensBefore {
			t.Fatalf("SessionOpenCount = %d after pre-canceled openSession, want unchanged %d", got, opensBefore)
		}

		releaseSpanning()
		wg.Wait()

		if spanningErr != nil {
			t.Fatalf("concurrent spanning Exec failed after openSession pre-cancel: %v", spanningErr)
		}
		if spanningRes.Stdout != "span:ok\n" || spanningRes.ExitCode != 0 {
			t.Fatalf("concurrent spanning Exec result = %+v, want stdout=%q exitCode=0", spanningRes, "span:ok\n")
		}

		afterCtx, afterCancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer afterCancel()
		afterRes, err := client.Exec(afterCtx, target, "after")
		if err != nil {
			t.Fatalf("Exec after openSession pre-cancel failed: %v", err)
		}
		if afterRes.Stdout != "ok:after\n" || afterRes.ExitCode != 0 {
			t.Fatalf("Exec after openSession pre-cancel result = %+v, want stdout=%q exitCode=0", afterRes, "ok:after\n")
		}
		if got := srv.AcceptCount(); got != 1 {
			t.Fatalf("AcceptCount = %d, want 1 (shared conn must stay pooled)", got)
		}
	})

	t.Run("timeout during slow NewSession within grace window preserves shared conn", func(t *testing.T) {
		t.Parallel()

		srv := startTestSSHServer(t, "root", "s3cr3t-password", nil)

		spanningStarted := make(chan struct{})
		allowSpanningFinish := make(chan struct{})
		openEntered := make(chan struct{})
		releaseSlowOpen := make(chan struct{})
		var (
			spanningStartedOnce sync.Once
			releaseSpanningOnce sync.Once
			openEnteredOnce     sync.Once
			releaseSlowOpenOnce sync.Once
			neverRunExecuted    atomic.Bool
		)
		releaseAll := func() {
			releaseSpanningOnce.Do(func() {
				close(allowSpanningFinish)
			})
			releaseSlowOpenOnce.Do(func() {
				close(releaseSlowOpen)
			})
		}
		t.Cleanup(releaseAll)

		srv.setExecHandler(func(cmd string) execResponse {
			switch cmd {
			case "spanning":
				spanningStartedOnce.Do(func() {
					close(spanningStarted)
				})
				select {
				case <-allowSpanningFinish:
				case <-time.After(2 * time.Second):
				}
				return execResponse{stdout: "span:ok\n", exitCode: 0}
			case "never-run":
				neverRunExecuted.Store(true)
				return execResponse{stdout: "bad\n", exitCode: 0}
			default:
				return execResponse{stdout: "ok:" + cmd + "\n", exitCode: 0}
			}
		})

		client := remotessh.NewClient()
		t.Cleanup(func() { _ = client.Close() })

		target := remote.Target{
			ServerID:           "srv-open-grace",
			Host:               srv.host,
			Port:               srv.port,
			Username:           "root",
			AuthType:           remote.AuthTypePassword,
			Secret:             "s3cr3t-password",
			HostKeyFingerprint: srv.fingerprint(),
		}

		warmCtx, warmCancel := context.WithTimeout(context.Background(), 3*time.Second)
		if _, err := client.Exec(warmCtx, target, "warm"); err != nil {
			warmCancel()
			t.Fatalf("warm Exec failed: %v", err)
		}
		warmCancel()
		if got := srv.AcceptCount(); got != 1 {
			t.Fatalf("AcceptCount after warm Exec = %d, want 1", got)
		}

		var (
			wg          sync.WaitGroup
			spanningRes remote.CommandResult
			spanningErr error
		)
		wg.Add(1)
		go func() {
			defer wg.Done()
			ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
			defer cancel()
			spanningRes, spanningErr = client.Exec(ctx, target, "spanning")
		}()

		select {
		case <-spanningStarted:
		case <-time.After(2 * time.Second):
			t.Fatal("timed out waiting for spanning command to reach server")
		}

		// Delay only the next NewSession channel accept until shortly after the caller times out.
		var delayedOnce atomic.Bool
		srv.setSessionOpenHook(func(stop <-chan struct{}) {
			if !delayedOnce.CompareAndSwap(false, true) {
				return
			}
			openEnteredOnce.Do(func() {
				close(openEntered)
			})
			select {
			case <-releaseSlowOpen:
			case <-stop:
			case <-time.After(2 * time.Second):
			}
		})

		openCtx, openCancel := context.WithTimeout(context.Background(), 60*time.Millisecond)
		defer openCancel()

		var (
			slowOpenErr  error
			slowOpenTook time.Duration
			slowOpenDone = make(chan struct{})
		)
		go func() {
			defer close(slowOpenDone)
			start := time.Now()
			_, slowOpenErr = client.Exec(openCtx, target, "never-run")
			slowOpenTook = time.Since(start)
		}()

		select {
		case <-openEntered:
		case <-time.After(2 * time.Second):
			t.Fatal("timed out waiting for NewSession request to reach server")
		}

		// Wait until openCtx expires so openSession enters its grace-timeout select,
		// then allow Accept() to complete well inside the 250ms grace window.
		<-openCtx.Done()
		time.Sleep(20 * time.Millisecond)
		releaseSlowOpenOnce.Do(func() {
			close(releaseSlowOpen)
		})

		select {
		case <-slowOpenDone:
		case <-time.After(2 * time.Second):
			t.Fatal("timed out waiting for slow NewSession Exec to return")
		}

		var timeoutErr *remote.TimeoutError
		if !errors.As(slowOpenErr, &timeoutErr) {
			t.Fatalf("slow openSession Exec error = %T (%v), want *remote.TimeoutError", slowOpenErr, slowOpenErr)
		}
		if slowOpenTook >= 500*time.Millisecond {
			t.Fatalf("slow openSession Exec took %v, expected prompt grace-window return", slowOpenTook)
		}
		if neverRunExecuted.Load() {
			t.Fatal("timed-out openSession unexpectedly executed remote command")
		}

		// Release concurrent spanning command only AFTER openSession timed out and recovered.
		releaseSpanningOnce.Do(func() {
			close(allowSpanningFinish)
		})
		wg.Wait()

		if spanningErr != nil {
			t.Fatalf("concurrent spanning Exec failed when slow openSession timed out within grace: %v", spanningErr)
		}
		if spanningRes.Stdout != "span:ok\n" || spanningRes.ExitCode != 0 {
			t.Fatalf("concurrent spanning Exec result = %+v, want stdout=%q exitCode=0", spanningRes, "span:ok\n")
		}

		afterCtx, afterCancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer afterCancel()
		afterRes, err := client.Exec(afterCtx, target, "after")
		if err != nil {
			t.Fatalf("subsequent Exec after openSession grace recovery failed: %v", err)
		}
		if afterRes.Stdout != "ok:after\n" || afterRes.ExitCode != 0 {
			t.Fatalf("subsequent Exec result = %+v, want stdout=%q exitCode=0", afterRes, "ok:after\n")
		}
		if got := srv.AcceptCount(); got != 1 {
			t.Fatalf("AcceptCount = %d, want 1 (healthy shared conn must not be evicted within grace)", got)
		}
	})
}

func allGoroutineStacks() string {
	buf := make([]byte, 64*1024)
	for {
		n := runtime.Stack(buf, true)
		if n < len(buf) {
			return string(buf[:n])
		}
		buf = make([]byte, len(buf)*2)
	}
}

func assertNoGoroutineMatching(t *testing.T, forbidden []string, timeout time.Duration) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for {
		stacks := allGoroutineStacks()
		var matched []string
		for _, needle := range forbidden {
			if strings.Contains(stacks, needle) {
				matched = append(matched, needle)
			}
		}
		if len(matched) == 0 {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("leaked goroutine(s) still active after %v matching %v:\n%s", timeout, matched, stacks)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestClient_BlackholeConnEvictsAfterGraceTimeout(t *testing.T) {
	// Intentionally non-parallel so goroutine-leak assertions inspect this test in isolation.
	sessionGoroutines := []string{
		"internal/remote/ssh.(*Client).openSession",
		"internal/remote/ssh.(*Client).runSession",
		"golang.org/x/crypto/ssh.(*Client).NewSession",
		"golang.org/x/crypto/ssh.(*Session).Run",
		"golang.org/x/crypto/ssh.(*Session).wait",
	}
	allClientAndMuxGoroutines := append(append([]string{}, sessionGoroutines...),
		"internal/remote/ssh.(*Client).reapLoop",
		"golang.org/x/crypto/ssh.(*mux).loop",
	)

	t.Run("runSession blackhole forces eviction after grace timeout without goroutine leak", func(t *testing.T) {
		srv := startTestSSHServer(t, "root", "s3cr3t-password", nil)

		releaseHang := make(chan struct{})
		var releaseHangOnce sync.Once
		release := func() {
			releaseHangOnce.Do(func() {
				close(releaseHang)
			})
		}
		t.Cleanup(release)

		srv.setExecHandler(func(cmd string) execResponse {
			if cmd == "hang" {
				// Simulate silent network black hole once remote command is running.
				srv.BlackholeActiveConns()
				select {
				case <-releaseHang:
				case <-time.After(2 * time.Second):
				}
				return execResponse{stdout: "never\n", exitCode: 0}
			}
			return execResponse{stdout: "ok:" + cmd + "\n", exitCode: 0}
		})

		client := remotessh.NewClient()
		t.Cleanup(func() { _ = client.Close() })

		target := remote.Target{
			ServerID:           "srv-blackhole-run",
			Host:               srv.host,
			Port:               srv.port,
			Username:           "root",
			AuthType:           remote.AuthTypePassword,
			Secret:             "s3cr3t-password",
			HostKeyFingerprint: srv.fingerprint(),
		}

		warmCtx, warmCancel := context.WithTimeout(context.Background(), 3*time.Second)
		if _, err := client.Exec(warmCtx, target, "warm"); err != nil {
			warmCancel()
			t.Fatalf("warm Exec failed: %v", err)
		}
		warmCancel()
		if got := srv.AcceptCount(); got != 1 {
			t.Fatalf("AcceptCount after warm Exec = %d, want 1", got)
		}

		slowCtx, slowCancel := context.WithTimeout(context.Background(), 80*time.Millisecond)
		start := time.Now()
		_, err := client.Exec(slowCtx, target, "hang")
		took := time.Since(start)
		slowCancel()

		var timeoutErr *remote.TimeoutError
		if !errors.As(err, &timeoutErr) {
			t.Fatalf("blackhole runSession Exec error = %T (%v), want *remote.TimeoutError", err, err)
		}
		if !errors.Is(err, context.DeadlineExceeded) || took >= 200*time.Millisecond {
			t.Fatalf("blackhole runSession Exec returned %v after %v, want deadline error within 200ms", err, took)
		}

		// Session goroutines must exit promptly after forced eviction.
		assertNoGoroutineMatching(t, sessionGoroutines, 500*time.Millisecond)

		// Next Exec must dial a fresh connection because the blackholed conn was evicted.
		afterCtx, afterCancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer afterCancel()
		afterRes, err := client.Exec(afterCtx, target, "after")
		if err != nil {
			t.Fatalf("Exec after blackhole runSession eviction failed: %v", err)
		}
		if afterRes.Stdout != "ok:after\n" || afterRes.ExitCode != 0 {
			t.Fatalf("Exec after blackhole runSession result = %+v, want stdout=%q exitCode=0", afterRes, "ok:after\n")
		}
		if got := srv.AcceptCount(); got != 2 {
			t.Fatalf("AcceptCount after blackhole runSession eviction = %d, want 2", got)
		}

		release()
		if err := client.Close(); err != nil {
			t.Fatalf("client.Close() failed: %v", err)
		}
		srv.CloseAllConns()
		waitForActiveConns(t, srv, 0, 500*time.Millisecond)
		assertNoGoroutineMatching(t, allClientAndMuxGoroutines, 500*time.Millisecond)
	})

	t.Run("openSession blackhole forces eviction after grace timeout without goroutine leak", func(t *testing.T) {
		srv := startTestSSHServer(t, "root", "s3cr3t-password", nil)

		client := remotessh.NewClient()
		t.Cleanup(func() { _ = client.Close() })

		target := remote.Target{
			ServerID:           "srv-blackhole-open",
			Host:               srv.host,
			Port:               srv.port,
			Username:           "root",
			AuthType:           remote.AuthTypePassword,
			Secret:             "s3cr3t-password",
			HostKeyFingerprint: srv.fingerprint(),
		}

		warmCtx, warmCancel := context.WithTimeout(context.Background(), 3*time.Second)
		if _, err := client.Exec(warmCtx, target, "warm"); err != nil {
			warmCancel()
			t.Fatalf("warm Exec failed: %v", err)
		}
		warmCancel()
		if got := srv.AcceptCount(); got != 1 {
			t.Fatalf("AcceptCount after warm Exec = %d, want 1", got)
		}

		// Turn the pooled TCP connection into a silent black hole before NewSession().
		srv.BlackholeActiveConns()

		openCtx, openCancel := context.WithTimeout(context.Background(), 80*time.Millisecond)
		start := time.Now()
		_, err := client.Exec(openCtx, target, "probe")
		took := time.Since(start)
		openCancel()

		var timeoutErr *remote.TimeoutError
		if !errors.As(err, &timeoutErr) {
			t.Fatalf("blackhole openSession Exec error = %T (%v), want *remote.TimeoutError", err, err)
		}
		if !errors.Is(err, context.DeadlineExceeded) || took >= 200*time.Millisecond {
			t.Fatalf("blackhole openSession Exec returned %v after %v, want deadline error within 200ms", err, took)
		}

		// openSession / NewSession goroutines must exit promptly after forced eviction.
		assertNoGoroutineMatching(t, sessionGoroutines, 500*time.Millisecond)

		// Next Exec must dial a fresh connection because the blackholed conn was evicted.
		afterCtx, afterCancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer afterCancel()
		afterRes, err := client.Exec(afterCtx, target, "after")
		if err != nil {
			t.Fatalf("Exec after blackhole openSession eviction failed: %v", err)
		}
		if afterRes.Stdout != "ok:after\n" || afterRes.ExitCode != 0 {
			t.Fatalf("Exec after blackhole openSession result = %+v, want stdout=%q exitCode=0", afterRes, "ok:after\n")
		}
		if got := srv.AcceptCount(); got != 2 {
			t.Fatalf("AcceptCount after blackhole openSession eviction = %d, want 2", got)
		}

		if err := client.Close(); err != nil {
			t.Fatalf("client.Close() failed: %v", err)
		}
		srv.CloseAllConns()
		waitForActiveConns(t, srv, 0, 500*time.Millisecond)
		assertNoGoroutineMatching(t, allClientAndMuxGoroutines, 500*time.Millisecond)
	})
}

func TestClient_InvalidateConcurrentWithInFlightDial(t *testing.T) {
	t.Parallel()

	t.Run("DELETE invalidates in-flight dial so late dial does not repopulate pool or leak TCP conn", func(t *testing.T) {
		t.Parallel()

		srv := startTestSSHServer(t, "root", "s3cr3t-password", nil)

		handshakeEntered := make(chan struct{})
		releaseHandshake := make(chan struct{})
		var enteredOnce sync.Once
		var releaseOnce sync.Once
		release := func() {
			releaseOnce.Do(func() {
				close(releaseHandshake)
			})
		}
		t.Cleanup(release)

		srv.setHandshakeHook(func(stop <-chan struct{}) {
			enteredOnce.Do(func() {
				close(handshakeEntered)
			})
			select {
			case <-releaseHandshake:
			case <-stop:
			}
		})

		client := remotessh.NewClient()
		t.Cleanup(func() { _ = client.Close() })

		target := remote.Target{
			ServerID:           "srv-delete-inflight-dial",
			Host:               srv.host,
			Port:               srv.port,
			Username:           "root",
			AuthType:           remote.AuthTypePassword,
			Secret:             "s3cr3t-password",
			HostKeyFingerprint: srv.fingerprint(),
		}

		var (
			oldRes remote.CommandResult
			oldErr error
			wg     sync.WaitGroup
		)
		wg.Add(1)
		go func() {
			defer wg.Done()
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			oldRes, oldErr = client.Exec(ctx, target, "old-probe")
		}()

		select {
		case <-handshakeEntered:
		case <-time.After(2 * time.Second):
			t.Fatal("timed out waiting for in-flight dial to enter SSH handshake")
		}

		// Simulate DELETE triggering Invalidate while the pool slot is still empty.
		client.Invalidate(target.ServerID)

		// Let the stale dial complete handshake and Exec.
		release()
		wg.Wait()

		if oldErr != nil {
			t.Fatalf("in-flight old Exec failed unexpectedly: %v", oldErr)
		}
		if oldRes.Stdout != "ok:old-probe\n" || oldRes.ExitCode != 0 {
			t.Fatalf("in-flight old Exec result = %+v, want stdout=%q exitCode=0", oldRes, "ok:old-probe\n")
		}

		// Stale dial must NOT have been inserted into the pool; releaseConn must close it immediately.
		waitForActiveConns(t, srv, 0, 500*time.Millisecond)

		// A subsequent Exec must dial a fresh connection (proving the pool slot stayed empty).
		srv.setHandshakeHook(nil)
		afterCtx, afterCancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer afterCancel()
		afterRes, err := client.Exec(afterCtx, target, "after-delete")
		if err != nil {
			t.Fatalf("subsequent Exec failed: %v", err)
		}
		if afterRes.Stdout != "ok:after-delete\n" || afterRes.ExitCode != 0 {
			t.Fatalf("subsequent Exec result = %+v, want stdout=%q exitCode=0", afterRes, "ok:after-delete\n")
		}
		if got := srv.AcceptCount(); got != 2 {
			t.Fatalf("AcceptCount = %d, want 2 (invalidated late dial must not populate pool)", got)
		}
	})

	t.Run("PATCH or TrustHostKey invalidates and active new conn is not evicted by late old dial", func(t *testing.T) {
		t.Parallel()

		srvOld := startTestSSHServer(t, "root", "s3cr3t-password", nil)
		srvNew := startTestSSHServer(t, "root", "s3cr3t-password-new", nil)

		oldHandshakeEntered := make(chan struct{})
		releaseOldHandshake := make(chan struct{})
		var oldEnteredOnce sync.Once
		var releaseOldOnce sync.Once
		releaseOld := func() {
			releaseOldOnce.Do(func() {
				close(releaseOldHandshake)
			})
		}
		t.Cleanup(releaseOld)

		srvOld.setHandshakeHook(func(stop <-chan struct{}) {
			oldEnteredOnce.Do(func() {
				close(oldHandshakeEntered)
			})
			select {
			case <-releaseOldHandshake:
			case <-stop:
			}
		})

		newExecStarted := make(chan struct{})
		releaseNewExec := make(chan struct{})
		var newStartedOnce sync.Once
		var releaseNewOnce sync.Once
		releaseNew := func() {
			releaseNewOnce.Do(func() {
				close(releaseNewExec)
			})
		}
		t.Cleanup(releaseNew)

		srvNew.setExecHandler(func(cmd string) execResponse {
			if cmd == "new-inflight" {
				newStartedOnce.Do(func() {
					close(newExecStarted)
				})
				<-releaseNewExec
				return execResponse{stdout: "new-ok\n", exitCode: 0}
			}
			return execResponse{stdout: "ok:" + cmd + "\n", exitCode: 0}
		})

		client := remotessh.NewClient()
		t.Cleanup(func() { _ = client.Close() })

		const serverID = "srv-patch-inflight-dial"
		oldTarget := remote.Target{
			ServerID:           serverID,
			Host:               srvOld.host,
			Port:               srvOld.port,
			Username:           "root",
			AuthType:           remote.AuthTypePassword,
			Secret:             "s3cr3t-password",
			HostKeyFingerprint: srvOld.fingerprint(),
		}
		newTarget := remote.Target{
			ServerID:           serverID,
			Host:               srvNew.host,
			Port:               srvNew.port,
			Username:           "root",
			AuthType:           remote.AuthTypePassword,
			Secret:             "s3cr3t-password-new",
			HostKeyFingerprint: srvNew.fingerprint(),
		}

		// 1. Start old background probe and pause it inside dialAndPool handshake.
		var (
			oldRes remote.CommandResult
			oldErr error
			oldWG  sync.WaitGroup
		)
		oldWG.Add(1)
		go func() {
			defer oldWG.Done()
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			oldRes, oldErr = client.Exec(ctx, oldTarget, "old-probe")
		}()

		select {
		case <-oldHandshakeEntered:
		case <-time.After(2 * time.Second):
			t.Fatal("timed out waiting for old dialAndPool to enter handshake")
		}

		// 2. Simulate PATCH / TrustHostKey invalidation followed immediately by POST /probe on new config.
		client.Invalidate(serverID)

		var (
			newRes remote.CommandResult
			newErr error
			newWG  sync.WaitGroup
		)
		newWG.Add(1)
		go func() {
			defer newWG.Done()
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			newRes, newErr = client.Exec(ctx, newTarget, "new-inflight")
		}()

		select {
		case <-newExecStarted:
		case <-time.After(2 * time.Second):
			t.Fatal("timed out waiting for new config Exec to establish pooled conn and start session")
		}

		// 3. Now let the stale old dial finish and enter storeDialedConn while new session is active.
		releaseOld()
		oldWG.Wait()
		if oldErr != nil {
			t.Fatalf("stale old Exec failed unexpectedly: %v", oldErr)
		}
		if oldRes.Stdout != "ok:old-probe\n" || oldRes.ExitCode != 0 {
			t.Fatalf("stale old Exec result = %+v, want stdout=%q exitCode=0", oldRes, "ok:old-probe\n")
		}

		// 4. Complete the active new session; it must NOT have been closed/interrupted by the late old dial.
		releaseNew()
		newWG.Wait()
		if newErr != nil {
			t.Fatalf("new config Exec was interrupted by late old dial: %v", newErr)
		}
		if newRes.Stdout != "new-ok\n" || newRes.ExitCode != 0 {
			t.Fatalf("new config Exec result = %+v, want stdout=%q exitCode=0", newRes, "new-ok\n")
		}

		// 5. Stale old conn must be closed immediately, while new conn remains pooled and reusable.
		waitForActiveConns(t, srvOld, 0, 500*time.Millisecond)
		if got := srvNew.ActiveConnCount(); got != 1 {
			t.Fatalf("srvNew.ActiveConnCount() = %d, want 1", got)
		}

		afterCtx, afterCancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer afterCancel()
		afterRes, err := client.Exec(afterCtx, newTarget, "after-patch")
		if err != nil {
			t.Fatalf("subsequent newTarget Exec failed: %v", err)
		}
		if afterRes.Stdout != "ok:after-patch\n" || afterRes.ExitCode != 0 {
			t.Fatalf("subsequent newTarget Exec result = %+v, want stdout=%q exitCode=0", afterRes, "ok:after-patch\n")
		}
		if got := srvNew.AcceptCount(); got != 1 {
			t.Fatalf("srvNew.AcceptCount() = %d, want 1 (new pooled conn must remain intact)", got)
		}
	})
}
