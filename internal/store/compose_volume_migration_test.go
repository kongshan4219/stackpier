package store

import (
	"database/sql"
	"errors"
	"io/fs"
	"path/filepath"
	"strings"
	"testing"
)

const volumeMigration = "011_compose_volume_evidence.sql"

func volumeExec(t *testing.T, db *sql.DB, query string, args ...any) {
	t.Helper()
	if _, err := db.ExecContext(t.Context(), query, args...); err != nil {
		t.Fatal(err)
	}
}

const insertVolumeDraft = `INSERT INTO workloads
	(id,server_id,slug,name,type,spec_json,desired_state,created_at,updated_at)
	VALUES (?,'server',?,'App','docker_compose','{}','running','now','now')`

func insertVolumeServer(t *testing.T, db *sql.DB) {
	t.Helper()
	volumeExec(t, db, `INSERT INTO servers (id,name,host,username,auth_type,ssh_secret,created_at,updated_at)
		VALUES ('server','S','unused','unused','password','','now','now')`)
}

func TestComposeVolumeMigrationFrom010(t *testing.T) {
	db := openMigrationTestDB(t)
	ctx := t.Context()
	oldFiles, err := fs.Glob(migrationsFS, "migrations/0*.sql")
	if err != nil {
		t.Fatal(err)
	}
	for _, file := range oldFiles {
		name := filepath.Base(file)
		if name < volumeMigration {
			if err := applyMigrationFile(ctx, db, migrationsFS, migrationsDir, name); err != nil {
				t.Fatal(err)
			}
		}
	}
	if n := len(listRecordedMigrations(t, ctx, db)); n != 10 {
		t.Fatalf("pre-upgrade migrations = %d", n)
	}
	insertVolumeServer(t, db)
	for _, id := range []string{"untouched", "touched", "deployed", "bound"} {
		volumeExec(t, db, insertVolumeDraft, id, id)
	}
	volumeExec(t, db, `UPDATE workloads SET remote_touched=1 WHERE id='touched'`)
	volumeExec(t, db, `UPDATE workloads SET deployed_revision=3 WHERE id='deployed'`)
	volumeExec(t, db, `UPDATE workloads SET remote_touched=1,compose_engine_id='E',compose_endpoint='unix:///a' WHERE id='bound'`)

	if err := applyMigrationFile(ctx, db, migrationsFS, migrationsDir, volumeMigration); err != nil {
		t.Fatal(err)
	}
	for _, q := range []struct {
		query string
		want  int
	}{
		{`SELECT count(*) FROM compose_volume_origins WHERE complete=0`, 4},
		{`SELECT count(*) FROM compose_volume_attempts`, 0},
		{`SELECT count(*) FROM compose_volume_items`, 0},
	} {
		var n int
		if err := db.QueryRowContext(ctx, q.query).Scan(&n); err != nil || n != q.want {
			t.Fatalf("%s = %d, %v; want %d", q.query, n, err, q.want)
		}
	}
	l := NewComposeVolumeLedger(db, "untouched", "unix:///a", "E")
	if err := l.BindFresh(ctx); err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"untouched", "bound"} {
		l := NewComposeVolumeLedger(db, id, "unix:///a", "E")
		volumeOK(t, l.Prepare(ctx, "new-attempt", 4, []ComposeVolumeIntent{{LogicalName: "data", ActualName: "vol"}}))
		volumeOK(t, l.Confirm(ctx, "new-attempt", []ComposeVolumeReceipt{{"data", "vol", "verified"}}))
		if s := volumeSnapshot(t, l); s.OriginComplete || s.Complete || len(s.Managed) != 0 {
			t.Fatalf("legacy origin elevated after successful deployment: %+v", s)
		}
	}
	for _, id := range []string{"touched", "deployed", "bound"} {
		if err := NewComposeVolumeLedger(db, id, "unix:///a", "E").BindFresh(ctx); !errors.Is(err, ErrComposeBindConflict) {
			t.Fatalf("legacy workload %s: expected binding conflict, got %v", id, err)
		}
	}
}

func TestComposeVolumeDowngradeFence(t *testing.T) {
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "rollback.db")
	db, err := OpenM5Fixture(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	insertVolumeServer(t, db)
	volumeExec(t, db, insertVolumeDraft, "w", "s")
	const enqueue = `INSERT INTO tasks(id, server_id,workload_id,action,status,created_at) VALUES (?,'server','w','deploy','pending','now')`
	l := NewComposeVolumeLedger(db, "w", "unix:///a", "E")
	volumeOK(t, l.BindFresh(ctx))
	volumeOK(t, l.Prepare(ctx, "empty", 1, nil))
	volumeOK(t, l.Confirm(ctx, "empty", nil))
	volumeExec(t, db, enqueue, "queued")
	volumeExec(t, db, insertVolumeDraft, "draft", "draft")
	volumeOK(t, db.Close())
	// A 010 client has the same SQLite driver and FK settings, but no new
	// connection setup. Do not change any persistent database flag for this test.
	old, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	defer old.Close()
	old.SetMaxOpenConns(1)
	volumeExec(t, old, `PRAGMA foreign_keys=ON`)
	for _, op := range []struct {
		query string
		args  []any
	}{
		{insertVolumeDraft, []any{"old", "old"}},
		{`UPDATE workloads SET remote_touched=1 WHERE id='w'`, nil},
		{`UPDATE workloads SET deployed_revision=2 WHERE id='w'`, nil},
		{`UPDATE workloads SET remote_touched=1,compose_endpoint='unix:///a',compose_engine_id='E' WHERE id='draft' AND remote_touched=0 AND deployed_revision=0 AND compose_endpoint='' AND compose_engine_id=''`, nil},
		{`DELETE FROM workloads WHERE id='w'`, nil},
		{enqueue, []any{"untracked"}},
		{`UPDATE tasks SET status='running' WHERE id='queued' AND status='pending'`, nil},
	} {
		if _, err := old.ExecContext(ctx, op.query, op.args...); err == nil || !strings.Contains(err.Error(), "011") {
			t.Fatalf("old writer: %s = %v, want 011 fence", op.query, err)
		}
	}
	volumeOK(t, old.Close())
	// Restart the new program. The rejected bind did not create an origin,
	// and a normal lifecycle on the original binding does not revoke history.
	reopened := openVolumeDB(t, path)
	reopened.SetMaxIdleConns(0) // each statement gets a fresh physical connection
	if _, err := NewComposeVolumeLedger(reopened, "draft", "unix:///a", "E").Snapshot(ctx); err == nil {
		t.Fatal("old writer bound the draft")
	}
	volumeExec(t, reopened, `UPDATE tasks SET status='running', started_at='now' WHERE id='queued'`)
	volumeExec(t, reopened, `UPDATE workloads SET deployed_revision=1, observed_state='running' WHERE id='w'`)
	volumeExec(t, reopened, `UPDATE tasks SET status='succeeded', finished_at='now' WHERE id='queued'`)
	if s := volumeSnapshot(t, NewComposeVolumeLedger(reopened, "w", "unix:///a", "E")); !s.Complete || len(s.Managed) != 0 {
		t.Fatalf("normal lifecycle changed an intact empty ledger: %+v", s)
	}
}
