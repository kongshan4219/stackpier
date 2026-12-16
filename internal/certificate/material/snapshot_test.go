package material

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/kongshan4219/stackpier/internal/store"
)

func TestVerifyAndRebindOnlyMatchingSnapshot(t *testing.T) {
	ctx := t.Context()
	old := t.TempDir()
	db, err := store.Open(ctx, filepath.Join(old, "empty.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if used, e := Verify(ctx, db, old); used || e != nil {
		t.Fatalf("empty database: %v %v", used, e)
	}
	if _, err = os.Lstat(filepath.Join(old, master)); !os.IsNotExist(err) {
		t.Fatal("verification wrote a key")
	}
	s, ca, id := publisher(t)
	in := ca.input(t, 1, nil, nil)
	vid, err := s.Publish(ctx, operation(t, s, id), "acme", in)
	if err != nil {
		t.Fatal(err)
	}
	if used, e := Verify(ctx, s.db, s.data); !used || e != nil {
		t.Fatalf("source snapshot: %v %v", used, e)
	}
	copied := t.TempDir()
	for _, name := range []string{master, "cert"} {
		if err = copyTree(filepath.Join(s.data, name), filepath.Join(copied, name)); err != nil {
			t.Fatal(err)
		}
	}
	restored := New(s.db, copied)
	if _, _, e := restored.Inspect(ctx, id, "example.com"); e == nil {
		t.Fatal("ordinary startup accepted replaced directory")
	}
	if _, e := VerifyCurrent(ctx, s.db, copied); e == nil {
		t.Fatal("accepted an unbound directory as the live source")
	}
	if err = Rebind(ctx, s.db, copied); err != nil {
		t.Fatal(err)
	}
	if err = Rebind(ctx, s.db, copied); err != nil {
		t.Fatal(err)
	}
	assertPublished(t, restored, id, vid, in)
	path := restored.Paths("example.com").PrivateKey
	if err = os.WriteFile(path, []byte("wrong"), 0600); err != nil {
		t.Fatal(err)
	}
	if err = Rebind(ctx, s.db, copied); err == nil {
		t.Fatal("accepted tampered copy")
	}
	if err = os.Remove(filepath.Join(copied, master)); err != nil {
		t.Fatal(err)
	}
	if _, e := Verify(ctx, s.db, copied); e == nil {
		t.Fatal("accepted missing key")
	}
}

func copyTree(src, dst string) error {
	st, err := os.Stat(src)
	if err != nil {
		return err
	}
	if !st.IsDir() {
		b, e := os.ReadFile(src)
		if e != nil {
			return e
		}
		return os.WriteFile(dst, b, st.Mode().Perm())
	}
	if err = os.Mkdir(dst, st.Mode().Perm()); err != nil {
		return err
	}
	entries, err := os.ReadDir(src)
	if err != nil {
		return err
	}
	for _, e := range entries {
		if err = copyTree(filepath.Join(src, e.Name()), filepath.Join(dst, e.Name())); err != nil {
			return err
		}
	}
	return nil
}
