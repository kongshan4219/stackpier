package store

import (
	"database/sql"
	"io/fs"
	"path/filepath"
	"strings"
	"testing"
)

const inventoryMigration = "012_docker_volume_inventory.sql"

func applyThrough011(t *testing.T, db *sql.DB) {
	t.Helper()
	files, err := fs.Glob(migrationsFS, "migrations/*.sql")
	volumeOK(t, err)
	for _, file := range files {
		if name := filepath.Base(file); name <= volumeMigration {
			volumeOK(t, applyMigrationFile(t.Context(), db, migrationsFS, migrationsDir, name))
		}
	}
}

func TestInventoryUpgradesOnlyProven011RolesAndDeploySources(t *testing.T) {
	ctx := t.Context()
	db := openMigrationTestDB(t)
	applyThrough011(t, db)
	insertVolumeServer(t, db)
	volumeExec(t, db, insertVolumeDraft, "w", "app")
	l := NewComposeVolumeLedger(db, "w", "unix:///a", "E")
	volumeOK(t, l.BindFresh(ctx))
	volumeExec(t, db, `UPDATE workloads SET deployed_revision=2`)
	mounts := []VolumeMount{}
	for _, row := range []struct {
		name, status, action string
		confirmed, external  bool
	}{
		{"ok", "succeeded", "deploy", true, false},
		{"failed", "failed", "deploy", true, false},
		{"lost", "", "deploy", true, false},
		{"unconfirmed", "succeeded", "deploy", false, false},
		{"unfinished", "running", "deploy", true, false},
		{"start", "succeeded", "start", true, false},
		{"veto", "", "deploy", false, true},
	} {
		if row.status != "" {
			volumeExec(t, db, `INSERT INTO tasks(id,server_id,workload_id,status,action,created_at) VALUES (?,'server','w',?,?,'now')`, row.name, row.status, row.action)
		}
		volumeOK(t, l.Prepare(ctx, row.name, 1, []ComposeVolumeIntent{{LogicalName: "data", ActualName: row.name, External: row.external}}))
		if row.confirmed {
			volumeOK(t, l.ConfirmByName(ctx, row.name))
		}
		mounts = append(mounts, VolumeMount{"c", row.name, "/" + row.name, true})
	}
	volumeExec(t, db, `INSERT INTO tasks(id,server_id,workload_id,status,action,created_at) VALUES
		('empty','server','w','succeeded','deploy','now'),('legacy','server','w','succeeded','deploy','now')`)
	volumeOK(t, l.Prepare(ctx, "empty", 2, nil))
	volumeOK(t, l.Confirm(ctx, "empty", nil))
	// A changed binding at upgrade cannot relocate the original attempts.
	volumeExec(t, db, `UPDATE workloads SET compose_engine_id='F' WHERE id='w'`)
	volumeOK(t, applyMigrationFile(ctx, db, migrationsFS, migrationsDir, inventoryMigration))
	volumeExec(t, db, `DELETE FROM tasks WHERE status='succeeded'`)
	wantDeploySources(t, db, "w", "unix:///a", "F")
	volumeExec(t, db, `UPDATE workloads SET compose_engine_id='E' WHERE id='w'`)
	wantDeploySources(t, db, "w", "unix:///a", "E", "empty", "ok")
	vs, err := ListM5FixtureDockerVolumes(ctx, db, "server")
	volumeOK(t, err)
	if len(vs) != 0 {
		t.Fatalf("011 declarations created history: %+v", vs)
	}
	ids, err := VolumeContainerIDs(ctx, db, "w", "unix:///a", "E")
	volumeOK(t, err)
	if len(ids) != 0 {
		t.Fatalf("011 did not observe container IDs: %v", ids)
	}
	volumeOK(t, RecordVolumeMounts(ctx, db, fixtureProject, mounts, first))
	volumeExec(t, db, `DELETE FROM workloads`)
	vs, err = ListM5FixtureDockerVolumes(ctx, db, "server")
	volumeOK(t, err)
	if len(vs) != len(mounts) {
		t.Fatalf("upgraded history: %+v", vs)
	}
	for _, v := range vs {
		if v.Managed != (v.Name == "ok") || v.External != (v.Name == "veto") {
			t.Errorf("unproven role after 011 upgrade: %+v", v)
		}
	}
}

