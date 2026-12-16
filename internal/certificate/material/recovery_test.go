package material

import (
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/google/uuid"
)

func TestFinalCheckDoesNotCommitModifiedDirectory(t *testing.T) {
	s, ca, id := publisher(t)
	ctx := t.Context()
	first, err := s.Publish(ctx, operation(t, s, id), "acme", ca.input(t, 1, nil, nil))
	if err != nil {
		t.Fatal(err)
	}
	next := operation(t, s, id)
	s.checkpoint = func(stage string) error {
		if stage == "confirm" {
			return os.WriteFile(s.Paths(next.Directory).Chain, []byte("foreign content"), 0644)
		}
		return nil
	}
	if _, err = s.Publish(ctx, next, "acme", ca.input(t, 2, nil, nil)); !errors.Is(err, ErrUnknown) {
		t.Fatalf("unexpected result: %v", err)
	}
	state, err := s.resource(ctx, id)
	if err != nil || state.current != first || state.pending == "" {
		t.Fatalf("pointer changed without a complete candidate: %+v %v", state, err)
	}
}

func TestReconcileOnlyKnownFileIdentities(t *testing.T) {
	s, ca, id := publisher(t)
	ctx := t.Context()
	old := ca.input(t, 1, nil, nil)
	first, err := s.Publish(ctx, operation(t, s, id), "acme", old)
	if err != nil {
		t.Fatal(err)
	}
	second := ca.input(t, 2, nil, nil)
	target := operation(t, s, id)
	failure := errors.New("interruption")
	s.checkpoint = func(stage string) error {
		if stage == "exchange" {
			return failure
		}
		return nil
	}
	if _, err = s.Publish(ctx, target, "acme", second); !errors.Is(err, failure) {
		t.Fatalf("checkpoint %v", err)
	}
	if c, _ := s.resource(ctx, id); c.current != first || c.pending == "" {
		t.Fatal("lost pending material")
	}
	s.checkpoint = nil
	dir := s.Paths("example.com").Directory
	if err = os.Rename(dir, dir+".saved"); err != nil {
		t.Fatal(err)
	}
	if err = copyTree(dir+".saved", dir); err != nil {
		t.Fatal(err)
	}
	if _, err = s.Recover(ctx, target.RunID); !errors.Is(err, ErrUnknown) {
		t.Fatalf("adopted replacement %v", err)
	}
	if err = os.Rename(dir, dir+".unrelated"); err != nil {
		t.Fatal(err)
	}
	if err = os.Rename(dir+".saved", dir); err != nil {
		t.Fatal(err)
	}
	secondID, e := s.Recover(ctx, target.RunID)
	if e != nil {
		t.Fatal(e)
	}
	assertPublished(t, s, id, secondID, second)
	restore := operation(t, s, id)
	s.checkpoint = func(stage string) error {
		if stage == "confirm" {
			return failure
		}
		return nil
	}
	if _, err = s.Restore(ctx, restore, first); !errors.Is(err, failure) {
		t.Fatalf("restore checkpoint: %v", err)
	}
	s.checkpoint = nil
	if _, err = s.Recover(ctx, restore.RunID); err != nil {
		t.Fatal(err)
	}
	if c, _ := s.resource(ctx, id); c.current != first || c.revision != restore.Revision+1 {
		t.Fatal("restored pointer or revision wrong")
	}
	remove := operation(t, s, id)
	s.checkpoint = func(stage string) error {
		if stage == "remove_version" {
			return failure
		}
		return nil
	}
	if err = s.Delete(ctx, remove); !errors.Is(err, failure) {
		t.Fatal(err)
	}
	if err = os.Rename(dir+".unrelated", dir); err != nil {
		t.Fatal(err)
	}
	if _, err = s.Recover(ctx, remove.RunID); !errors.Is(err, ErrUnknown) {
		t.Fatalf("cleared foreign directory %v", err)
	}
	if _, _, err = s.Inspect(ctx, "", "example.com"); err == nil {
		t.Fatal("name released too soon")
	}
	if err = os.Rename(dir, dir+".unrelated"); err != nil {
		t.Fatal(err)
	}
	s.checkpoint = nil
	if _, err = s.Recover(ctx, remove.RunID); err != nil {
		t.Fatal(err)
	}
}

func TestRejectDriftAndUnresolvedChallenges(t *testing.T) {
	s, ca, id := publisher(t)
	ctx := t.Context()
	op := operation(t, s, id)
	_, err := s.Publish(ctx, op, "acme", ca.input(t, 1, nil, nil))
	if err != nil {
		t.Fatal(err)
	}
	next := operation(t, s, id)
	path := s.Paths("example.com").PrivateKey
	if err = os.Link(path, path+".copy"); err != nil {
		t.Fatal(err)
	}
	if _, _, err = s.Inspect(ctx, id, "example.com"); err == nil {
		t.Fatal("accepted extra file")
	}
	if err = os.Remove(path + ".copy"); err != nil {
		t.Fatal(err)
	}
	if runtime.GOOS == "linux" {
		if err = os.Chmod(path, 0644); err != nil {
			t.Fatal(err)
		}
		if _, _, err = s.Inspect(ctx, id, "example.com"); err == nil {
			t.Fatal("accepted insecure permissions")
		}
		if err = os.Chmod(path, 0600); err != nil {
			t.Fatal(err)
		}
	}
	oid := uuid.NewString()
	if _, err = s.db.Exec(`INSERT INTO certificate_orders(id,run_id,environment,status,created_at,updated_at) VALUES(?,?,'production','completed','','')`, oid, op.RunID); err != nil {
		t.Fatal(err)
	}
	if _, err = s.db.Exec(`INSERT INTO certificate_challenges(id,order_id,credential_revision,zone_id,txt_name,status,created_at,updated_at) VALUES(?,?,1,'z','name','pending','','')`, uuid.NewString(), oid); err != nil {
		t.Fatal(err)
	}
	if err = s.Delete(ctx, next); !errors.Is(err, ErrProtected) {
		t.Fatalf("unresolved TXT: %v", err)
	}
	if err = os.WriteFile(filepath.Join(s.data, "cert", history, id, "foreign"), nil, 0600); err != nil {
		t.Fatal(err)
	}
	if _, err = s.db.Exec("UPDATE certificate_challenges SET status='completed'"); err != nil {
		t.Fatal(err)
	}
	if err = s.Delete(ctx, next); err == nil {
		t.Fatal("removed unknown file")
	}
	if _, err = os.Stat(path); err != nil {
		t.Fatal("lost current before checking scope")
	}
}
