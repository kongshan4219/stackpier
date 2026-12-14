package store

import (
	"database/sql"
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"testing"
)

func openVolumeDB(t *testing.T, path string) *sql.DB {
	t.Helper()
	db, err := OpenM5Fixture(t.Context(), path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	return db
}

func newVolumeFixture(t *testing.T) (*sql.DB, string, *ComposeVolumeLedger) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "ledger.db")
	db := openVolumeDB(t, path)
	insertVolumeServer(t, db)
	volumeExec(t, db, insertVolumeDraft, "w", "s")
	return db, path, NewComposeVolumeLedger(db, "w", "unix:///a", "E")
}

func volumeOK(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}
func volumeSnapshot(t *testing.T, l *ComposeVolumeLedger) ComposeVolumeSnapshot {
	t.Helper()
	s, err := l.Snapshot(t.Context())
	volumeOK(t, err)
	return s
}

func TestComposeVolumeLedgerScopeAndZeroVolumes(t *testing.T) {
	ctx := t.Context()
	db, _, l := newVolumeFixture(t)
	if err := l.Prepare(ctx, "unbound", 1, nil); err == nil {
		t.Fatal("prepared before binding")
	}
	// The runtime must not observe half a successful BindFresh.
	volumeExec(t, db, `CREATE TRIGGER fail_origin BEFORE INSERT ON compose_volume_origins BEGIN SELECT RAISE(ABORT,'inject'); END`)
	if err := l.BindFresh(ctx); err == nil {
		t.Fatal("bound despite origin failure")
	}
	volumeExec(t, db, `DROP TRIGGER fail_origin`)
	volumeOK(t, l.BindFresh(ctx))
	if err := l.BindFresh(ctx); !errors.Is(err, ErrComposeBindConflict) {
		t.Fatalf("repeated bind: expected conflict, got %v", err)
	}
	if s := volumeSnapshot(t, l); !s.OriginComplete || s.Complete {
		t.Fatalf("binding alone is not a recorded attempt: %+v", s)
	}
	volumeOK(t, l.Prepare(ctx, "empty", 1, nil))
	volumeOK(t, l.Confirm(ctx, "empty", nil))
	if s := volumeSnapshot(t, l); !s.Complete || len(s.Managed)+len(s.External)+len(s.Pending) != 0 {
		t.Fatalf("not a complete empty set: %+v", s)
	}
	for _, wrong := range []*ComposeVolumeLedger{
		NewComposeVolumeLedger(db, "w", "unix:///a", "other"), NewComposeVolumeLedger(db, "w", "unix:///b", "E"), NewComposeVolumeLedger(db, "s", "unix:///a", "E"),
	} {
		if _, err := wrong.Snapshot(ctx); err == nil {
			t.Fatal("snapshot outside scope")
		}
		if err := wrong.Prepare(ctx, "wrong", 2, nil); err == nil {
			t.Fatal("write outside scope")
		}
	}
	volumeExec(t, db, `DELETE FROM workloads WHERE id='w'`)
	volumeExec(t, db, insertVolumeDraft, "replacement", "s")
	replacement := NewComposeVolumeLedger(db, "replacement", "unix:///a", "E")
	volumeOK(t, replacement.BindFresh(ctx))
	if s := volumeSnapshot(t, replacement); s.Complete {
		t.Fatalf("same slug inherited attempt: %+v", s)
	}
	var left int
	if err := db.QueryRow(`SELECT count(*) FROM compose_volume_attempts WHERE workload_id='w'`).Scan(&left); err != nil || left != 0 {
		t.Fatalf("cascade count=%d, %v", left, err)
	}
}

func TestComposeVolumeLedgerChangedBinding(t *testing.T) {
	ctx := t.Context()
	db, _, l := newVolumeFixture(t)
	volumeOK(t, l.BindFresh(ctx))
	volumeOK(t, l.Prepare(ctx, "old-engine", 1, []ComposeVolumeIntent{{"shared", "name", true, "old-instance"}}))
	// A changed binding must not reinterpret an old origin, or borrow an
	// exclusion just because the new Engine happens to have the same name.
	volumeExec(t, db, `UPDATE workloads SET compose_engine_id='replacement' WHERE id='w'`)
	next := NewComposeVolumeLedger(db, "w", "unix:///a", "replacement")
	volumeOK(t, next.Prepare(ctx, "new-engine", 2, nil))
	if s := volumeSnapshot(t, next); s.OriginComplete || s.Complete || len(s.External) != 0 {
		t.Fatalf("history leaked across Engine bindings: %+v", s)
	}
	volumeExec(t, db, `UPDATE workloads SET compose_engine_id='E' WHERE id='w'`)
	if s := volumeSnapshot(t, l); !s.OriginComplete || s.Complete {
		t.Fatalf("ignored intervening attempt on a different Engine: %+v", s)
	}
}

