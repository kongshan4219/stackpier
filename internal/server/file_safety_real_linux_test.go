//go:build linux

package server

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/kongshan4219/stackpier/internal/apperr"
	"github.com/kongshan4219/stackpier/internal/remote"
	remotessh "github.com/kongshan4219/stackpier/internal/remote/ssh"
	"github.com/kongshan4219/stackpier/internal/store"
	"github.com/pkg/sftp"
	gossh "golang.org/x/crypto/ssh"
)

type failFileCleanupSSH struct {
	*remotessh.Client
	failAt, calls int
}

func (s *failFileCleanupSSH) WithSFTP(ctx context.Context, target remote.Target, fn func(*sftp.Client) error) error {
	s.calls++
	if s.calls == s.failAt {
		return &remote.ConnectError{Message: "injected cleanup channel unavailable", Err: io.ErrUnexpectedEOF}
	}
	return s.Client.WithSFTP(ctx, target, fn)
}

type cancelledFileReader struct {
	cancel context.CancelFunc
	sent   bool
}

func (r *cancelledFileReader) Read(p []byte) (int, error) {
	if !r.sent {
		r.sent = true
		return copy(p, bytes.Repeat([]byte("x"), 1024)), nil
	}
	r.cancel()
	return 0, context.Canceled
}

