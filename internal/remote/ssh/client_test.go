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
	stdout   string
	stderr   string
	exitCode uint32
	delay    time.Duration
}

type testSSHServer struct {
	t        *testing.T
	listener net.Listener
	host     string
	port     int

	mu             sync.Mutex
	hostSigner     gossh.Signer
	password       string
	username       string
	authorizedPub  gossh.PublicKey
	handshakeDelay time.Duration
	execHandler    func(cmd string) execResponse

	execCount atomic.Int64
	wg        sync.WaitGroup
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
		password:      password,
		authorizedPub: authorizedPub,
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
		_ = ln.Close()
		srv.wg.Wait()
	})

	return srv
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
	return fp
}

func (s *testSSHServer) setHandshakeDelay(d time.Duration) {
	s.mu.Lock()
	s.handshakeDelay = d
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
		s.wg.Add(1)
		go s.handleConn(conn)
	}
}

func (s *testSSHServer) handleConn(conn net.Conn) {
	defer s.wg.Done()
	defer func() {
		_ = conn.Close()
	}()

	s.mu.Lock()
	delay := s.handshakeDelay
	hostSigner := s.hostSigner
	wantUser := s.username
	wantPass := s.password
	wantPub := s.authorizedPub
	s.mu.Unlock()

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

	for newChannel := range chans {
		if newChannel.ChannelType() != "session" {
			_ = newChannel.Reject(gossh.UnknownChannelType, "unknown channel type")
			continue
		}
		ch, chReqs, err := newChannel.Accept()
		if err != nil {
			return
		}
		s.wg.Add(1)
		go s.handleSession(ch, chReqs)
	}
}

func (s *testSSHServer) handleSession(ch gossh.Channel, reqs <-chan *gossh.Request) {
	defer s.wg.Done()
	defer func() {
		_ = ch.Close()
	}()

	for req := range reqs {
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

		exitPayload := gossh.Marshal(struct{ Status uint32 }{Status: resp.exitCode})
		_, _ = ch.SendRequest("exit-status", false, exitPayload)
		return
	}
}

