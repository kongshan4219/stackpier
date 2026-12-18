package backup

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/google/uuid"
)

func TestLibraryRefusesUndeclaredStagedFiles(t *testing.T) {
	db, cfg := libraryFixture(t)
	ctx := t.Context()
	l, err := OpenLibrary(ctx, db, cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	r := sampleSource("", uuid.NewString(), uuid.NewString())
	dir := filepath.Join(cfg.WorkloadBackupDir, ".staging", r.AttemptID, "payload")
	if err = os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(filepath.Join(dir, "foreign"), []byte("unrelated"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err = sampleSave(ctx, l, r, "data"); err == nil {
		t.Fatal("published unlisted data")
	}
}

func TestLibraryReconcileRechecksIndexedBytes(t *testing.T) {
	db, cfg := libraryFixture(t)
	ctx := t.Context()
	l, err := OpenLibrary(ctx, db, cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	r, err := sampleSave(ctx, l, sampleSource("", uuid.NewString(), uuid.NewString()), "data")
	if err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(filepath.Join(cfg.WorkloadBackupDir, r.Objects[0].Path, "payload", "all_databases.sql"), []byte("FAKE"), 0600); err != nil {
		t.Fatal(err)
	}
	preview := l.PreviewReconcile(ctx)
	op, err := l.Reconcile(ctx, preview["confirm_token"].(string))
	if err != nil {
		t.Fatal(err)
	}
	result := waitLibrary(t, l, op)
	current, e := l.Record(ctx, r.ID)
	if e != nil || current.Status != "quarantined" || result.Status == "succeeded" {
		t.Fatal("damaged object was still trusted", current.Status, result.Status, e)
	}
}

func TestLibraryJournalGapFreezesAdmission(t *testing.T) {
	db, cfg := libraryFixture(t)
	ctx := t.Context()
	l, err := OpenLibrary(ctx, db, cfg)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = sampleSave(ctx, l, sampleSource("", uuid.NewString(), uuid.NewString()), "data"); err != nil {
		t.Fatal(err)
	}
	if err = l.Close(); err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(cfg.WorkloadBackupDir, "journal")
	entries, err := os.ReadDir(dir)
	if err != nil || len(entries) != 2 {
		t.Fatal(err)
	}
	if err = os.Remove(filepath.Join(dir, entries[0].Name())); err != nil {
		t.Fatal(err)
	}
	l, err = OpenLibrary(ctx, db, cfg)
	if l == nil {
		t.Fatalf("OpenLibrary returned no diagnostic handle: %v", err)
	}
	defer l.Close()
	if err == nil || l.Ready() == nil || libraryReason(err) != "reconciliation_required" {
		t.Fatal("missing journal entry did not restrict writes")
	}
}
