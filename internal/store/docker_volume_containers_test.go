package store

import (
	"database/sql"
	"errors"
	"slices"
	"strings"
	"testing"
)

var fixtureProject = VolumeProject{WorkloadID: "w", ServerID: "server", Endpoint: "unix:///a", EngineID: "E"}

func TestDeployedContainerIDsArePublishedWithTask(t *testing.T) {
	ctx := t.Context()
	db, path, l := newVolumeFixture(t)
	volumeOK(t, l.BindFresh(ctx))
	p := fixtureProject
	ids := []string{strings.Repeat("a", 64), strings.Repeat("b", 64)} // second ID has no mounts
	wantIDs := func(want []string) {
		t.Helper()
		got, err := VolumeContainerIDs(ctx, db, p.WorkloadID, p.Endpoint, p.EngineID)
		if err != nil || !slices.Equal(got, want) {
			t.Fatalf("container IDs = %q, want %q; err=%v", got, want, err)
		}
	}
	wantMount := func(want string) {
		t.Helper()
		var id string
		err := db.QueryRow(`SELECT coalesce(group_concat(container_id),'') FROM compose_deployed_mounts`).Scan(&id)
		if err != nil || id != want {
			t.Fatalf("committed mount IDs = %q, want %q: %v", id, want, err)
		}
	}
	wantIDs(nil)
	wantMount("")
	volumeExec(t, db, `UPDATE workloads SET deployed_revision=1`)
	prepare := func(taskID string) {
		t.Helper()
		volumeExec(t, db, `INSERT INTO tasks(id,server_id,workload_id,action,status,created_at) VALUES(?,'server','w','deploy','running','now')`, taskID)
		volumeOK(t, l.Prepare(ctx, taskID, 1, nil))
		volumeOK(t, l.ConfirmByName(ctx, taskID))
	}
	prepare("publish")
	save := func(taskID string, observedIDs []string, success bool) error {
		t.Helper()
		tx, err := db.BeginTx(ctx, nil)
		volumeOK(t, err)
		defer tx.Rollback()
		mounts := []VolumeMount{{observedIDs[0], "data", "/data", true}}
		volumeOK(t, RecordDeployedVolumeSampleTx(ctx, tx, p, taskID, observedIDs, mounts, first))
		if success {
			_, err = tx.Exec(`UPDATE tasks SET status='succeeded' WHERE id=?`, taskID)
			volumeOK(t, err)
		}
		return tx.Commit()
	}
	if err := save("publish", ids, false); err == nil {
		t.Fatal("ID evidence committed without successful task")
	}
	wantIDs(nil)
	wantMount("")
	vs, err := ListM5FixtureDockerVolumes(ctx, db, p.ServerID)
	volumeOK(t, err)
	if len(vs) != 0 {
		t.Fatalf("mount committed without successful task: %+v", vs)
	}
	volumeOK(t, save("publish", ids, true))
	// The new action replaced one replica. Its rolled-back publication must
	// not revoke the old ID; successful publication must not retain it.
	prepare("update")
	nextIDs := []string{ids[1], strings.Repeat("c", 64)}
	if err := save("update", nextIDs, false); err == nil {
		t.Fatal("unpublished update committed IDs")
	}
	wantIDs(ids)
	wantMount(ids[0])
	volumeOK(t, save("update", nextIDs, true))
	volumeExec(t, db, `DELETE FROM tasks`)
	volumeOK(t, db.Close())
	db = openVolumeDB(t, path)
	wantIDs(nextIDs)
	wantMount(nextIDs[0])
	volumeExec(t, db, `UPDATE workloads SET compose_engine_id='F'`)
	p.EngineID = "F"
	wantIDs(nil)
	volumeExec(t, db, `DELETE FROM workloads`)
	wantMount("")
	var n int
	volumeOK(t, db.QueryRow(`SELECT count(*) FROM compose_deployed_containers`).Scan(&n))
	if n != 0 {
		t.Fatalf("removed workload retained %d IDs", n)
	}
}

// 012 had both pinned IDs and refreshable mount history, but no way to tell
// which tuple was in the publishing sample. Upgrade must preserve, not bless, it.
func TestDeployedMountMigrationDoesNotBackfill012History(t *testing.T) {
	ctx := t.Context()
	db := openMigrationTestDB(t)
	applyThrough011(t, db)
	volumeOK(t, applyMigrationFile(ctx, db, migrationsFS, migrationsDir, inventoryMigration))
	insertVolumeServer(t, db)
	volumeExec(t, db, insertVolumeDraft, "w", "app")
	ledger := NewComposeVolumeLedger(db, "w", "unix:///a", "E")
	volumeOK(t, ledger.BindFresh(ctx))
	volumeExec(t, db, `UPDATE workloads SET deployed_revision=1`)
	volumeExec(t, db, `INSERT INTO tasks(id,server_id,workload_id,action,status,created_at) VALUES('old','server','w','deploy','running','now')`)
	volumeOK(t, ledger.Prepare(ctx, "old", 1, nil))
	volumeOK(t, ledger.ConfirmByName(ctx, "old"))
	volumeExec(t, db, `UPDATE tasks SET status='succeeded' WHERE id='old'`)
	id, name := strings.Repeat("a", 64), strings.Repeat("b", 64)
	volumeExec(t, db, `INSERT INTO compose_deployed_containers VALUES('w','server','unix:///a','E',?,'old')`, id)
	volumeOK(t, RecordVolumeMounts(ctx, db, fixtureProject, []VolumeMount{{id, name, "/cache", false}}, first))
	volumeOK(t, applyMigrationFile(ctx, db, migrationsFS, migrationsDir, "013_compose_deployed_mounts.sql"))
	var ids, history, receipts int
	volumeOK(t, db.QueryRow(`SELECT (SELECT count(*) FROM compose_deployed_containers), (SELECT count(*) FROM docker_volume_mounts), (SELECT count(*) FROM compose_deployed_mounts)`).Scan(&ids, &history, &receipts))
	if ids != 1 || history != 1 || receipts != 0 {
		t.Fatalf("after upgrade: IDs=%d history=%d control receipts=%d", ids, history, receipts)
	}
}

func TestVolumeSampleCannotMoveToAnotherBinding(t *testing.T) {
	ctx := t.Context()
	db, _, l := newVolumeFixture(t)
	volumeOK(t, l.BindFresh(ctx))
	volumeExec(t, db, `UPDATE workloads SET deployed_revision=1`)
	for _, p := range []VolumeProject{
		{"w", "another", "unix:///a", "E"},
		{"w", "server", "unix:///b", "E"},
		{"w", "server", "unix:///a", "F"},
	} {
		if err := RecordVolumeMounts(ctx, db, p, []VolumeMount{{"old-container", "wrong-engine", "/data", false}}, first); !errors.Is(err, sql.ErrNoRows) {
			t.Fatalf("stale scope %+v: %v", p, err)
		}
	}
	vs, err := ListM5FixtureDockerVolumes(ctx, db, "server")
	volumeOK(t, err)
	if len(vs) != 0 {
		t.Fatalf("reassigned mount: %+v", vs)
	}
}
