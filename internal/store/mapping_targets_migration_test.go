package store

import (
	"context"
	"database/sql"
	"path/filepath"
	"strings"
	"testing"

	"modernc.org/sqlite"
)

const mappingMigration014 = "014_workload_data_mappings.sql"

func applyThrough013(t *testing.T, db *sql.DB) {
	t.Helper()
	ctx := context.Background()
	for _, name := range []string{
		"001_init.sql",
		"002_servers.sql",
		"003_metric_samples.sql",
		"004_artifacts.sql",
		"005_workloads.sql",
		"006_tasks.sql",
		"007_workload_observations.sql",
		"008_workload_remote_ownership.sql",
		"009_server_observation_generation.sql",
		"010_compose_engine.sql",
		"011_compose_volume_evidence.sql",
		"012_docker_volume_inventory.sql",
		"013_compose_deployed_mounts.sql",
	} {
		if err := applyMigrationFile(ctx, db, migrationsFS, migrationsDir, name); err != nil {
			t.Fatalf("apply %s: %v", name, err)
		}
	}
}

func openLegacy013DB(t *testing.T, dbPath string) *sql.DB {
	t.Helper()
	ctx := context.Background()
	base, err := sqlite.NewConnector(dbPath)
	if err != nil {
		t.Fatalf("sqlite.NewConnector: %v", err)
	}
	db := sql.OpenDB(base)
	db.SetMaxOpenConns(1)
	db.SetMaxIdleConns(1)
	t.Cleanup(func() { _ = db.Close() })
	for _, stmt := range []string{
		`PRAGMA busy_timeout = 5000`,
		`PRAGMA foreign_keys = ON`,
		`CREATE TEMP TABLE stackpier_writer_011(marker INTEGER)`,
		`CREATE TEMP TABLE stackpier_writer_012(marker INTEGER)`,
	} {
		if _, err := db.ExecContext(ctx, stmt); err != nil {
			t.Fatalf("%s: %v", stmt, err)
		}
	}
	return db
}

func execMappingSQL(t *testing.T, db *sql.DB, q string, args ...any) {
	t.Helper()
	if _, err := db.ExecContext(context.Background(), q, args...); err != nil {
		t.Fatalf("exec %q: %v", q, err)
	}
}