// Opt-in: run on an isolated Linux test VM as root. The existing SSH daemon
// is used only on loopback and its presented host key must match a local
// public key. No credentials, existing services, or host config are changed.
func TestFileSafetyRealRootSSH(t *testing.T) {
	secret := os.Getenv("STACKPIER_FILE_TEST_SSH_SECRET")
	if secret == "" || os.Geteuid() != 0 {
		t.Skip("requires isolated root Linux VM and STACKPIER_FILE_TEST_SSH_SECRET")
	}
	ctx := t.Context()
	root, err := os.MkdirTemp("/var/tmp", "stackpier-file-safety-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := os.RemoveAll(root); err != nil {
			t.Error(err)
		}
	})
	remoteClient := remotessh.NewClient()
	t.Cleanup(func() { _ = remoteClient.Close() })
	target := remote.Target{Host: "127.0.0.1", Port: 22, Username: "root", AuthType: remote.AuthTypePassword, Secret: secret}
	key, err := remoteClient.FetchHostKey(ctx, target)
	if err != nil {
		t.Fatal(err)
	}
	publicKeys, _ := filepath.Glob("/etc/ssh/ssh_host_*_key.pub")
	trusted := false
	for _, name := range publicKeys {
		data, e := os.ReadFile(name)
		if e == nil {
			pk, _, _, _, e := gossh.ParseAuthorizedKey(data)
			if e == nil && gossh.FingerprintSHA256(pk) == key {
				trusted = true
			}
		}
	}
	if !trusted {
		t.Fatal("loopback SSH host identity not verified")
	}
	db, err := store.Open(ctx, filepath.Join(root, "index.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	if _, err = db.Exec(`INSERT INTO servers(id,name,host,port,username,auth_type,ssh_secret,host_key_fingerprint,managed_root,status,created_at,updated_at) VALUES('file-test','file test','127.0.0.1',22,'root','password',?, ?, ?, 'unknown','now','now')`, secret, key, root); err != nil {
		t.Fatal(err)
	}
	repo := NewRepository(db)
	transport := &failFileCleanupSSH{Client: remoteClient}
	journal := filepath.Join(root, "receipts")
	newService := func() *Service {
		s := NewService(repo, transport, 30, 10, nil)
		if err := s.ConfigureFileStaging(journal); err != nil {
			t.Fatal(err)
		}
		return s
	}
	svc := newService()
	targetDir := filepath.Join(root, "target")
	if err = os.Mkdir(targetDir, 0700); err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(targetDir, "file.txt")
	if err = os.WriteFile(file, []byte("old"), 0600); err != nil {
		t.Fatal(err)
	}
	call := func(c context.Context, act string, in FileRequest, body io.Reader) (any, error) {
		return svc.Files(c, "file-test", act, in, body, nil)
	}
	prepare := func(in FileRequest) filePlan {
		t.Helper()
		v, e := call(ctx, "prepare", in, nil)
		if e != nil {
			t.Fatal(e)
		}
		return v.(filePlan)
	}
	code := func(e error, want int) {
		t.Helper()
		var ae *apperr.AppError
		if !errors.As(e, &ae) || ae.Status != want {
			t.Fatalf("wanted HTTP %d, got %v", want, e)
		}
	}
	assertContent := func(want string) {
		t.Helper()
		b, e := os.ReadFile(file)
		if e != nil || string(b) != want {
			t.Fatalf("unexpected file %q (%v)", b, e)
		}
	}
	stages := func() []string {
		t.Helper()
		v, e := filepath.Glob(filepath.Join(targetDir, ".stackpier-*"))
		if e != nil {
			t.Fatal(e)
		}
		return v
	}
	t.Run("unsafe parent rejected before root write", func(t *testing.T) {
		unsafe := filepath.Join(root, "unsafe")
		if err := os.Mkdir(unsafe, 0777); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(unsafe, 0777); err != nil {
			t.Fatal(err)
		}
		_, e := call(ctx, "prepare", FileRequest{Action: "create", Path: filepath.Join(unsafe, "new")}, nil)
		code(e, 400)
		alias := filepath.Join(root, "alias")
		if err := os.Symlink(targetDir, alias); err != nil {
			t.Fatal(err)
		}
		_, e = call(ctx, "prepare", FileRequest{Action: "create", Path: filepath.Join(alias, "new")}, nil)
		code(e, 400)
		if _, e = call(ctx, "list", FileRequest{Path: unsafe}, nil); e != nil {
			t.Fatal(e)
		}
	})
	t.Run("nested edit invalidates delete", func(t *testing.T) {
		tree := filepath.Join(root, "tree")
		sub := filepath.Join(tree, "nested")
		if e := os.MkdirAll(sub, 0700); e != nil {
			t.Fatal(e)
		}
		leaf := filepath.Join(sub, "leaf")
		if e := os.WriteFile(leaf, []byte("one"), 0600); e != nil {
			t.Fatal(e)
		}
		plan := prepare(FileRequest{Action: "delete", Path: tree})
		if e := os.WriteFile(leaf, []byte("two"), 0600); e != nil {
			t.Fatal(e)
		}
		_, e := call(ctx, "commit", FileRequest{OperationID: plan.OperationID}, nil)
		code(e, 409)
		if b, e := os.ReadFile(leaf); e != nil || string(b) != "two" {
			t.Fatal("changed data was removed", e)
		}
		plan = prepare(FileRequest{Action: "delete", Path: tree})
		if _, e = call(ctx, "commit", FileRequest{OperationID: plan.OperationID}, nil); e != nil {
			t.Fatal(e)
		}
		if _, e = os.Stat(tree); !os.IsNotExist(e) {
			t.Fatal("confirmed tree not deleted", e)
		}
	})
	t.Run("cancel uses fresh context and keeps old target", func(t *testing.T) {
		p := prepare(FileRequest{Action: "upload", Path: file, Size: 4096})
		c, cancel := context.WithCancel(ctx)
		defer cancel()
		if _, e := call(c, "upload", FileRequest{OperationID: p.OperationID}, &cancelledFileReader{cancel: cancel}); e == nil {
			t.Fatal("canceled upload succeeded")
		}
		assertContent("old")
		if len(stages()) != 0 {
			t.Fatal("stage leaked", stages())
		}
	})
	t.Run("cleanup receipt survives restart and retries exact stage", func(t *testing.T) {
		p := prepare(FileRequest{Action: "upload", Path: file, Size: 3})
		transport.failAt = transport.calls + 2 // upload session then cleanup session
		_, e := call(ctx, "upload", FileRequest{OperationID: p.OperationID}, strings.NewReader("new"))
		var ae *apperr.AppError
		if !errors.As(e, &ae) || ae.Code != "FILE_CLEANUP_PENDING" {
			t.Fatalf("want cleanup pending: %v", e)
		}
		assertContent("new")
		if len(stages()) != 1 {
			t.Fatal(stages())
		}
		svc = newService() // discard in-memory operations, retain receipt only
		if _, e = call(ctx, "list", FileRequest{Path: targetDir}, nil); e != nil {
			t.Fatal(e)
		}
		if len(stages()) != 0 {
			t.Fatal("restart cleanup did not converge", stages())
		}
		assertContent("new")
		if got, _ := os.ReadDir(journal); len(got) != 0 {
			t.Fatal("journal not cleared")
		}
	})
}
