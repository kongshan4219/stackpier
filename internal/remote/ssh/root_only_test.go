package ssh_test

import (
	"context"
	"github.com/kongshan4219/stackpier/internal/remote"
	remotessh "github.com/kongshan4219/stackpier/internal/remote/ssh"
	"strings"
	"testing"
)

func TestRootOnlyRejectsNonRootBeforeDial(t *testing.T) {
	s := startTestSSHServer(t, "deploy", "pass", nil)
	client := remotessh.NewClient()
	defer client.Close()
	target := remote.Target{Host: s.host, Port: s.port, Username: "deploy", AuthType: remote.AuthTypePassword, Secret: "pass", HostKeyFingerprint: s.fingerprint()}
	if _, err := client.Exec(context.Background(), target, "echo hello"); err == nil {
		t.Fatal("non-root execution accepted")
	}
	if s.AcceptCount() != 0 {
		t.Fatal("invalid username reached SSH server")
	}
}

func TestRootOnlyUIDAndSFTP(t *testing.T) {
	srv := startTestSSHServer(t, "root", "pass", nil)
	srv.mu.Lock()
	srv.identityUID = "1000"
	srv.mu.Unlock()
	c := remotessh.NewClient()
	defer c.Close()
	target := remote.Target{Host: srv.host, Port: srv.port, Username: "root", AuthType: remote.AuthTypePassword, Secret: "pass", HostKeyFingerprint: srv.fingerprint()}
	if _, err := c.Exec(t.Context(), target, "echo hello"); err == nil {
		t.Fatal("non-root UID accepted")
	}
	if err := c.Upload(t.Context(), target, "/unused", strings.NewReader("data")); err == nil {
		t.Fatal("non-root UID allowed SFTP")
	}
	if srv.execCount.Load() != 0 {
		t.Fatal("business command executed")
	}
}