func TestMappingDeletionEvidenceUpgrade(t *testing.T) {
	ctx := t.Context()
	dbPath := filepath.Join(t.TempDir(), "mapping-evidence.db")
	old := openLegacy013DB(t, dbPath)
	volumeOK(t, ensureMigrationsTable(ctx, old))
	applyThrough013(t, old)
	volumeOK(t, applyMigrationFile(ctx, old, migrationsFS, migrationsDir, mappingMigration014))
	execMappingSQL(t, old, `INSERT INTO servers(id,name,host,port,username,auth_type,ssh_secret,managed_root,created_at,updated_at)
		VALUES ('s','s','host',22,'ops','password','sec','/opt/stackpier','now','now')`)
	execMappingSQL(t, old, `INSERT INTO workloads(id,server_id,slug,name,type,spec_json,desired_state,config_revision,deployed_revision,created_at,updated_at)
		VALUES ('bin','s','bin','bin','binary','{"config_files":[{"path":"live/file","content":"private"}]}','running',1,1,'now','now'),
		('bin-empty','s','bin-empty','bin-empty','binary','{"artifact_id":"a"}','running',1,1,'now','now'),
		('draft','s','draft','draft','binary','{"config_files":[{"path":"draft.conf","content":"x"}]}','running',1,0,'now','now'),
		('pending','s','pending','pending','binary','{}','running',2,1,'now','now')`)
	execMappingSQL(t, old, `INSERT INTO workloads(id,server_id,slug,name,type,spec_json,desired_state,compose_endpoint,compose_engine_id,created_at,updated_at)
		VALUES ('c','s','c','c','docker_compose','{}','running','unix:///a','E','now','now')`)
	volumeOK(t, old.Close())
	db := openVolumeDB(t, dbPath)
	execMappingSQL(t, db, `DELETE FROM workloads WHERE id='c'`)
	var engine, paths, emptyPaths string
	volumeOK(t, db.QueryRow(`SELECT engine_id FROM compose_engine_history WHERE server_id='s' AND endpoint='unix:///a'`).Scan(&engine))
	volumeOK(t, db.QueryRow(`SELECT deployed_config_paths_json FROM workloads WHERE id='bin'`).Scan(&paths))
	volumeOK(t, db.QueryRow(`SELECT deployed_config_paths_json FROM workloads WHERE id='bin-empty'`).Scan(&emptyPaths))
	var pending, draft sql.NullString
	volumeOK(t, db.QueryRow(`SELECT deployed_config_paths_json FROM workloads WHERE id='pending'`).Scan(&pending))
	volumeOK(t, db.QueryRow(`SELECT deployed_config_paths_json FROM workloads WHERE id='draft'`).Scan(&draft))
	if engine != "E" || paths != `["live/file"]` || emptyPaths != `[]` || pending.Valid || draft.Valid {
		t.Fatalf("upgraded engine=%q paths=%q empty=%q pending=%v draft=%v", engine, paths, emptyPaths, pending, draft)
	}
	// If deployed_revision changes without updating deployed_config_paths_json (e.g. downgraded writer),
	// the column must invalidate to NULL (fail-closed).
	execMappingSQL(t, db, `UPDATE workloads SET deployed_revision=2 WHERE id='bin'`)
	var invalidated sql.NullString
	volumeOK(t, db.QueryRow(`SELECT deployed_config_paths_json FROM workloads WHERE id='bin'`).Scan(&invalidated))
	if invalidated.Valid {
		t.Fatalf("expected deployed_config_paths_json invalidated to NULL on revision bump, got %q", invalidated.String)
	}
	// Updating deployed_config_paths_json in the same statement keeps the explicit value.
	execMappingSQL(t, db, `UPDATE workloads SET deployed_revision=3, deployed_config_paths_json='["v3.conf"]' WHERE id='bin'`)
	var explicit sql.NullString
	volumeOK(t, db.QueryRow(`SELECT deployed_config_paths_json FROM workloads WHERE id='bin'`).Scan(&explicit))
	if !explicit.Valid || explicit.String != `["v3.conf"]` {
		t.Fatalf("expected explicit deployed_config_paths_json kept, got %v", explicit)
	}
	execMappingSQL(t, db, `DELETE FROM workloads`)
	execMappingSQL(t, db, `DELETE FROM servers WHERE id='s'`)
	var count int
	volumeOK(t, db.QueryRow(`SELECT count(*) FROM compose_engine_history`).Scan(&count))
	if count != 0 {
		t.Fatalf("deleted server retained %d Engine bindings", count)
	}
}

func TestComposeVolumeLedgerPersistsEngineHistoryAfterWorkloadDelete(t *testing.T) {
	ctx := t.Context()
	db, _, l := newVolumeFixture(t)
	volumeOK(t, l.BindFresh(ctx))
	volumeExec(t, db, `DELETE FROM workloads WHERE id='w'`)
	var engine string
	volumeOK(t, db.QueryRowContext(ctx, `SELECT engine_id FROM compose_engine_history WHERE server_id='server' AND endpoint='unix:///a'`).Scan(&engine))
	if engine != "E" {
		t.Fatalf("compose_engine_history engine_id = %q, want E", engine)
	}

	// BindAfterMappingSync also records engine history that survives workload removal.
	volumeExec(t, db, insertVolumeDraft, "w2", "app2")
	volumeExec(t, db, `UPDATE workloads SET remote_touched=1 WHERE id='w2'`)
	volumeExec(t, db, `INSERT INTO workload_mapping_targets(id,server_id,target_path,kind,workload_slug,sync_state,first_seen_at)
		VALUES ('t2','server','/opt/stackpier/workloads/app2/cfg','file','app2','synced','now')`)
	volumeExec(t, db, `INSERT INTO workload_mapping_refs(target_id,workload_id,workload_slug,workload_name,raw_mapping,active,detached,updated_at)
		VALUES ('t2','w2','app2','App','cfg:cfg',1,0,'now')`)
	l2 := NewComposeVolumeLedger(db, "w2", "unix:///b", "F")
	volumeOK(t, l2.BindAfterMappingSync(ctx))
	volumeExec(t, db, `DELETE FROM workloads WHERE id='w2'`)
	volumeOK(t, db.QueryRowContext(ctx, `SELECT engine_id FROM compose_engine_history WHERE server_id='server' AND endpoint='unix:///b'`).Scan(&engine))
	if engine != "F" {
		t.Fatalf("compose_engine_history engine_id after BindAfterMappingSync = %q, want F", engine)
	}
}