func TestInventoryFencesAlreadyOpen011Connection(t *testing.T) {
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "upgrade.db")
	// Keep the actual 011 physical connection open through upgrade, including a prepared write.
	old, err := sql.Open("sqlite", path)
	volumeOK(t, err)
	defer old.Close()
	old.SetMaxOpenConns(1)
	volumeExec(t, old, `PRAGMA foreign_keys=ON`)
	volumeExec(t, old, `CREATE TEMP TABLE stackpier_writer_011(marker INTEGER)`)
	volumeOK(t, ensureMigrationsTable(ctx, old))
	applyThrough011(t, old)
	insertVolumeServer(t, old)
	volumeExec(t, old, insertVolumeDraft, "w", "app")
	volumeExec(t, old, `INSERT INTO tasks(id,server_id,workload_id,status,action,created_at) VALUES ('queued','server','w','pending','remove','now')`)
	ledger := NewComposeVolumeLedger(old, "w", "unix:///a", "E")
	volumeOK(t, ledger.BindFresh(ctx))
	volumeOK(t, ledger.Prepare(ctx, "already-prepared", 1, []ComposeVolumeIntent{{LogicalName: "v", ActualName: "keep", External: true}}))
	claim, err := old.PrepareContext(ctx, `UPDATE tasks SET status='running' WHERE id='queued'`)
	volumeOK(t, err)
	defer claim.Close()
	upgraded := openVolumeDB(t, path)
	if _, err := claim.ExecContext(ctx); err == nil || !strings.Contains(err.Error(), "012") {
		t.Fatalf("011 client claimed pre-upgrade Compose task: %v", err)
	}
	if err := ledger.ConfirmByName(ctx, "already-prepared"); err == nil || !strings.Contains(err.Error(), "012") {
		t.Fatalf("011 client confirmed a pre-upgrade attempt: %v", err)
	}
	for _, q := range []string{
		`DELETE FROM workloads WHERE id='w'`,
		`UPDATE workloads SET deployed_revision=1 WHERE id='w'`,
		`INSERT INTO tasks(id,server_id,workload_id,status,action,created_at) VALUES ('b','server','w','succeeded','deploy','now')`,
		`INSERT INTO compose_volume_attempts(workload_id,attempt_id,endpoint,engine_id,revision) VALUES('w','orphan','ep','E',1)`} {
		if _, err := old.ExecContext(ctx, q); err == nil || !strings.Contains(err.Error(), "012") {
			t.Errorf("011 writer not fenced: %s: %v", q, err)
		}
	}
	upgraded.SetMaxIdleConns(0)
	volumeExec(t, upgraded, `UPDATE tasks SET status='running' WHERE id='queued'`)
	volumeExec(t, upgraded, `DELETE FROM workloads WHERE id='w'`)
	// Even with no inventory rows, server deletion would lose the scoped veto.
	if _, err := old.ExecContext(ctx, `DELETE FROM servers WHERE id='server'`); err == nil || !strings.Contains(err.Error(), "012") {
		t.Fatalf("old server delete lost role evidence: %v", err)
	}
	volumeExec(t, old, `INSERT INTO workloads(id,server_id,slug,name,type,spec_json,desired_state,created_at,updated_at) VALUES ('b','server','b','unrelated','binary','{}','running','now','now')`)
	volumeExec(t, old, `DELETE FROM workloads WHERE id='b'`)
	volumeExec(t, upgraded, `DELETE FROM servers WHERE id='server'`)
}