func TestComposeVolumeLedgerInstanceHistory(t *testing.T) {
	ctx := t.Context()
	_, _, l := newVolumeFixture(t)
	volumeOK(t, l.BindFresh(ctx))
	// Repeated revision, same name, distinct instances. Retiring both logical
	// keys in the next model must not discard either receipt.
	for _, run := range []struct{ id, logical, instance string }{{"one", "data", "A"}, {"two", "new-key", "B"}} {
		volumeOK(t, l.Prepare(ctx, run.id, 1, []ComposeVolumeIntent{{LogicalName: run.logical, ActualName: "physical"}}))
		volumeOK(t, l.Confirm(ctx, run.id, []ComposeVolumeReceipt{{run.logical, "physical", run.instance}}))
	}
	volumeOK(t, l.Prepare(ctx, "retire", 2, nil))
	volumeOK(t, l.Confirm(ctx, "retire", nil))
	both := []ComposeVolumeInstance{{"physical", "A"}, {"physical", "B"}}
	if s := volumeSnapshot(t, l); !s.Complete || !slices.Equal(s.Managed, both) {
		t.Fatalf("lost history: %+v", s)
	}
	// No successful up or receipt required to revoke old managed evidence.
	volumeOK(t, l.Prepare(ctx, "external", 3, []ComposeVolumeIntent{{"old-key", "physical", true, "A"}}))
	if s := volumeSnapshot(t, l); !s.Complete || !slices.Equal(s.Managed, both[1:]) || !slices.Equal(s.External, both[:1]) {
		t.Fatalf("external instance revocation: %+v", s)
	}
	volumeOK(t, l.Prepare(ctx, "uncertain", 4, []ComposeVolumeIntent{{"another-key", "physical", true, ""}}))
	if s := volumeSnapshot(t, l); s.Complete || len(s.Managed) != 0 || !slices.Equal(s.External, []ComposeVolumeInstance{{"physical", ""}, {"physical", "A"}}) {
		t.Fatalf("name-wide veto: %+v", s)
	}
	// A later receipt for an already excluded name cannot resurrect rights.
	volumeOK(t, l.Prepare(ctx, "retry", 4, []ComposeVolumeIntent{{LogicalName: "managed-again", ActualName: "physical"}}))
	volumeOK(t, l.Confirm(ctx, "retry", []ComposeVolumeReceipt{{"managed-again", "physical", "C"}}))
	if s := volumeSnapshot(t, l); len(s.Managed) != 0 || s.Complete {
		t.Fatalf("nonempty or falsely resolved cleanup set for vetoed name: %+v", s)
	}
}

func TestComposeVolumeLedgerCompleteExternalOnlySet(t *testing.T) {
	ctx := t.Context()
	_, _, l := newVolumeFixture(t)
	volumeOK(t, l.BindFresh(ctx))
	volumeOK(t, l.Prepare(ctx, "one", 1, []ComposeVolumeIntent{{"cache", "vol", false, ""}}))
	volumeOK(t, l.Confirm(ctx, "one", []ComposeVolumeReceipt{{"cache", "vol", "A"}}))
	volumeOK(t, l.Prepare(ctx, "two", 2, []ComposeVolumeIntent{{"alias", "vol", true, "A"}, {"shared", "never-managed", true, ""}}))
	if s := volumeSnapshot(t, l); !s.Complete || len(s.Managed) != 0 || len(s.External) != 2 {
		t.Fatalf("verified external transition / purely external name treated as managed or unresolved: %+v", s)
	}
}

