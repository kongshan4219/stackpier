package backup

import (
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
)

func sampleSource(plan, batch, workload string) Record {
	now := time.Now().UTC()
	return Record{AttemptID: uuid.NewString(), SourceKind: "workload", PlanID: plan, BatchID: batch, WorkloadID: workload, ServerID: uuid.NewString(), TemplateID: uuid.NewString(), Version: 1, DeployedRevision: 1, FormatID: "mysql-full-sql", FormatVersion: 1, ContentMode: "data", MethodID: "full", DataAt: &now}
}

func sampleData(s string) []Entry {
	return []Entry{{Path: "all_databases.sql", Type: "file", Size: int64(len(s)), SHA256: libraryDigest([]byte(s))}}
}

func sampleSave(ctx context.Context, l *Library, r Record, s string) (*Record, error) {
	return l.Save(ctx, r, sampleData(s), nil, func(_ string, _ int, w io.Writer) error { _, err := io.WriteString(w, s); return err })
}

func readSample(t *testing.T, l *Library, id, expected string) {
	t.Helper()
	r, err := l.Open(t.Context(), id)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	f, err := r.OpenFile("payload", "all_databases.sql")
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	b, err := io.ReadAll(f)
	if err != nil || string(b) != expected {
		t.Fatalf("read=%q err=%v", b, err)
	}
}

func TestLibraryPublishesExactlyOnce(t *testing.T) {
	db, cfg := libraryFixture(t)
	ctx := t.Context()
	l, err := OpenLibrary(ctx, db, cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	source := sampleSource("", uuid.NewString(), uuid.NewString())
	content := "SELECT 'SECRET';"
	n := 0
	fetch := func(section string, i int, w io.Writer) error {
		n++
		if n == 1 {
			io.WriteString(w, content[:5])
			return errors.New("disconnected")
		}
		_, err := io.WriteString(w, content)
		return err
	}
	entries := sampleData(content)
	if _, err = l.Save(ctx, source, entries, nil, fetch); err == nil {
		t.Fatal("accepted partial file")
	}
	r, err := l.Save(ctx, source, entries, nil, fetch)
	if err != nil {
		t.Fatal(err)
	}
	if r2, e := l.Save(ctx, source, entries, nil, fetch); e != nil || r2.ID != r.ID || n != 2 {
		t.Fatalf("duplicate attempt %v %v %d", r2, e, n)
	}
	if _, e := sampleSave(ctx, l, source, "DIFFERENT"); e == nil {
		t.Fatal("changed attempt")
	}
	readSample(t, l, r.ID, content)
	if err = l.Close(); err != nil {
		t.Fatal(err)
	}
	events, err := os.ReadDir(filepath.Join(cfg.WorkloadBackupDir, "journal"))
	if err != nil || len(events) < 2 {
		t.Fatal("no durable intent and publication")
	}
	for _, event := range events {
		raw, e := os.ReadFile(filepath.Join(cfg.WorkloadBackupDir, "journal", event.Name()))
		if e != nil || strings.Contains(string(raw), "SECRET") {
			t.Fatal("journal leaked content")
		}
	}
	// Recreate a crash after exclusive rename and before appending completion.
	if err = os.Remove(filepath.Join(cfg.WorkloadBackupDir, "journal", events[len(events)-1].Name())); err != nil {
		t.Fatal(err)
	}
	if _, err = db.Exec(`DELETE FROM backup_object_members; DELETE FROM backup_objects; DELETE FROM workload_backups; UPDATE backup_stores SET applied_sequence=0,applied_digest=''`); err != nil {
		t.Fatal(err)
	}
	l, err = OpenLibrary(ctx, db, cfg)
	if l != nil {
		defer l.Close()
	}
	if err != nil && libraryReason(err) != "reconciliation_required" {
		t.Fatal(err)
	}
	if _, err = l.Record(ctx, r.ID); err != nil {
		t.Fatal("failed to reindex completed rename", err)
	}
}
