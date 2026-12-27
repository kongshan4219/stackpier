package ssh_test

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"strings"
	"testing"
	"time"

	"github.com/kongshan4219/stackpier/internal/remote"
	remotessh "github.com/kongshan4219/stackpier/internal/remote/ssh"
	gossh "golang.org/x/crypto/ssh"
)

// Accept a single loopback SSH session. Reply to each line as it arrives;
// neither stacking stdin up-front nor a merged stdout/stderr pipe can pass.
func TestExecDuplexInteractive(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	signer, _ := generateTestSigner(t)
	cfg := &gossh.ServerConfig{NoClientAuth: true}
	cfg.AddHostKey(signer)
	done := make(chan error, 1)
	go func() { done <- serveDuplex(ln, cfg) }()
	client := remotessh.NewClient()
	defer client.Close()
	target := remote.Target{Host: "127.0.0.1", Port: ln.Addr().(*net.TCPAddr).Port, Username: "root", AuthType: remote.AuthTypePassword, Secret: "test", HostKeyFingerprint: gossh.FingerprintSHA256(signer.PublicKey())}
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	err = client.ExecDuplex(ctx, target, "relay", func(stream io.ReadWriter) error {
		r := bufio.NewReader(stream)
		for _, msg := range []string{"first\n", "second\n"} {
			if _, err := io.WriteString(stream, msg); err != nil {
				return err
			}
			got, err := r.ReadString('\n')
			if err != nil || got != "echo "+msg {
				return fmt.Errorf("bad duplex reply %q: %v", got, err)
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := <-done; err != nil {
		t.Fatal(err)
	}
}

func serveDuplex(ln net.Listener, cfg *gossh.ServerConfig) error {
	c, err := ln.Accept()
	if err != nil {
		return err
	}
	defer c.Close()
	_ = c.SetDeadline(time.Now().Add(5 * time.Second))
	conn, channels, requests, err := gossh.NewServerConn(c, cfg)
	if err != nil {
		return err
	}
	defer conn.Close()
	go gossh.DiscardRequests(requests)
	identity, ok := <-channels
	if !ok {
		return errors.New("missing identity session")
	}
	ic, ir, err := identity.Accept()
	if err != nil {
		return err
	}
	reqIdentity := <-ir
	if reqIdentity == nil {
		return errors.New("missing identity request")
	}
	_ = reqIdentity.Reply(true, nil)
	_, _ = io.WriteString(ic, "0\n")
	_, _ = ic.SendRequest("exit-status", false, gossh.Marshal(struct{ Status uint32 }{0}))
	_ = ic.Close()
	incoming, ok := <-channels
	if !ok || incoming.ChannelType() != "session" {
		return errors.New("missing session")
	}
	ch, reqs, err := incoming.Accept()
	if err != nil {
		return err
	}
	defer ch.Close()
	req := <-reqs
	var payload struct{ Command string }
	if req == nil || req.Type != "exec" || gossh.Unmarshal(req.Payload, &payload) != nil || payload.Command != "relay" {
		return errors.New("unexpected exec")
	}
	if err := req.Reply(true, nil); err != nil {
		return err
	}
	go gossh.DiscardRequests(reqs)
	s := bufio.NewScanner(ch)
	for s.Scan() {
		if _, err := io.WriteString(ch.Stderr(), "PRIVATE\n"); err != nil {
			return err
		}
		if _, err := fmt.Fprintln(ch, "echo "+s.Text()); err != nil {
			return err
		}
	}
	if err := s.Err(); err != nil {
		return err
	}
	_, err = ch.SendRequest("exit-status", false, gossh.Marshal(struct{ Status uint32 }{0}))
	return err
}

func TestExecDuplexCancellationJoinsCallback(t *testing.T) {
	srv, client, target := setupTransport(t)
	release := make(chan struct{})
	defer close(release)
	srv.setExecHandler(func(string) execResponse { return execResponse{beforeExit: func() { <-release }} })
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	joined := false
	err := client.ExecDuplex(ctx, target, "wait", func(stream io.ReadWriter) error {
		defer func() { joined = true }()
		cancel()
		_, err := stream.Read(make([]byte, 1))
		return err
	})
	if !errors.Is(err, context.Canceled) || !joined || srv.execCount.Load() != 1 {
		t.Fatalf("cancel: %v, joined=%t, execs=%d", err, joined, srv.execCount.Load())
	}
}

func TestExecDuplexHostKeyVetoAndExit(t *testing.T) {
	srv, client, target := setupTransport(t)
	bad := target
	bad.HostKeyFingerprint = "SHA256:wrong"
	err := client.ExecDuplex(t.Context(), bad, "relay", func(io.ReadWriter) error { t.Error("called after veto"); return nil })
	var veto *remote.HostKeyMismatchError
	if !errors.As(err, &veto) || srv.execCount.Load() != 0 {
		t.Fatalf("host key veto: %v", err)
	}
	srv.setExecHandler(func(string) execResponse { return execResponse{stderr: "PRIVATE", exitCode: 1} })
	err = client.ExecDuplex(t.Context(), target, "relay", func(io.ReadWriter) error { return nil })
	if err == nil || strings.Contains(err.Error(), "PRIVATE") || srv.execCount.Load() != 1 {
		t.Fatalf("exit: %v", err)
	}
}
