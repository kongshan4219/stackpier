package backup

import (
	"testing"

	"github.com/google/uuid"
)

func TestArchiveFinalizationResumesAfterIndexCommit(t *testing.T) {
	db, cfg := libraryFixture(t)
	ctx := t.Context()
	l, err := OpenLibrary(ctx, db, cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	plan, batch := uuid.NewString(), uuid.NewString()
	rule := Rule{ID: uuid.NewString(), MemberIDs: []string{"a"}, DestinationIDs: []string{"disk"}, Compression: "gzip"}
	r, err := sampleSave(ctx, l, sampleSource(plan, batch, uuid.NewString()), "sample")
	if err != nil {
		t.Fatal(err)
	}
	members := map[string]string{"a": r.ID}
	old, err := l.Archive(ctx, plan, batch, rule, members)
	if err != nil {
		t.Fatal(err)
	}
	disk, err := l.Copy(ctx, old.ID, "disk")
	if err != nil {
		t.Fatal(err)
	}
	if err = l.Close(); err != nil {
		t.Fatal(err)
	}
	l, err = OpenLibrary(ctx, db, cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	other, err := l.Archive(ctx, plan, batch, rule, members)
	if err != nil || other.ID != old.ID {
		t.Fatal("finalizer duplicated archive", err)
	}
	another, err := l.Copy(ctx, other.ID, "disk")
	if err != nil || another.ID != disk.ID {
		t.Fatal("finalizer duplicated replica", err)
	}
}

func TestIndexedExportStaysProtectedThroughRemoteAck(t *testing.T) {
	db, cfg := libraryFixture(t)
	ctx := t.Context()
	l, err := OpenLibrary(ctx, db, cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	src := sampleSource("", uuid.NewString(), uuid.NewString())
	if _, err = db.Exec("INSERT INTO backup_claims(workload_id,server_id,operation_id,reason,exporting) VALUES(?,?,?,'export',1)", src.WorkloadID, src.ServerID, src.AttemptID); err != nil {
		t.Fatal(err)
	}
	r, err := sampleSave(ctx, l, src, "sample")
	if err != nil {
		t.Fatal(err)
	}
	if _, err = l.deleteScope(ctx, r.ID); libraryReason(err) != "backup_in_use" {
		t.Fatal("deleted before remote acknowledgement", err)
	}
	if _, err = db.Exec("DELETE FROM backup_claims WHERE operation_id=?", src.AttemptID); err != nil {
		t.Fatal(err)
	}
	if _, err = l.deleteScope(ctx, r.ID); err != nil {
		t.Fatal(err)
	}
}