func TestMigration014_FreshAndUpgradeAndConstraints(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	dbPath := filepath.Join(t.TempDir(), "m5-upgrade.db")

	// 1. Seed a 013 database with an existing server, workload, and task.
	legacy := openLegacy013DB(t, dbPath)
	if err := ensureMigrationsTable(ctx, legacy); err != nil {
		t.Fatalf("ensureMigrationsTable: %v", err)
	}
	applyThrough013(t, legacy)
	execMappingSQL(t, legacy, `INSERT INTO servers(id,name,host,port,username,auth_type,ssh_secret,managed_root,created_at,updated_at)
		VALUES ('srv-1','s1','10.0.0.1',22,'ops','password','sec','/opt/stackpier','2026-01-01T00:00:00+08:00','2026-01-01T00:00:00+08:00')`)
	execMappingSQL(t, legacy, `INSERT INTO workloads(id,server_id,slug,name,type,spec_json,desired_state,created_at,updated_at)
		VALUES ('wl-old','srv-1','legacy-app','Legacy','binary','{"artifact_id":"a"}','running','2026-01-01T00:00:00+08:00','2026-01-01T00:00:00+08:00')`)
	execMappingSQL(t, legacy, `INSERT INTO tasks(id,server_id,workload_id,action,status,created_at)
		VALUES ('tsk-old','srv-1','wl-old','deploy','succeeded','2026-01-01T00:00:00+08:00')`)
	if err := legacy.Close(); err != nil {
		t.Fatalf("close legacy: %v", err)
	}

	// 2. Open with current store.Open to apply 014.
	db, err := OpenM5Fixture(ctx, dbPath)
	if err != nil {
		t.Fatalf("Open upgraded db: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })

	// Verify 014 is recorded.
	var appliedAt string
	if err := db.QueryRowContext(ctx, `SELECT applied_at FROM schema_migrations WHERE version = ?`, mappingMigration014).Scan(&appliedAt); err != nil {
		t.Fatalf("014 migration record missing: %v", err)
	}

	// Existing workload gets default '{}', existing task gets default '', no synthetic targets created.
	var dmJSON string
	if err := db.QueryRowContext(ctx, `SELECT data_mappings_json FROM workloads WHERE id = 'wl-old'`).Scan(&dmJSON); err != nil {
		t.Fatalf("query data_mappings_json: %v", err)
	}
	if dmJSON != "{}" {
		t.Fatalf("data_mappings_json = %q, want '{}'", dmJSON)
	}
	var stage string
	if err := db.QueryRowContext(ctx, `SELECT sync_failure_stage FROM tasks WHERE id = 'tsk-old'`).Scan(&stage); err != nil {
		t.Fatalf("query sync_failure_stage: %v", err)
	}
	if stage != "" {
		t.Fatalf("sync_failure_stage = %q, want ''", stage)
	}
	var targetCount int
	if err := db.QueryRowContext(ctx, `SELECT COUNT(*) FROM workload_mapping_targets`).Scan(&targetCount); err != nil {
		t.Fatalf("count targets: %v", err)
	}
	if targetCount != 0 {
		t.Fatalf("unexpected synthetic targets = %d", targetCount)
	}

	// 3. Reopen idempotency & reconnect temp marker preservation.
	if err := db.Close(); err != nil {
		t.Fatalf("close db: %v", err)
	}
	reopened, err := OpenM5Fixture(ctx, dbPath)
	if err != nil {
		t.Fatalf("reopen db: %v", err)
	}
	t.Cleanup(func() { _ = reopened.Close() })
	// Force reconnect on pooled DB.
	reopened.SetMaxIdleConns(0)

	// Insert target, ref, and task result using new writer after reconnect.
	execMappingSQL(t, reopened, `INSERT INTO workload_mapping_targets(id,server_id,target_path,kind,workload_slug,sync_state,first_seen_at)
		VALUES ('tgt-1','srv-1','/opt/stackpier/workloads/legacy-app/config/app.yaml','file','legacy-app','synced','2026-01-01T00:00:00+08:00')`)
	execMappingSQL(t, reopened, `INSERT INTO workload_mapping_refs(target_id,workload_id,workload_slug,workload_name,raw_mapping,active,detached,updated_at)
		VALUES ('tgt-1','wl-old','legacy-app','Legacy','app.yaml:config/app.yaml',1,0,'2026-01-01T00:00:00+08:00')`)
	execMappingSQL(t, reopened, `INSERT INTO task_mapping_results(task_id,seq,target_path,kind,raw_mapping,result,updated_at)
		VALUES ('tsk-old',0,'/opt/stackpier/workloads/legacy-app/config/app.yaml','file','app.yaml:config/app.yaml','confirmed','2026-01-01T00:00:00+08:00')`)

	// Check constraints reject invalid values.
	if _, err := reopened.ExecContext(ctx, `INSERT INTO workload_mapping_targets(id,server_id,target_path,kind,workload_slug,sync_state,first_seen_at)
		VALUES ('tgt-dup','srv-1','/opt/stackpier/workloads/legacy-app/config/app.yaml','file','legacy-app','synced','2026-01-01T00:00:00+08:00')`); err == nil {
		t.Fatalf("duplicate (server_id, target_path) should fail")
	}
	if _, err := reopened.ExecContext(ctx, `UPDATE tasks SET sync_failure_stage='invalid' WHERE id='tsk-old'`); err == nil {
		t.Fatalf("invalid sync_failure_stage should fail CHECK constraint")
	}
	if _, err := reopened.ExecContext(ctx, `UPDATE workload_mapping_targets SET sync_state='bogus' WHERE id='tgt-1'`); err == nil {
		t.Fatalf("invalid sync_state should fail CHECK constraint")
	}

	// Deleting workload must NOT cascade-delete mapping target or ref history.
	execMappingSQL(t, reopened, `DELETE FROM workloads WHERE id = 'wl-old'`)
	var refsLeft, targetsLeft int
	if err := reopened.QueryRowContext(ctx, `SELECT COUNT(*) FROM workload_mapping_targets WHERE id = 'tgt-1'`).Scan(&targetsLeft); err != nil {
		t.Fatalf("query targetsLeft: %v", err)
	}
	if err := reopened.QueryRowContext(ctx, `SELECT COUNT(*) FROM workload_mapping_refs WHERE target_id = 'tgt-1'`).Scan(&refsLeft); err != nil {
		t.Fatalf("query refsLeft: %v", err)
	}
	if targetsLeft != 1 || refsLeft != 1 {
		t.Fatalf("deleting workload dropped history: targets=%d refs=%d, want 1,1", targetsLeft, refsLeft)
	}

	// Deleting task cascades task_mapping_results.
	execMappingSQL(t, reopened, `DELETE FROM tasks WHERE id = 'tsk-old'`)
	var taskResultsLeft int
	if err := reopened.QueryRowContext(ctx, `SELECT COUNT(*) FROM task_mapping_results WHERE task_id = 'tsk-old'`).Scan(&taskResultsLeft); err != nil {
		t.Fatalf("query taskResultsLeft: %v", err)
	}
	if taskResultsLeft != 0 {
		t.Fatalf("deleting task left task_mapping_results = %d, want 0", taskResultsLeft)
	}

	// Deleting server cascades workload_mapping_targets and workload_mapping_refs.
	execMappingSQL(t, reopened, `DELETE FROM servers WHERE id = 'srv-1'`)
	if err := reopened.QueryRowContext(ctx, `SELECT COUNT(*) FROM workload_mapping_targets`).Scan(&targetsLeft); err != nil {
		t.Fatalf("query targets after server delete: %v", err)
	}
	if err := reopened.QueryRowContext(ctx, `SELECT COUNT(*) FROM workload_mapping_refs`).Scan(&refsLeft); err != nil {
		t.Fatalf("query refs after server delete: %v", err)
	}
	if targetsLeft != 0 || refsLeft != 0 {
		t.Fatalf("deleting server left targets=%d refs=%d, want 0,0", targetsLeft, refsLeft)
	}
}

func TestMigration014_LegacyWriterFencing(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	dbPath := filepath.Join(t.TempDir(), "m5-fence.db")

	// Open a 013 connection BEFORE upgrade, prepare a task-claim statement on it.
	legacy := openLegacy013DB(t, dbPath)
	if err := ensureMigrationsTable(ctx, legacy); err != nil {
		t.Fatalf("ensureMigrationsTable: %v", err)
	}
	applyThrough013(t, legacy)
	execMappingSQL(t, legacy, `INSERT INTO servers(id,name,host,port,username,auth_type,ssh_secret,managed_root,created_at,updated_at)
		VALUES ('srv-1','s1','10.0.0.1',22,'ops','password','sec','/opt/stackpier','2026-01-01T00:00:00+08:00','2026-01-01T00:00:00+08:00')`)
	execMappingSQL(t, legacy, `INSERT INTO workloads(id,server_id,slug,name,type,spec_json,desired_state,created_at,updated_at)
		VALUES ('wl-mapped','srv-1','mapped-app','Mapped','binary','{"artifact_id":"a"}','running','2026-01-01T00:00:00+08:00','2026-01-01T00:00:00+08:00')`)
	execMappingSQL(t, legacy, `INSERT INTO tasks(id,server_id,workload_id,action,status,created_at)
		VALUES ('tsk-queued','srv-1','wl-mapped','remove','pending','2026-01-01T00:00:00+08:00')`)

	claimStmt, err := legacy.PrepareContext(ctx, `UPDATE tasks SET status = 'running' WHERE id = 'tsk-queued'`)
	if err != nil {
		t.Fatalf("prepare legacy claim: %v", err)
	}
	defer func() { _ = claimStmt.Close() }()

	// Upgrade via current store.Open (applies 014) and mark wl-mapped as using data_mappings.
	upgraded, err := OpenM5Fixture(ctx, dbPath)
	if err != nil {
		t.Fatalf("Open upgraded: %v", err)
	}
	t.Cleanup(func() { _ = upgraded.Close() })

	execMappingSQL(t, upgraded, `UPDATE workloads SET data_mappings_json = '{"file":["a:config/a"]}' WHERE id = 'wl-mapped'`)
	execMappingSQL(t, upgraded, `INSERT INTO workload_mapping_targets(id,server_id,target_path,kind,workload_slug,sync_state,first_seen_at)
		VALUES ('tgt-1','srv-1','/opt/stackpier/workloads/mapped-app/config/a','file','mapped-app','synced','2026-01-01T00:00:00+08:00')`)
	execMappingSQL(t, upgraded, `INSERT INTO workload_mapping_refs(target_id,workload_id,workload_slug,workload_name,raw_mapping,active,detached,updated_at)
		VALUES ('tgt-1','wl-mapped','mapped-app','Mapped','a:config/a',1,0,'2026-01-01T00:00:00+08:00')`)

	// 1. Pre-upgrade prepared statement claiming mapped workload task must be blocked.
	if _, err := claimStmt.ExecContext(ctx); err == nil || !strings.Contains(err.Error(), "014") {
		t.Fatalf("012/013 legacy connection claimed mapped workload task: %v", err)
	}

	// 2. All direct mutations by legacy connection on mapped workload, tasks, and mapping tables must be blocked.
	blocked := []string{
		`INSERT INTO workloads(id,server_id,slug,name,type,spec_json,data_mappings_json,desired_state,created_at,updated_at) VALUES ('wl-new','srv-1','new-m','New','binary','{}','{"file":["x:y"]}','running','now','now')`,
		`UPDATE workloads SET name = 'hacked' WHERE id = 'wl-mapped'`,
		`DELETE FROM workloads WHERE id = 'wl-mapped'`,
		`INSERT INTO tasks(id,server_id,workload_id,action,status,created_at) VALUES ('tsk-2','srv-1','wl-mapped','deploy','pending','now')`,
		`UPDATE workload_mapping_targets SET sync_state = 'unknown' WHERE id = 'tgt-1'`,
		`DELETE FROM workload_mapping_targets WHERE id = 'tgt-1'`,
		`INSERT INTO workload_mapping_targets(id,server_id,target_path,kind,workload_slug,sync_state,first_seen_at) VALUES ('tgt-2','srv-1','/opt/stackpier/workloads/x/f','file','x','synced','now')`,
		`UPDATE workload_mapping_refs SET active = 0 WHERE target_id = 'tgt-1'`,
		`DELETE FROM workload_mapping_refs WHERE target_id = 'tgt-1'`,
		`INSERT INTO task_mapping_results(task_id,seq,target_path,kind,raw_mapping,result,updated_at) VALUES ('tsk-queued',0,'/opt/stackpier/workloads/mapped-app/config/a','file','a:config/a','confirmed','now')`,
	}
	for _, q := range blocked {
		if _, err := legacy.ExecContext(ctx, q); err == nil || !strings.Contains(err.Error(), "014") {
			t.Errorf("legacy writer was not fenced for %q: err=%v", q, err)
		}
	}

	// 3. After upgraded deletes wl-mapped (leaving residual target tgt-1 for slug 'mapped-app'),
	//    legacy writer must be blocked from creating same-slug workload or deleting server with mapping history.
	execMappingSQL(t, upgraded, `DELETE FROM workloads WHERE id = 'wl-mapped'`)
	if _, err := legacy.ExecContext(ctx, `INSERT INTO workloads(id,server_id,slug,name,type,spec_json,desired_state,created_at,updated_at)
		VALUES ('wl-reuse','srv-1','mapped-app','Reuse','binary','{}','running','now','now')`); err == nil || !strings.Contains(err.Error(), "014") {
		t.Fatalf("legacy writer bypassed same-slug residual protection: %v", err)
	}
	if _, err := legacy.ExecContext(ctx, `DELETE FROM servers WHERE id = 'srv-1'`); err == nil || !strings.Contains(err.Error(), "014") {
		t.Fatalf("legacy writer deleted server with mapping history: %v", err)
	}

	// 4. Unrelated plain binary workload with clean slug remains operable by legacy writer.
	execMappingSQL(t, legacy, `INSERT INTO workloads(id,server_id,slug,name,type,spec_json,desired_state,created_at,updated_at)
		VALUES ('wl-plain','srv-1','plain-bin','Plain','binary','{}','running','now','now')`)
	execMappingSQL(t, legacy, `DELETE FROM workloads WHERE id = 'wl-plain'`)

	// 5. Upgraded writer can cleanly delete the server (cascading mapping history).
	upgraded.SetMaxIdleConns(0)
	execMappingSQL(t, upgraded, `DELETE FROM servers WHERE id = 'srv-1'`)
}