func TestComposeVolumeLedgerPartialFailureAndCrash(t *testing.T) {
	ctx := t.Context()
	db, path, l := newVolumeFixture(t)
	volumeOK(t, l.BindFresh(ctx))
	items := []ComposeVolumeIntent{{LogicalName: "a", ActualName: "vol-a"}, {LogicalName: "b", ActualName: "vol-b"}, {"shared", "vol-x", true, "external-X"}}
	volumeOK(t, l.Prepare(ctx, "partial", 2, items))
	if err := l.Prepare(ctx, "partial", 3, nil); err == nil {
		t.Fatal("overwrote attempt")
	}
	if err := l.Confirm(ctx, "partial", []ComposeVolumeReceipt{{"a", "vol-a", "A"}}); err == nil {
		t.Fatal("partial receipt committed")
	}
	// Force a storage failure after an earlier valid receipt in the next batch.
	volumeOK(t, l.Prepare(ctx, "lost-receipt", 2, items))
	volumeExec(t, db, `CREATE TRIGGER fail_receipt BEFORE UPDATE OF instance ON compose_volume_items WHEN NEW.logical_name='b' BEGIN SELECT RAISE(ABORT,'inject'); END`)
	receipts := []ComposeVolumeReceipt{{"a", "vol-a", "A"}, {"b", "vol-b", "B"}}
	if err := l.Confirm(ctx, "lost-receipt", receipts); err == nil {
		t.Fatal("receipt write failure swallowed")
	}
	volumeExec(t, db, `DROP TRIGGER fail_receipt`)
	volumeOK(t, db.Close())
	reopened := openVolumeDB(t, path)
	recovered := NewComposeVolumeLedger(reopened, "w", "unix:///a", "E")
	if err := recovered.Confirm(ctx, "lost-receipt", receipts); err == nil {
		t.Fatal("recovered process confirmed interrupted action")
	}
	volumeOK(t, recovered.Prepare(ctx, "next", 3, nil))
	volumeOK(t, recovered.Confirm(ctx, "next", nil))
	s := volumeSnapshot(t, recovered)
	if s.Complete || !s.OriginComplete || len(s.Managed) != 0 || len(s.Pending) != 4 || !slices.Equal(s.External, []ComposeVolumeInstance{{"vol-x", "external-X"}}) {
		t.Fatalf("lost pending intents/exclusions: %+v", s)
	}
	var leaks int
	if err := reopened.QueryRow(`SELECT count(*) FROM compose_volume_items WHERE role='managed' AND instance<>''`).Scan(&leaks); err != nil || leaks != 0 {
		t.Fatalf("partial receipt leak = %d, %v", leaks, err)
	}
}

func TestComposeVolumeLedgerRejectsAmbiguousInput(t *testing.T) {
	ctx := t.Context()
	db, _, l := newVolumeFixture(t)
	volumeOK(t, l.BindFresh(ctx))
	for _, items := range [][]ComposeVolumeIntent{
		{{"a", "name", false, ""}, {"b", "name", true, "X"}},
		{{"a", "name", true, "X"}, {"b", "name", true, "Y"}},
		{{"a", "name", false, ""}, {"a", "second", false, ""}},
		{{"a", "", false, ""}},
		{{"a", "name", false, "pre-action"}},
	} {
		if err := l.Prepare(ctx, "rejected", 1, items); err == nil {
			t.Fatalf("accepted invalid intents: %+v", items)
		}
	}
	var n int
	if err := db.QueryRow(`SELECT count(*) FROM compose_volume_attempts`).Scan(&n); err != nil || n != 0 {
		t.Fatalf("partial prepared attempt %d, %v", n, err)
	}
	aliases := []ComposeVolumeIntent{{"a", "physical", false, ""}, {"b", "physical", false, ""}}
	for i, rs := range [][]ComposeVolumeReceipt{
		{{"a", "physical", "A"}, {"b", "physical", "B"}},
		{{"a", "physical", "A"}, {"a", "physical", "A"}},
		{{"a", "physical", "A"}, {"b", "replacement", "A"}},
		{{"a", "physical", ""}, {"b", "physical", ""}},
	} {
		attempt := fmt.Sprintf("bad-receipt-%d", i)
		volumeOK(t, l.Prepare(ctx, attempt, 1, aliases))
		if err := l.Confirm(ctx, attempt, rs); err == nil {
			t.Fatalf("accepted invalid receipts: %+v", rs)
		}
	}
}
