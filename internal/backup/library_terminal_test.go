package backup

import (
	"testing"

	"github.com/google/uuid"
)

func TestLibraryTerminalEventsCannotResurrectAbandonedWork(t *testing.T) {
	for _, test := range []struct{ name, start, end, phase string }{
		{"export_failed", "dispatched", "resolved", "failed"},
		{"export_destroyed", "dispatched", "server_destroyed", "failed"},
		{"indexed_destroyed", "dispatched", "server_destroyed", "acknowledged"},
		{"restore_destroyed", "write_intent", "server_destroyed", "abandoned"},
	} {
		t.Run(test.name, func(t *testing.T) {
			ctx := t.Context()
			db, cfg := libraryFixture(t)
			l, err := OpenLibrary(ctx, db, cfg)
			if err != nil {
				t.Fatal(err)
			}
			defer l.Close()
			op, work, server := uuid.NewString(), uuid.NewString(), uuid.NewString()
			export := test.start == "dispatched"
			if export {
				_, err = db.Exec(`INSERT INTO backup_attempts(id,item_id,seq,stage,created_at,updated_at,run_json) VALUES(?,'item',1,'dispatched','t','t','{}')`, op)
			} else {
				_, err = db.Exec(`INSERT INTO backup_restores(id,workload_id,backup_id,template_id,target_version,restore_profile_id,profile_json,manifest_digest,phase,binding_digest,created_at)
      VALUES(?,?,'backup','template',1,'app','{}','digest','bound','binding','now')`, op, work)
				if err == nil {
					_, err = db.Exec("INSERT INTO backup_refs(holder_kind,holder_id,backup_id) VALUES('restore',?,'backup')", op)
				}
			}
			if err != nil {
				t.Fatal(err)
			}
			if err = l.Journal(ctx, op, test.start, work, server); err != nil {
				t.Fatal(err)
			}
			var saved *Record
			if test.phase == "acknowledged" {
				src := sampleSource("", uuid.NewString(), work)
				src.AttemptID, src.ServerID = op, server
				saved, err = sampleSave(ctx, l, src, "retained")
				if err != nil {
					t.Fatal(err)
				}
			}
			if test.end == "server_destroyed" {
				if _, err = db.Exec("INSERT INTO backup_abandonments(operation_id,workload_id,server_id) VALUES(?,?,?)", op, work, server); err != nil {
					t.Fatal(err)
				}
				if err = l.Journal(ctx, op, test.end, work, uuid.NewString()); err == nil {
					t.Fatal("accepted an unrelated server")
				}
			}
			if err = l.Journal(ctx, op, test.end, work, server); err != nil {
				t.Fatal(err)
			}
			if test.end == "server_destroyed" {
				var n int
				if err = db.QueryRow("SELECT count(*) FROM backup_abandonments").Scan(&n); err != nil || n != 0 {
					t.Fatal("unconsumed terminal marker", n, err)
				}
			}
			if err = l.Close(); err != nil {
				t.Fatal(err)
			}
			if _, err = db.Exec(`UPDATE backup_stores SET applied_sequence=0,applied_digest='' WHERE role='primary';
     DELETE FROM backup_events; UPDATE backup_attempts SET stage='dispatched'`); err != nil {
				t.Fatal(err)
			}
			l, err = OpenLibrary(ctx, db, cfg)
			if l == nil {
				t.Fatalf("OpenLibrary returned no diagnostic handle: %v", err)
			}
			defer l.Close()
			if err == nil || libraryReason(err) != "reconciliation_required" {
				t.Fatal(err)
			}
			var claims int
			if err = db.QueryRow("SELECT count(*) FROM backup_claims WHERE operation_id=?", op).Scan(&claims); err != nil || claims != 0 {
				t.Fatal("old claim remains", claims, err)
			}
			var phase string
			if export {
				err = db.QueryRow("SELECT stage FROM backup_attempts WHERE id=?", op).Scan(&phase)
			} else {
				var refs int
				err = db.QueryRow("SELECT phase,(SELECT count(*) FROM backup_refs WHERE holder_kind='restore' AND holder_id=?1) FROM backup_restores WHERE id=?1", op).Scan(&phase, &refs)
				if refs != 0 {
					t.Fatal("abandoned restore still pins backup", refs)
				}
			}
			if err != nil || phase != test.phase {
				t.Fatalf("phase=%q want %q err=%v", phase, test.phase, err)
			}
			p := l.PreviewReconcile(ctx)
			job, err := l.Reconcile(ctx, p["confirm_token"].(string))
			if err != nil {
				t.Fatal(err)
			}
			if result := waitLibrary(t, l, job); result.Status != "succeeded" {
				t.Fatal(result)
			}
			if saved != nil {
				readSample(t, l, saved.ID, "retained")
			}
		})
	}
}

