package material

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"time"

	"github.com/google/uuid"
)

// Used only to exercise recovery and SQL on platforms without renameat2.
// All Linux tests exercise the real kernel operation.
func testSwitch(from *directory, src string, to *directory, dst string, exchange bool) error {
	a, b := filepath.Join(from.Name(), src), filepath.Join(to.Name(), dst)
	if !exchange {
		if _, err := os.Lstat(b); err == nil {
			return os.ErrExist
		}
		return os.Rename(a, b)
	}
	tmp := a + ".swap"
	if err := os.Rename(a, tmp); err != nil {
		return err
	}
	if err := os.Rename(b, a); err != nil {
		return err
	}
	return os.Rename(tmp, b)
}

func publisher(t *testing.T) (*Store, authority, string) {
	s := setup(t)
	ca := testCA(t, s)
	if runtime.GOOS != "linux" {
		if s.Supported() == nil {
			t.Fatal("published without Linux")
		}
		s.switchDir = testSwitch
		s.supportErr = nil
	}
	id := uuid.NewString()
	if _, err := s.db.Exec(`INSERT INTO certificates(id,name,directory_name,source,auto_renew,created_at,updated_at) VALUES(?,'site','example.com','acme',1,'','')`, id); err != nil {
		t.Fatal(err)
	}
	return s, ca, id
}

func operation(t *testing.T, s *Store, id string) Operation {
	t.Helper()
	_, identity, err := s.Inspect(t.Context(), id, "example.com")
	if err != nil {
		t.Fatal(err)
	}
	op := Operation{RunID: uuid.NewString(), CertificateID: id, Directory: "example.com", Identity: identity, Domains: []string{"example.com", "*.example.com"}}
	if err = s.db.QueryRow("SELECT revision FROM certificates WHERE id=?", id).Scan(&op.Revision); err != nil {
		t.Fatal(err)
	}
	if _, err = s.db.Exec(`UPDATE certificate_runs SET status='succeeded';`); err != nil {
		t.Fatal(err)
	}
	if _, err = s.db.Exec(`INSERT INTO certificate_runs(id,action,trigger,status,stage,certificate_id,created_at,updated_at) VALUES(?,'publish','manual','running','publish',?,'','')`, op.RunID, id); err != nil {
		t.Fatal(err)
	}
	return op
}

func assertPublished(t *testing.T, s *Store, id, versionID string, expected Input) {
	t.Helper()
	state, _, err := s.Inspect(t.Context(), id, "example.com")
	if state != "consistent" || err != nil {
		t.Fatalf("directory: %s %v", state, err)
	}
	paths := s.Paths("example.com")
	pub, e := os.ReadFile(paths.Fullchain)
	if e != nil || string(pub) != expected.CertPEM+expected.ChainPEM {
		t.Fatal("unexpected published chain")
	}
	key, e := os.ReadFile(paths.PrivateKey)
	if e != nil || string(key) != expected.PrivateKeyPEM {
		t.Fatal("unexpected published private key")
	}
	chain, e := s.Fullchain(t.Context(), id, versionID)
	if e != nil || !bytes.Equal(chain, pub) {
		t.Fatal("public download")
	}
	if _, e = s.Fullchain(t.Context(), uuid.NewString(), versionID); !errors.Is(e, sql.ErrNoRows) {
		t.Fatal("cross-certificate download")
	}
}

func TestPublishRestoreRetentionAndRemoval(t *testing.T) {
	s, ca, id := publisher(t)
	ctx := t.Context()
	in := ca.input(t, 1, nil, nil)
	first, err := s.Publish(ctx, operation(t, s, id), "acme", in)
	if err != nil {
		t.Fatal(err)
	}
	assertPublished(t, s, id, first, in)
	if same, e := s.Publish(ctx, operation(t, s, id), "import", in); e != nil || same != first {
		t.Fatalf("duplicate: %q %v", same, e)
	}
	for i := 2; i <= 5; i++ {
		if _, err = s.Publish(ctx, operation(t, s, id), "import", ca.input(t, i, nil, nil)); err != nil {
			t.Fatal(err)
		}
	}
	versions, err := s.Versions(ctx, id, []string{"example.com"})
	if err != nil || len(versions) != 5 || versions[0].Number != 5 || len(versions[2].ProtectedReasons) == 0 || len(versions[3].ProtectedReasons) != 0 || !versions[4].CanRestore {
		t.Fatalf("versions %+v %v", versions, err)
	}
	if e := s.DeleteVersion(ctx, operation(t, s, id), versions[2].ID); !errors.Is(e, ErrProtected) {
		t.Fatalf("recent version deletion: %v", e)
	}
	if err = s.DeleteVersion(ctx, operation(t, s, id), versions[3].ID); err != nil {
		t.Fatal(err)
	}
	if _, err = s.Restore(ctx, operation(t, s, id), first); err != nil {
		t.Fatal(err)
	}
	assertPublished(t, s, id, first, in)
	var auto bool
	if err = s.db.QueryRow("SELECT auto_renew FROM certificates WHERE id=?", id).Scan(&auto); err != nil || auto {
		t.Fatalf("restore did not pause: %v", err)
	}
	if err = s.DeleteVersion(ctx, operation(t, s, id), first); !errors.Is(err, ErrProtected) {
		t.Fatal("removed current")
	}
	op := operation(t, s, id)
	op.Domains = []string{"other.example.org"}
	if _, e := s.Restore(ctx, op, versions[1].ID); e == nil {
		t.Fatal("restored mismatched SAN")
	}
	s.Now = func() time.Time { return ca.now.Add(32 * 24 * time.Hour) }
	if _, e := s.Restore(ctx, operation(t, s, id), versions[1].ID); e == nil {
		t.Fatal("restored expired version")
	}
	if err = s.Delete(ctx, operation(t, s, id)); err != nil {
		t.Fatal(err)
	}
	if _, e := os.Lstat(s.Paths("example.com").Directory); !os.IsNotExist(e) {
		t.Fatal("current present after removal")
	}
	if _, e := os.Lstat(filepath.Join(s.data, "cert", history, id)); !os.IsNotExist(e) {
		t.Fatal("history present after removal")
	}
	if _, _, e := s.Inspect(ctx, "", "example.com"); e != nil {
		t.Fatalf("name not released: %v", e)
	}
}

func TestRejectUnknownDirectory(t *testing.T) {
	s, _, id := publisher(t)
	path := s.Paths("example.com").Directory
	if err := os.Mkdir(path, 0700); err != nil {
		t.Fatal(err)
	}
	if _, _, e := s.Inspect(context.Background(), id, "example.com"); e == nil {
		t.Fatal("pre-existing directory claimed")
	}
}