func TestClient_FirstConnectLearnsHostKeyAndSubsequentVerifies(t *testing.T) {
	t.Parallel()

	srv := startTestSSHServer(t, "ops", "s3cr3t-password", nil)
	oldFP := srv.fingerprint()

	client := remotessh.NewClient()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	var learnedFP string
	learnedCalls := 0
	target := remote.Target{
		ServerID: "srv-1",
		Host:     srv.host,
		Port:     srv.port,
		Username: "ops",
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

	srv := startTestSSHServer(t, "ops", "s3cr3t-password", nil)
	client := remotessh.NewClient()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	persistErr := errors.New("sqlite write failed")
	target := remote.Target{
		ServerID: "srv-ar02",
		Host:     srv.host,
		Port:     srv.port,
		Username: "ops",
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

	srv := startTestSSHServer(t, "deploy", "real-password", clientSigner.PublicKey())
	fp := srv.fingerprint()
	client := remotessh.NewClient()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	// 1. Encrypted private key with correct passphrase succeeds.
	res, err := client.Exec(ctx, remote.Target{
		Host:               srv.host,
		Port:               srv.port,
		Username:           "deploy",
		AuthType:           remote.AuthTypePrivateKey,
		Secret:             encPEM,
		Passphrase:         goodPassphrase,
		HostKeyFingerprint: fp,
	}, "echo hello")
	if err != nil {
		t.Fatalf("Exec with encrypted private key failed: %v", err)
	}
	if res.Stdout != "hello\n" || res.ExitCode != 0 {
		t.Fatalf("Exec result = %+v, want stdout=%q exitCode=0", res, "hello\n")
	}

	// 2. Unencrypted private key without passphrase succeeds.
	res, err = client.Exec(ctx, remote.Target{
		Host:               srv.host,
		Port:               srv.port,
		Username:           "deploy",
		AuthType:           remote.AuthTypePrivateKey,
		Secret:             plainPEM,
		HostKeyFingerprint: fp,
	}, "echo hello")
	if err != nil {
		t.Fatalf("Exec with unencrypted private key failed: %v", err)
	}
	if res.Stdout != "hello\n" || res.ExitCode != 0 {
		t.Fatalf("Exec result = %+v, want stdout=%q exitCode=0", res, "hello\n")
	}

	// 3. Encrypted private key with wrong passphrase returns *remote.AuthError without leaking PEM or passphrase.
	_, err = client.Exec(ctx, remote.Target{
		Host:               srv.host,
		Port:               srv.port,
		Username:           "deploy",
		AuthType:           remote.AuthTypePrivateKey,
		Secret:             encPEM,
		Passphrase:         wrongPassphrase,
		HostKeyFingerprint: fp,
	}, "echo hello")
	var authErr *remote.AuthError
	if !errors.As(err, &authErr) {
		t.Fatalf("wrong passphrase error = %T (%v), want *remote.AuthError", err, err)
	}
	assertNoCredentialLeak(t, err.Error(), encPEM, goodPassphrase, wrongPassphrase, "OPENSSH PRIVATE KEY")

	// 4. Encrypted private key with missing passphrase returns *remote.AuthError without leaking PEM.
	_, err = client.Exec(ctx, remote.Target{
		Host:               srv.host,
		Port:               srv.port,
		Username:           "deploy",
		AuthType:           remote.AuthTypePrivateKey,
		Secret:             encPEM,
		HostKeyFingerprint: fp,
	}, "echo hello")
	if !errors.As(err, &authErr) {
		t.Fatalf("missing passphrase error = %T (%v), want *remote.AuthError", err, err)
	}
	assertNoCredentialLeak(t, err.Error(), encPEM, goodPassphrase, "OPENSSH PRIVATE KEY")

	// 5. Wrong password returns *remote.AuthError without leaking password.
	_, err = client.Exec(ctx, remote.Target{
		Host:               srv.host,
		Port:               srv.port,
		Username:           "deploy",
		AuthType:           remote.AuthTypePassword,
		Secret:             wrongPassword,
		HostKeyFingerprint: fp,
	}, "echo hello")
	if !errors.As(err, &authErr) {
		t.Fatalf("wrong password error = %T (%v), want *remote.AuthError", err, err)
	}
	assertNoCredentialLeak(t, err.Error(), wrongPassword, "real-password")
}

func TestClient_FetchHostKeyReadsCurrentFingerprint(t *testing.T) {
	t.Parallel()

	srv := startTestSSHServer(t, "ops", "s3cr3t-password", nil)
	oldFP := srv.fingerprint()
	newFP := srv.rotateHostKey()
	if newFP == oldFP {
		t.Fatal("rotated host key unexpectedly equal to old key")
	}

	client := remotessh.NewClient()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	gotFP, err := client.FetchHostKey(ctx, remote.Target{
		Host:               srv.host,
		Port:               srv.port,
		Username:           "ops",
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
		srv := startTestSSHServer(t, "ops", "pass", nil)
		srv.setHandshakeDelay(500 * time.Millisecond)

		client := remotessh.NewClient()
		ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
		defer cancel()

		start := time.Now()
		_, err := client.Exec(ctx, remote.Target{
			Host:               srv.host,
			Port:               srv.port,
			Username:           "ops",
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
		srv := startTestSSHServer(t, "ops", "pass", nil)
		srv.setExecHandler(func(_ string) execResponse {
			return execResponse{
				stdout:   "late",
				exitCode: 0,
				delay:    500 * time.Millisecond,
			}
		})

		client := remotessh.NewClient()
		ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
		defer cancel()

		start := time.Now()
		_, err := client.Exec(ctx, remote.Target{
			Host:               srv.host,
			Port:               srv.port,
			Username:           "ops",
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
		srv := startTestSSHServer(t, "ops", "pass", nil)
		srv.setHandshakeDelay(500 * time.Millisecond)

		client := remotessh.NewClient()
		ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
		defer cancel()

		start := time.Now()
		_, err := client.FetchHostKey(ctx, remote.Target{
			Host:     srv.host,
			Port:     srv.port,
			Username: "ops",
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

	srv := startTestSSHServer(t, "ops", "pass", nil)
	srv.setExecHandler(func(_ string) execResponse {
		return execResponse{
			stdout:   "partial\n",
			stderr:   "boom\n",
			exitCode: 42,
		}
	})

	client := remotessh.NewClient()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	res, err := client.Exec(ctx, remote.Target{
		Host:               srv.host,
		Port:               srv.port,
		Username:           "ops",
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
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()

	_, err = client.Exec(ctx, remote.Target{
		Host:     host,
		Port:     port,
		Username: "ops",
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
