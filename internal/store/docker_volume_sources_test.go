package store

import (
	"database/sql"
	"errors"
	"slices"
	"testing"
)

func wantDeploySources(t *testing.T, db *sql.DB, workloadID, endpoint, engine string, want ...string) {
	t.Helper()
	got, err := VolumeDeploySources(t.Context(), db, workloadID, endpoint, engine)
	volumeOK(t, err)
	if !slices.Equal(got, want) {
		t.Fatalf("deploy sources for %s on %s/%s = %q, want %q", workloadID, endpoint, engine, got, want)
	}
}

func TestVolumeDeploySourcesCommitAndRetention(t *testing.T) {
	ctx := t.Context()
	db, path, l := newVolumeFixture(t)
	const endpoint, engine = "unix:///a", "E"
	volumeOK(t, l.BindFresh(ctx))
	prepare := func(id string) {
		t.Helper()
		volumeExec(t, db, `INSERT INTO tasks(id,server_id,workload_id,action,status,created_at) VALUES(?,'server','w','deploy','running','now')`, id)
		volumeOK(t, l.Prepare(ctx, id, 1, nil)) // no compose_volume_items to join
		volumeOK(t, l.ConfirmByName(ctx, id))
	}
	prepare("failed")
	wantDeploySources(t, db, "w", endpoint, engine) // live acknowledgement is not publication
	volumeExec(t, db, `UPDATE tasks SET status='failed' WHERE id='failed'`)
	prepare("first")
	const succeed = `UPDATE tasks SET status='succeeded' WHERE id=?`
	tx, err := db.BeginTx(ctx, nil)
	volumeOK(t, err)
	_, err = tx.ExecContext(ctx, succeed, "first")
	volumeOK(t, err)
	volumeOK(t, tx.Rollback())
	wantDeploySources(t, db, "w", endpoint, engine)
	volumeExec(t, db, succeed, "first")
	prepare("later")
	volumeExec(t, db, succeed, "later")
	volumeExec(t, db, `DELETE FROM tasks`)
	volumeOK(t, db.Close())
	db = openVolumeDB(t, path)
	wantDeploySources(t, db, "w", endpoint, engine, "first", "later")

	// An old attempt is neither evidence for a changed binding nor usable
	// through a stale caller that still presents the previously valid binding.
	for _, b := range []struct{ endpoint, engine string }{{"unix:///b", engine}, {endpoint, "F"}} {
		volumeExec(t, db, `UPDATE workloads SET compose_endpoint=?,compose_engine_id=? WHERE id='w'`, b.endpoint, b.engine)
		wantDeploySources(t, db, "w", b.endpoint, b.engine)
		if _, err := VolumeDeploySources(ctx, db, "w", endpoint, engine); !errors.Is(err, sql.ErrNoRows) {
			t.Fatalf("stale binding accepted: %v", err)
		}
	}
	volumeExec(t, db, `DELETE FROM workloads WHERE id='w'`)
	if _, err := VolumeDeploySources(ctx, db, "w", endpoint, engine); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("deleted workload: %v", err)
	}
	volumeExec(t, db, insertVolumeDraft, "w", "s")
	volumeOK(t, NewComposeVolumeLedger(db, "w", endpoint, engine).BindFresh(ctx))
	wantDeploySources(t, db, "w", endpoint, engine) // even reusing the ID cannot inherit sources
}