func TestLibraryAbandonmentAndCursorAdvanceTogether(t *testing.T) {
	db, cfg := libraryFixture(t)
	ctx := t.Context()
	l, err := OpenLibrary(ctx, db, cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	op, work, server := uuid.NewString(), uuid.NewString(), uuid.NewString()
	if _, err = db.Exec("INSERT INTO backup_abandonments(operation_id,workload_id,server_id) VALUES(?,?,?)", op, work, server); err != nil {
		t.Fatal(err)
	}
	if _, err = db.Exec(`CREATE TRIGGER reject_cursor BEFORE UPDATE OF applied_sequence ON backup_stores BEGIN SELECT raise(ABORT,'injected failure'); END`); err != nil {
		t.Fatal(err)
	}
	if err = l.Journal(ctx, op, "server_destroyed", work, server); err == nil || l.Ready() == nil {
		t.Fatal("failed cursor commit must require replay", err)
	}
	assert := func(count, sequence int) {
		t.Helper()
		var outbox, cursor int
		if e := db.QueryRow(`SELECT (SELECT count(*) FROM backup_abandonments),applied_sequence FROM backup_stores WHERE role='primary'`).Scan(&outbox, &cursor); e != nil || outbox != count || cursor != sequence {
			t.Fatalf("outbox=%d cursor=%d err=%v", outbox, cursor, e)
		}
	}
	assert(1, 0)
	if err = l.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err = db.Exec("DROP TRIGGER reject_cursor"); err != nil {
		t.Fatal(err)
	}
	l, err = OpenLibrary(ctx, db, cfg)
	if l == nil {
		t.Fatalf("OpenLibrary returned no diagnostic handle: %v", err)
	}
	defer l.Close()
	if err != nil {
		t.Fatal(err)
	}
	assert(0, 1)
}

func TestLibrarySettledExportDoesNotDisplaceUnverifiedRestore(t *testing.T) {
	ctx := t.Context()
	db, cfg := libraryFixture(t)
	l, err := OpenLibrary(ctx, db, cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	work, server, restore, attempt := uuid.NewString(), uuid.NewString(), uuid.NewString(), uuid.NewString()
	if _, err = db.Exec(`INSERT INTO backup_restores(id,workload_id,backup_id,template_id,target_version,restore_profile_id,profile_json,manifest_digest,phase,binding_digest,created_at)
	 VALUES(?,?,'backup','template',1,'app','{}','digest','bound','binding','now')`, restore, work); err != nil {
		t.Fatal(err)
	}
	// A later export on the same workload already ended. Replaying its
	// transient claim would collide with the unresolved release transaction.
	for _, e := range []struct{ id, stage string }{{restore, "write_intent"}, {restore, "publish_intent"}, {restore, "consumed"}, {attempt, "dispatched"}, {attempt, "resolved"}} {
		if err = l.Journal(ctx, e.id, e.stage, work, server); err != nil {
			t.Fatal(err)
		}
	}
	if err = l.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err = db.Exec("UPDATE backup_stores SET applied_sequence=0,applied_digest='' WHERE role='primary'"); err != nil {
		t.Fatal(err)
	}
	l, err = OpenLibrary(ctx, db, cfg)
	if l == nil {
		t.Fatalf("OpenLibrary returned no diagnostic handle: %v", err)
	}
	defer l.Close()
	if err == nil || libraryReason(err) != "reconciliation_required" {
		t.Fatal(err)
	}
	var op string
	if err = db.QueryRow("SELECT operation_id FROM backup_claims WHERE workload_id=?", work).Scan(&op); err != nil || op != restore || l.sequence != 5 {
		t.Fatalf("claim=%s sequence=%d err=%v", op, l.sequence, err)
	}
	p := l.PreviewReconcile(ctx)
	job, err := l.Reconcile(ctx, p["confirm_token"].(string))
	if err != nil {
		t.Fatal(err)
	}
	if result := waitLibrary(t, l, job); result.Status != "succeeded" {
		t.Fatal(result)
	}
}
