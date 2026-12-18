package material

import (
	"bytes"
	"crypto/x509"
	"os"
	"path/filepath"
	"testing"

	"github.com/google/uuid"
	"github.com/kongshan4219/stackpier/internal/store"
)

func setup(t *testing.T) *Store {
	t.Helper()
	dir := t.TempDir()
	db, err := store.Open(t.Context(), filepath.Join(dir, "data.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	s := New(db, dir)
	if err = s.Initialize(); err != nil {
		t.Fatal(err)
	}
	return s
}

func TestVaultBindingAndLoss(t *testing.T) {
	s := setup(t)
	id := uuid.NewString()
	plain := []byte("TOKEN-FAKE-NEVER-LOG")
	enc, err := s.Seal("token", id, plain)
	if err != nil || bytes.Contains(enc, plain) {
		t.Fatal("secret not protected")
	}
	if _, err = s.Open("account", id, enc); err == nil {
		t.Fatal("cross purpose decryption")
	}
	if _, err = s.Open("token", uuid.NewString(), enc); err == nil {
		t.Fatal("cross identity decryption")
	}
	if err = s.SaveKey("account", id, plain); err != nil {
		t.Fatal(err)
	}
	if err = s.SaveKey("account", id, []byte("other")); err == nil {
		t.Fatal("key replaced")
	}
	if _, err = s.LoadKey("order", id); err == nil {
		t.Fatal("wrong key")
	}
	if err = s.SaveKey("order", "../x", plain); err == nil {
		t.Fatal("unsafe name")
	}
	if err = s.SaveKey("order", id, plain); err != nil {
		t.Fatal(err)
	}
	if err = s.DeleteKey("order", id); err != nil {
		t.Fatal(err)
	}
	if b, err := s.LoadKey("account", id); err != nil || !bytes.Equal(b, plain) {
		t.Fatal("wrong key after order cleanup")
	}
	path := filepath.Join(s.data, ".certificate.key")
	saved, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(path, bytes.Repeat([]byte{1}, len(saved)), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err = s.Seal("token", id, plain); err == nil {
		t.Fatal("changed key accepted")
	}
	if err = os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if err = New(s.db, s.data).Initialize(); err == nil {
		t.Fatal("lost key recreated")
	}
	if _, err = os.Lstat(path); !os.IsNotExist(err) {
		t.Fatal("key unexpectedly created")
	}
	if err = os.WriteFile(path, saved, 0600); err != nil {
		t.Fatal(err)
	}
	s = New(s.db, s.data)
	if err = s.Initialize(); err != nil {
		t.Fatal(err)
	}
	if b, err := s.Open("token", id, enc); err != nil || !bytes.Equal(b, plain) {
		t.Fatal("reopen failed")
	}
	if err = os.Link(path, path+"-link"); err != nil {
		t.Skip(err)
	}
	if _, err = s.Open("token", id, enc); err == nil {
		t.Fatal("unexpected hardlink")
	}
}

func TestPublicRootSelection(t *testing.T) {
	dir := t.TempDir()
	ca := testCA(t, New(nil, dir))
	if err := os.Mkdir(filepath.Join(dir, "mozilla"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "mozilla", "test.crt"), []byte(pemCert(ca.ca)), 0644); err != nil {
		t.Fatal(err)
	}
	pool := mozillaRoots(dir, []byte("#test\n!mozilla/test.crt\nmozilla/../mozilla/test.crt\n"))
	if !pool.Equal(x509.NewCertPool()) {
		t.Fatal("disabled roots")
	}
	pool = mozillaRoots(dir, []byte("mozilla/test.crt\n"))
	if !pool.Equal(func() *x509.CertPool { p := x509.NewCertPool(); p.AddCert(ca.ca); return p }()) {
		t.Fatal("missing enabled root")
	}
}
