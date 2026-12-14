package store_test

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/kongshan4219/stackpier/internal/clock"
	"github.com/kongshan4219/stackpier/internal/store"
)

func assertShanghaiRFC3339(t *testing.T, label, value string) {
	t.Helper()
	if !strings.HasSuffix(value, "+08:00") {
		t.Fatalf("%s = %q, want +08:00 suffix", label, value)
	}
	if _, err := time.Parse(time.RFC3339, value); err != nil {
		t.Fatalf("%s = %q is not valid RFC3339: %v", label, value, err)
	}
}

func assertSQLitePragmas(t *testing.T, ctx context.Context, db *sql.DB) {
	t.Helper()

	var journalMode string
	if err := db.QueryRowContext(ctx, `PRAGMA journal_mode`).Scan(&journalMode); err != nil {
		t.Fatalf("query PRAGMA journal_mode failed: %v", err)
	}
	if strings.ToLower(journalMode) != "wal" {
		t.Fatalf("PRAGMA journal_mode = %q, want %q", journalMode, "wal")
	}

	var foreignKeys int
	if err := db.QueryRowContext(ctx, `PRAGMA foreign_keys`).Scan(&foreignKeys); err != nil {
		t.Fatalf("query PRAGMA foreign_keys failed: %v", err)
	}
	if foreignKeys != 1 {
		t.Fatalf("PRAGMA foreign_keys = %d, want 1", foreignKeys)
	}

	var busyTimeout int
	if err := db.QueryRowContext(ctx, `PRAGMA busy_timeout`).Scan(&busyTimeout); err != nil {
		t.Fatalf("query PRAGMA busy_timeout failed: %v", err)
	}
	if busyTimeout != 5000 {
		t.Fatalf("PRAGMA busy_timeout = %d, want 5000", busyTimeout)
	}
}

func TestOpen_PragmasMigrationsAndMasterKeySync(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	dbPath := filepath.Join(t.TempDir(), "nested", "data", "stackpier.db")

	db, err := store.OpenM5Fixture(ctx, dbPath)
	if err != nil {
		t.Fatalf("Open(%q) failed: %v", dbPath, err)
	}
	closedFirst := false
	t.Cleanup(func() {
		if !closedFirst {
			_ = db.Close()
		}
	})

	assertSQLitePragmas(t, ctx, db)

	// Verify schema_migrations contains embedded migrations through 015_mapping_deletion_evidence.sql with +08:00 applied_at.
	var migrationCount int
	if err := db.QueryRowContext(ctx, `SELECT COUNT(*) FROM schema_migrations`).Scan(&migrationCount); err != nil {
		t.Fatalf("count schema_migrations failed: %v", err)
	}
	if migrationCount != 15 {
		t.Fatalf("schema_migrations count = %d, want 15", migrationCount)
	}

	var appliedAt string
	if err := db.QueryRowContext(
		ctx,
		`SELECT applied_at FROM schema_migrations WHERE version = ?`,
		"001_init.sql",
	).Scan(&appliedAt); err != nil {
		t.Fatalf("query 001_init.sql migration record failed: %v", err)
	}
	assertShanghaiRFC3339(t, "schema_migrations.applied_at (001_init.sql)", appliedAt)

	var appliedAt002 string
	if err := db.QueryRowContext(
		ctx,
		`SELECT applied_at FROM schema_migrations WHERE version = ?`,
		"002_servers.sql",
	).Scan(&appliedAt002); err != nil {
		t.Fatalf("query 002_servers.sql migration record failed: %v", err)
	}
	assertShanghaiRFC3339(t, "schema_migrations.applied_at (002_servers.sql)", appliedAt002)

	var appliedAt003 string
	if err := db.QueryRowContext(
		ctx,
		`SELECT applied_at FROM schema_migrations WHERE version = ?`,
		"003_metric_samples.sql",
	).Scan(&appliedAt003); err != nil {
		t.Fatalf("query 003_metric_samples.sql migration record failed: %v", err)
	}
	assertShanghaiRFC3339(t, "schema_migrations.applied_at (003_metric_samples.sql)", appliedAt003)

	var appliedAt004 string
	if err := db.QueryRowContext(
		ctx,
		`SELECT applied_at FROM schema_migrations WHERE version = ?`,
		"004_artifacts.sql",
	).Scan(&appliedAt004); err != nil {
		t.Fatalf("query 004_artifacts.sql migration record failed: %v", err)
	}
	assertShanghaiRFC3339(t, "schema_migrations.applied_at (004_artifacts.sql)", appliedAt004)

	var appliedAt005 string
	if err := db.QueryRowContext(
		ctx,
		`SELECT applied_at FROM schema_migrations WHERE version = ?`,
		"005_workloads.sql",
	).Scan(&appliedAt005); err != nil {
		t.Fatalf("query 005_workloads.sql migration record failed: %v", err)
	}
	assertShanghaiRFC3339(t, "schema_migrations.applied_at (005_workloads.sql)", appliedAt005)

	var appliedAt006 string
	if err := db.QueryRowContext(
		ctx,
		`SELECT applied_at FROM schema_migrations WHERE version = ?`,
		"006_tasks.sql",
	).Scan(&appliedAt006); err != nil {
		t.Fatalf("query 006_tasks.sql migration record failed: %v", err)
	}
	assertShanghaiRFC3339(t, "schema_migrations.applied_at (006_tasks.sql)", appliedAt006)

	// Verify the complete set of migrated tables.
	rows, err := db.QueryContext(
		ctx,
		`SELECT name FROM sqlite_master WHERE type = 'table' AND name NOT LIKE 'sqlite_%' ORDER BY name`,
	)
	if err != nil {
		t.Fatalf("query sqlite_master failed: %v", err)
	}
	var tables []string
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			_ = rows.Close()
			t.Fatalf("scan table name failed: %v", err)
		}
		tables = append(tables, name)
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		t.Fatalf("iterate sqlite_master rows failed: %v", err)
	}
	_ = rows.Close()

	wantTables := []string{"artifact_pending_deletes", "artifacts", "compose_deployed_containers", "compose_deployed_mounts", "compose_deployed_volume_bindings", "compose_engine_history", "compose_volume_attempts", "compose_volume_deploy_sources", "compose_volume_items", "compose_volume_origins", "docker_volume_delete_results", "docker_volume_mount_scans", "docker_volume_mounts", "docker_volume_roles", "docker_volumes", "metric_samples", "schema_migrations", "servers", "system_settings", "task_executions", "task_mapping_results", "tasks", "workload_artifact_refs", "workload_env_history", "workload_mapping_refs", "workload_mapping_targets", "workloads"}
	if !slices.Equal(tables, wantTables) {
		t.Fatalf("tables = %v, want %v", tables, wantTables)
	}

	// Missing setting must preserve sql.ErrNoRows for errors.Is checks.
	if _, err := store.GetSetting(ctx, db, store.SettingKeyMasterKey); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("GetSetting(master_key) before sync err = %v, want sql.ErrNoRows", err)
	}
	if _, err := store.GetSetting(ctx, db, "nonexistent_key"); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("GetSetting(nonexistent_key) err = %v, want sql.ErrNoRows", err)
	}

	// First sync inserts key-v1 and writes +08:00 updated_at.
	changed, err := store.SyncMasterKey(ctx, db, "key-v1")
	if err != nil {
		t.Fatalf("SyncMasterKey(key-v1) failed: %v", err)
	}
	if !changed {
		t.Fatal("SyncMasterKey(key-v1) changed = false, want true")
	}

	gotVal, err := store.GetSetting(ctx, db, store.SettingKeyMasterKey)
	if err != nil {
		t.Fatalf("GetSetting(master_key) failed: %v", err)
	}
	if gotVal != "key-v1" {
		t.Fatalf("GetSetting(master_key) = %q, want %q", gotVal, "key-v1")
	}

	var updatedAtV1 string
	if err := db.QueryRowContext(
		ctx,
		`SELECT updated_at FROM system_settings WHERE key = ?`,
		store.SettingKeyMasterKey,
	).Scan(&updatedAtV1); err != nil {
		t.Fatalf("query updated_at failed: %v", err)
	}
	assertShanghaiRFC3339(t, "system_settings.updated_at (v1)", updatedAtV1)

	// Set a distinct historical sentinel timestamp to deterministically prove
	// syncing the same value does not rewrite the row or bump updated_at.
	const sentinelUpdatedAt = "2020-01-02T03:04:05+08:00"
	if _, err := db.ExecContext(
		ctx,
		`UPDATE system_settings SET updated_at = ? WHERE key = ?`,
		sentinelUpdatedAt,
		store.SettingKeyMasterKey,
	); err != nil {
		t.Fatalf("set sentinel updated_at failed: %v", err)
	}

	changed, err = store.SyncMasterKey(ctx, db, "key-v1")
	if err != nil {
		t.Fatalf("second SyncMasterKey(key-v1) failed: %v", err)
	}
	if changed {
		t.Fatal("second SyncMasterKey(key-v1) changed = true, want false")
	}

	var updatedAfterNoop string
	if err := db.QueryRowContext(
		ctx,
		`SELECT updated_at FROM system_settings WHERE key = ?`,
		store.SettingKeyMasterKey,
	).Scan(&updatedAfterNoop); err != nil {
		t.Fatalf("query updated_at after no-op sync failed: %v", err)
	}
	if updatedAfterNoop != sentinelUpdatedAt {
		t.Fatalf("updated_at after no-op sync = %q, want unchanged %q", updatedAfterNoop, sentinelUpdatedAt)
	}

	// Different master_key overwrites value and refreshes updated_at with +08:00.
	changed, err = store.SyncMasterKey(ctx, db, "key-v2")
	if err != nil {
		t.Fatalf("SyncMasterKey(key-v2) failed: %v", err)
	}
	if !changed {
		t.Fatal("SyncMasterKey(key-v2) changed = false, want true")
	}

	gotVal, err = store.GetSetting(ctx, db, store.SettingKeyMasterKey)
	if err != nil {
		t.Fatalf("GetSetting(master_key) after update failed: %v", err)
	}
	if gotVal != "key-v2" {
		t.Fatalf("GetSetting(master_key) = %q, want %q", gotVal, "key-v2")
	}

	var updatedAtV2 string
	if err := db.QueryRowContext(
		ctx,
		`SELECT updated_at FROM system_settings WHERE key = ?`,
		store.SettingKeyMasterKey,
	).Scan(&updatedAtV2); err != nil {
		t.Fatalf("query updated_at after update failed: %v", err)
	}
	assertShanghaiRFC3339(t, "system_settings.updated_at (v2)", updatedAtV2)
	if updatedAtV2 == sentinelUpdatedAt {
		t.Fatalf("updated_at after value update stayed %q, want refreshed timestamp", updatedAtV2)
	}

	// Close and re-open the same database to verify migration idempotency and persistence.
	if err := db.Close(); err != nil {
		t.Fatalf("close first db handle failed: %v", err)
	}
	closedFirst = true

	reopened, err := store.OpenM5Fixture(ctx, dbPath)
	if err != nil {
		t.Fatalf("re-open Open(%q) failed: %v", dbPath, err)
	}
	t.Cleanup(func() {
		_ = reopened.Close()
	})

	assertSQLitePragmas(t, ctx, reopened)

	var reopenedMigrationCount int
	if err := reopened.QueryRowContext(ctx, `SELECT COUNT(*) FROM schema_migrations`).Scan(&reopenedMigrationCount); err != nil {
		t.Fatalf("count schema_migrations after reopen failed: %v", err)
	}
	if reopenedMigrationCount != 15 {
		t.Fatalf("schema_migrations count after reopen = %d, want 15", reopenedMigrationCount)
	}

	var reopenedAppliedAt string
	if err := reopened.QueryRowContext(
		ctx,
		`SELECT applied_at FROM schema_migrations WHERE version = ?`,
		"001_init.sql",
	).Scan(&reopenedAppliedAt); err != nil {
		t.Fatalf("query applied_at after reopen failed: %v", err)
	}
	if reopenedAppliedAt != appliedAt {
		t.Fatalf("applied_at after reopen = %q, want original %q", reopenedAppliedAt, appliedAt)
	}

	var reopenedAppliedAt002 string
	if err := reopened.QueryRowContext(
		ctx,
		`SELECT applied_at FROM schema_migrations WHERE version = ?`,
		"002_servers.sql",
	).Scan(&reopenedAppliedAt002); err != nil {
		t.Fatalf("query 002_servers.sql applied_at after reopen failed: %v", err)
	}
	if reopenedAppliedAt002 != appliedAt002 {
		t.Fatalf("002_servers.sql applied_at after reopen = %q, want original %q", reopenedAppliedAt002, appliedAt002)
	}

	var reopenedAppliedAt003 string
	if err := reopened.QueryRowContext(
		ctx,
		`SELECT applied_at FROM schema_migrations WHERE version = ?`,
		"003_metric_samples.sql",
	).Scan(&reopenedAppliedAt003); err != nil {
		t.Fatalf("query 003_metric_samples.sql applied_at after reopen failed: %v", err)
	}
	if reopenedAppliedAt003 != appliedAt003 {
		t.Fatalf("003_metric_samples.sql applied_at after reopen = %q, want original %q", reopenedAppliedAt003, appliedAt003)
	}

	var reopenedAppliedAt004 string
	if err := reopened.QueryRowContext(
		ctx,
		`SELECT applied_at FROM schema_migrations WHERE version = ?`,
		"004_artifacts.sql",
	).Scan(&reopenedAppliedAt004); err != nil {
		t.Fatalf("query 004_artifacts.sql applied_at after reopen failed: %v", err)
	}
	if reopenedAppliedAt004 != appliedAt004 {
		t.Fatalf("004_artifacts.sql applied_at after reopen = %q, want original %q", reopenedAppliedAt004, appliedAt004)
	}

	var reopenedAppliedAt005 string
	if err := reopened.QueryRowContext(
		ctx,
		`SELECT applied_at FROM schema_migrations WHERE version = ?`,
		"005_workloads.sql",
	).Scan(&reopenedAppliedAt005); err != nil {
		t.Fatalf("query 005_workloads.sql applied_at after reopen failed: %v", err)
	}
	if reopenedAppliedAt005 != appliedAt005 {
		t.Fatalf("005_workloads.sql applied_at after reopen = %q, want original %q", reopenedAppliedAt005, appliedAt005)
	}

	var reopenedAppliedAt006 string
	if err := reopened.QueryRowContext(
		ctx,
		`SELECT applied_at FROM schema_migrations WHERE version = ?`,
		"006_tasks.sql",
	).Scan(&reopenedAppliedAt006); err != nil {
		t.Fatalf("query 006_tasks.sql applied_at after reopen failed: %v", err)
	}
	if reopenedAppliedAt006 != appliedAt006 {
		t.Fatalf("006_tasks.sql applied_at after reopen = %q, want original %q", reopenedAppliedAt006, appliedAt006)
	}

	gotVal, err = store.GetSetting(ctx, reopened, store.SettingKeyMasterKey)
	if err != nil {
		t.Fatalf("GetSetting after reopen failed: %v", err)
	}
	if gotVal != "key-v2" {
		t.Fatalf("GetSetting after reopen = %q, want %q", gotVal, "key-v2")
	}

	changed, err = store.SyncMasterKey(ctx, reopened, "key-v2")
	if err != nil {
		t.Fatalf("SyncMasterKey(key-v2) after reopen failed: %v", err)
	}
	if changed {
		t.Fatal("SyncMasterKey(key-v2) after reopen changed = true, want false")
	}
}

func TestOpen_ConcurrentWritesDoNotTriggerSQLiteBusy(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	dbPath := filepath.Join(t.TempDir(), "concurrent.db")

	db, err := store.OpenM5Fixture(ctx, dbPath)
	if err != nil {
		t.Fatalf("Open(%q) failed: %v", dbPath, err)
	}
	t.Cleanup(func() {
		_ = db.Close()
	})

	const (
		workers       = 16
		writesPerTask = 20
	)

	start := make(chan struct{})
	errCh := make(chan error, workers*writesPerTask)
	var wg sync.WaitGroup

	for workerID := 0; workerID < workers; workerID++ {
		workerID := workerID
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start

			key := fmt.Sprintf("worker_%02d", workerID)
			for iter := 0; iter < writesPerTask; iter++ {
				val := fmt.Sprintf("value_%02d_%02d", workerID, iter)
				now := clock.FormatRFC3339(clock.Now())
				if _, err := db.ExecContext(
					ctx,
					`INSERT INTO system_settings (key, value, updated_at) VALUES (?, ?, ?)
					 ON CONFLICT(key) DO UPDATE SET value = excluded.value, updated_at = excluded.updated_at`,
					key,
					val,
					now,
				); err != nil {
					errCh <- fmt.Errorf("worker %d iter %d write failed: %w", workerID, iter, err)
					return
				}
			}
		}()
	}

	close(start)
	wg.Wait()
	close(errCh)

	for err := range errCh {
		t.Errorf("concurrent write error: %v", err)
	}
	if t.Failed() {
		return
	}

	for workerID := 0; workerID < workers; workerID++ {
		key := fmt.Sprintf("worker_%02d", workerID)
		wantVal := fmt.Sprintf("value_%02d_%02d", workerID, writesPerTask-1)
		gotVal, err := store.GetSetting(ctx, db, key)
		if err != nil {
			t.Fatalf("GetSetting(%q) failed: %v", key, err)
		}
		if gotVal != wantVal {
			t.Fatalf("GetSetting(%q) = %q, want %q", key, gotVal, wantVal)
		}
	}
}

func TestOpen_RejectsInvalidPathAndCanceledContext(t *testing.T) {
	t.Parallel()

	ctx := context.Background()

	t.Run("empty path", func(t *testing.T) {
		t.Parallel()
		db, err := store.OpenM5Fixture(ctx, "")
		if err == nil {
			_ = db.Close()
			t.Fatal("Open(\"\") succeeded, want error")
		}
	})

	t.Run("whitespace path", func(t *testing.T) {
		t.Parallel()
		db, err := store.OpenM5Fixture(ctx, "   \t\n  ")
		if err == nil {
			_ = db.Close()
			t.Fatal("Open(whitespace) succeeded, want error")
		}
	})

	t.Run("path is existing directory", func(t *testing.T) {
		t.Parallel()
		dir := t.TempDir()
		db, err := store.OpenM5Fixture(ctx, dir)
		if err == nil {
			_ = db.Close()
			t.Fatalf("Open(%q) on directory succeeded, want error", dir)
		}
	})

	t.Run("parent path is regular file", func(t *testing.T) {
		t.Parallel()
		parentFile := filepath.Join(t.TempDir(), "not-a-dir")
		if err := os.WriteFile(parentFile, []byte("x"), 0o600); err != nil {
			t.Fatalf("create regular file failed: %v", err)
		}
		db, err := store.OpenM5Fixture(ctx, filepath.Join(parentFile, "stackpier.db"))
		if err == nil {
			_ = db.Close()
			t.Fatal("Open with file as parent directory succeeded, want error")
		}
	})

	t.Run("canceled context closes handle cleanly", func(t *testing.T) {
		t.Parallel()
		canceledCtx, cancel := context.WithCancel(context.Background())
		cancel()

		dbPath := filepath.Join(t.TempDir(), "canceled.db")
		db, err := store.OpenM5Fixture(canceledCtx, dbPath)
		if err == nil {
			_ = db.Close()
			t.Fatal("Open with canceled context succeeded, want error")
		}
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("Open with canceled context err = %v, want context.Canceled", err)
		}
	})

	t.Run("corrupted database file closes handle cleanly", func(t *testing.T) {
		t.Parallel()
		dbPath := filepath.Join(t.TempDir(), "corrupt.db")
		if err := os.WriteFile(dbPath, []byte("not a valid sqlite database file"), 0o600); err != nil {
			t.Fatalf("write corrupt file failed: %v", err)
		}

		db, err := store.OpenM5Fixture(ctx, dbPath)
		if err == nil {
			_ = db.Close()
			t.Fatal("Open on corrupted file succeeded, want error")
		}
		if err := os.Remove(dbPath); err != nil {
			t.Fatalf("remove corrupt db after failed Open failed (possible leaked handle): %v", err)
		}
	})
}

func TestSyncMasterKey_ValidationAndSecretRedaction(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	dbPath := filepath.Join(t.TempDir(), "validation.db")

	db, err := store.OpenM5Fixture(ctx, dbPath)
	if err != nil {
		t.Fatalf("Open(%q) failed: %v", dbPath, err)
	}
	closed := false
	t.Cleanup(func() {
		if !closed {
			_ = db.Close()
		}
	})

	for _, invalidKey := range []string{"", " ", "   \t\r\n  "} {
		changed, err := store.SyncMasterKey(ctx, db, invalidKey)
		if err == nil {
			t.Fatalf("SyncMasterKey(%q) succeeded, want error", invalidKey)
		}
		if changed {
			t.Fatalf("SyncMasterKey(%q) changed = true, want false", invalidKey)
		}
	}

	if _, err := store.GetSetting(ctx, db, store.SettingKeyMasterKey); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("GetSetting after rejected sync err = %v, want sql.ErrNoRows", err)
	}

	if changed, err := store.SyncMasterKey(ctx, nil, "valid-key"); err == nil || changed {
		t.Fatalf("SyncMasterKey(nil db) = (%v, %v), want (false, error)", changed, err)
	}
	if _, err := store.GetSetting(ctx, nil, store.SettingKeyMasterKey); err == nil {
		t.Fatal("GetSetting(nil db) succeeded, want error")
	}

	// Ensure DB errors never leak the masterKey plaintext.
	if err := db.Close(); err != nil {
		t.Fatalf("close db failed: %v", err)
	}
	closed = true

	const secretKey = "ultra-secret-master-key-do-not-leak-9f8e7d"
	changed, err := store.SyncMasterKey(ctx, db, secretKey)
	if err == nil {
		t.Fatal("SyncMasterKey on closed db succeeded, want error")
	}
	if changed {
		t.Fatal("SyncMasterKey on closed db changed = true, want false")
	}
	if strings.Contains(err.Error(), secretKey) {
		t.Fatalf("SyncMasterKey error leaked masterKey plaintext: %v", err)
	}
}

func TestOpen_EnforcesForeignKeyConstraint(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	dbPath := filepath.Join(t.TempDir(), "fk.db")

	db, err := store.OpenM5Fixture(ctx, dbPath)
	if err != nil {
		t.Fatalf("Open(%q) failed: %v", dbPath, err)
	}
	t.Cleanup(func() {
		_ = db.Close()
	})

	if _, err := db.ExecContext(ctx, `
		CREATE TABLE fk_parent (id TEXT PRIMARY KEY);
		CREATE TABLE fk_child (
			id TEXT PRIMARY KEY,
			parent_id TEXT NOT NULL REFERENCES fk_parent(id)
		);
	`); err != nil {
		t.Fatalf("create fk test tables failed: %v", err)
	}

	if _, err := db.ExecContext(ctx, `INSERT INTO fk_child (id, parent_id) VALUES ('c1', 'missing-parent')`); err == nil {
		t.Fatal("insert orphan child succeeded, want foreign key constraint error")
	}
}

func TestOpen_ConnectionPragmasSurviveReconnect(t *testing.T) {
	t.Parallel()

	setupDB := func(t *testing.T, ctx context.Context) *sql.DB {
		t.Helper()
		dbPath := filepath.Join(t.TempDir(), "reconnect.db")
		db, err := store.OpenM5Fixture(ctx, dbPath)
		if err != nil {
			t.Fatalf("Open(%q) failed: %v", dbPath, err)
		}
		t.Cleanup(func() {
			_ = db.Close()
		})

		if _, err := db.ExecContext(ctx, `
			CREATE TABLE fk_parent (id TEXT PRIMARY KEY);
			CREATE TABLE fk_child (
				id TEXT PRIMARY KEY,
				parent_id TEXT NOT NULL REFERENCES fk_parent(id)
			);
		`); err != nil {
			t.Fatalf("create fk test tables failed: %v", err)
		}

		assertSQLitePragmas(t, ctx, db)
		return db
	}

	assertAfterReconnect := func(t *testing.T, ctx context.Context, db *sql.DB) {
		t.Helper()
		assertSQLitePragmas(t, ctx, db)
		if _, err := db.ExecContext(ctx, `INSERT INTO fk_child (id, parent_id) VALUES ('c1', 'missing-parent')`); err == nil {
			t.Fatal("insert orphan child after reconnect succeeded, want foreign key constraint error")
		}
	}

	t.Run("interrupted query forces physical reconnect", func(t *testing.T) {
		t.Parallel()

		ctx := context.Background()
		db := setupDB(t, ctx)

		// Interrupt an actively running infinite recursive CTE so modernc.org/sqlite
		// calls sqlite3_interrupt, reports IsValid() == false, and database/sql
		// discards the physical connection.
		queryCtx, cancel := context.WithCancel(ctx)
		defer cancel()

		errCh := make(chan error, 1)
		go func() {
			var maxVal int64
			errCh <- db.QueryRowContext(
				queryCtx,
				`WITH RECURSIVE cnt(x) AS (SELECT 1 UNION ALL SELECT x + 1 FROM cnt) SELECT MAX(x) FROM cnt`,
			).Scan(&maxVal)
		}()

		deadline := time.Now().Add(2 * time.Second)
		for db.Stats().InUse == 0 {
			if time.Now().After(deadline) {
				cancel()
				t.Fatal("timed out waiting for recursive query to acquire connection")
			}
			time.Sleep(time.Millisecond)
		}
		time.Sleep(10 * time.Millisecond)
		cancel()

		if err := <-errCh; err == nil {
			t.Fatal("interrupted recursive query unexpectedly succeeded")
		}

		if open := db.Stats().OpenConnections; open != 0 {
			t.Fatalf("OpenConnections after interrupted query = %d, want 0 (physical connection discarded)", open)
		}

		assertAfterReconnect(t, ctx, db)
	})

	t.Run("driver.ErrBadConn forces physical reconnect", func(t *testing.T) {
		t.Parallel()

		ctx := context.Background()
		db := setupDB(t, ctx)

		conn, err := db.Conn(ctx)
		if err != nil {
			t.Fatalf("db.Conn failed: %v", err)
		}
		if err := conn.Raw(func(any) error { return driver.ErrBadConn }); !errors.Is(err, driver.ErrBadConn) {
			_ = conn.Close()
			t.Fatalf("conn.Raw err = %v, want driver.ErrBadConn", err)
		}
		_ = conn.Close()

		if open := db.Stats().OpenConnections; open != 0 {
			t.Fatalf("OpenConnections after driver.ErrBadConn = %d, want 0 (physical connection discarded)", open)
		}

		assertAfterReconnect(t, ctx, db)
	})

	t.Run("canceled BeginTx preserves pragmas", func(t *testing.T) {
		t.Parallel()

		ctx := context.Background()
		db := setupDB(t, ctx)

		txCtx, cancel := context.WithCancel(ctx)
		tx, err := db.BeginTx(txCtx, nil)
		if err != nil {
			cancel()
			t.Fatalf("BeginTx failed: %v", err)
		}
		cancel()

		// Wait until Tx.awaitDone rolls back the transaction.
		deadline := time.Now().Add(2 * time.Second)
		for {
			_, err := tx.ExecContext(ctx, `SELECT 1`)
			if errors.Is(err, sql.ErrTxDone) {
				break
			}
			if time.Now().After(deadline) {
				_ = tx.Rollback()
				t.Fatalf("timed out waiting for canceled tx to terminate (last err=%v)", err)
			}
			time.Sleep(time.Millisecond)
		}
		_ = tx.Rollback()

		assertAfterReconnect(t, ctx, db)
	})
}

func TestOpen_TightensDirectoryAndFilePermissions(t *testing.T) {
	t.Parallel()

	if runtime.GOOS == "windows" {
		t.Skip("skipping POSIX 0700/0600 permission assertions on Windows where POSIX mode bits are not enforced")
	}

	ctx := context.Background()
	root := t.TempDir()
	outerDir := filepath.Join(root, "secure-outer")
	innerDir := filepath.Join(outerDir, "secure-inner")
	dbPath := filepath.Join(innerDir, "stackpier.db")

	db, err := store.OpenM5Fixture(ctx, dbPath)
	if err != nil {
		t.Fatalf("Open(%q) failed: %v", dbPath, err)
	}
	closed := false
	t.Cleanup(func() {
		if !closed {
			_ = db.Close()
		}
	})

	for _, dir := range []string{outerDir, innerDir} {
		info, err := os.Stat(dir)
		if err != nil {
			t.Fatalf("os.Stat(%q) failed: %v", dir, err)
		}
		if got := info.Mode().Perm(); got != 0o700 {
			t.Fatalf("created parent directory %q perm = %04o, want 0700", dir, got)
		}
	}

	dbInfo, err := os.Stat(dbPath)
	if err != nil {
		t.Fatalf("os.Stat(%q) failed: %v", dbPath, err)
	}
	if got := dbInfo.Mode().Perm(); got != 0o600 {
		t.Fatalf("sqlite database file %q perm = %04o, want 0600", dbPath, got)
	}

	// Verify an existing overly-permissive database file is tightened back to 0600 on reopen.
	if err := db.Close(); err != nil {
		t.Fatalf("close db failed: %v", err)
	}
	closed = true

	if err := os.Chmod(dbPath, 0o644); err != nil {
		t.Fatalf("os.Chmod(%q, 0644) failed: %v", dbPath, err)
	}

	reopened, err := store.OpenM5Fixture(ctx, dbPath)
	if err != nil {
		t.Fatalf("reopen Open(%q) failed: %v", dbPath, err)
	}
	t.Cleanup(func() {
		_ = reopened.Close()
	})

	reopenedInfo, err := os.Stat(dbPath)
	if err != nil {
		t.Fatalf("os.Stat(%q) after reopen failed: %v", dbPath, err)
	}
	if got := reopenedInfo.Mode().Perm(); got != 0o600 {
		t.Fatalf("reopened sqlite database file %q perm = %04o, want 0600", dbPath, got)
	}
}

func TestOpen_MetricSamplesMigrationAndCascadeDelete(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	dbPath := filepath.Join(t.TempDir(), "metric-samples.db")

	db, err := store.OpenM5Fixture(ctx, dbPath)
	if err != nil {
		t.Fatalf("Open(%q) failed: %v", dbPath, err)
	}
	t.Cleanup(func() {
		_ = db.Close()
	})

	// Verify metric_samples table exists.
	var tableCount int
	if err := db.QueryRowContext(
		ctx,
		`SELECT COUNT(*) FROM sqlite_master WHERE type = 'table' AND name = 'metric_samples'`,
	).Scan(&tableCount); err != nil {
		t.Fatalf("check metric_samples table failed: %v", err)
	}
	if tableCount != 1 {
		t.Fatalf("metric_samples table count = %d, want 1", tableCount)
	}

	// Verify idx_metric_samples_server_time index exists on metric_samples.
	var indexCount int
	if err := db.QueryRowContext(
		ctx,
		`SELECT COUNT(*) FROM sqlite_master WHERE type = 'index' AND name = 'idx_metric_samples_server_time' AND tbl_name = 'metric_samples'`,
	).Scan(&indexCount); err != nil {
		t.Fatalf("check idx_metric_samples_server_time index failed: %v", err)
	}
	if indexCount != 1 {
		t.Fatalf("idx_metric_samples_server_time index count = %d, want 1", indexCount)
	}

	now := clock.FormatRFC3339(clock.Now())

	// Orphan sample referencing a nonexistent server must be rejected by foreign key constraint.
	if _, err := db.ExecContext(ctx, `
		INSERT INTO metric_samples (
			server_id, collected_at, cpu_percent, load_1, load_5, load_15,
			mem_used_bytes, mem_total_bytes, disk_used_bytes, disk_total_bytes,
			disks_json, net_rx_bytes_per_sec, net_tx_bytes_per_sec, uptime_sec
		) VALUES (?, ?, 12.5, 0.2, 0.3, 0.4, 100, 200, 300, 400, '[]', 10.5, 20.5, 1000)
	`, "missing-server", now); err == nil {
		t.Fatal("insert orphan metric_sample succeeded, want foreign key constraint error")
	}

	// Insert two servers and metric samples for each.
	for _, srvID := range []string{"srv-cascade-1", "srv-cascade-2"} {
		if _, err := db.ExecContext(ctx, `
			INSERT INTO servers (
				id, name, host, port, username, auth_type, ssh_secret, created_at, updated_at
			) VALUES (?, ?, '127.0.0.1', 22, 'root', 'password', 'secret', ?, ?)
		`, srvID, "server-"+srvID, now, now); err != nil {
			t.Fatalf("insert server %s failed: %v", srvID, err)
		}
	}

	for _, entry := range []struct {
		serverID    string
		collectedAt string
	}{
		{"srv-cascade-1", "2026-12-01T10:00:00+08:00"},
		{"srv-cascade-1", "2026-12-01T10:00:30+08:00"},
		{"srv-cascade-2", "2026-12-01T10:00:00+08:00"},
	} {
		if _, err := db.ExecContext(ctx, `
			INSERT INTO metric_samples (
				server_id, collected_at, cpu_percent, load_1, load_5, load_15,
				mem_used_bytes, mem_total_bytes, disk_used_bytes, disk_total_bytes,
				uptime_sec
			) VALUES (?, ?, 25.0, 0.5, 0.4, 0.3, 1024, 2048, 4096, 8192, 3600)
		`, entry.serverID, entry.collectedAt); err != nil {
			t.Fatalf("insert metric_sample for %s failed: %v", entry.serverID, err)
		}
	}

	// Delete srv-cascade-1 and verify ON DELETE CASCADE removes only its metric_samples rows.
	if _, err := db.ExecContext(ctx, `DELETE FROM servers WHERE id = ?`, "srv-cascade-1"); err != nil {
		t.Fatalf("delete server srv-cascade-1 failed: %v", err)
	}

	var remainingSrv1 int
	if err := db.QueryRowContext(
		ctx,
		`SELECT COUNT(*) FROM metric_samples WHERE server_id = ?`,
		"srv-cascade-1",
	).Scan(&remainingSrv1); err != nil {
		t.Fatalf("count metric_samples for deleted server failed: %v", err)
	}
	if remainingSrv1 != 0 {
		t.Fatalf("remaining metric_samples for deleted server = %d, want 0 (ON DELETE CASCADE)", remainingSrv1)
	}

	var remainingSrv2 int
	if err := db.QueryRowContext(
		ctx,
		`SELECT COUNT(*) FROM metric_samples WHERE server_id = ?`,
		"srv-cascade-2",
	).Scan(&remainingSrv2); err != nil {
		t.Fatalf("count metric_samples for surviving server failed: %v", err)
	}
	if remainingSrv2 != 1 {
		t.Fatalf("remaining metric_samples for surviving server = %d, want 1", remainingSrv2)
	}
}

func TestOpen_WorkloadsMigrationConstraintsAndIdempotency(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	dbPath := filepath.Join(t.TempDir(), "workloads.db")

	db, err := store.OpenM5Fixture(ctx, dbPath)
	if err != nil {
		t.Fatalf("Open(%q) failed: %v", dbPath, err)
	}
	closed := false
	t.Cleanup(func() {
		if !closed {
			_ = db.Close()
		}
	})

	for _, tbl := range []string{"workloads", "workload_artifact_refs"} {
		var count int
		if err := db.QueryRowContext(
			ctx,
			`SELECT COUNT(*) FROM sqlite_master WHERE type = 'table' AND name = ?`,
			tbl,
		).Scan(&count); err != nil {
			t.Fatalf("check table %s failed: %v", tbl, err)
		}
		if count != 1 {
			t.Fatalf("table %s count = %d, want 1", tbl, count)
		}
	}

	for _, idx := range []struct {
		name  string
		table string
	}{
		{"idx_workloads_server_id", "workloads"},
		{"idx_workloads_type", "workloads"},
		{"idx_workload_artifact_refs_artifact", "workload_artifact_refs"},
	} {
		var count int
		if err := db.QueryRowContext(
			ctx,
			`SELECT COUNT(*) FROM sqlite_master WHERE type = 'index' AND name = ? AND tbl_name = ?`,
			idx.name,
			idx.table,
		).Scan(&count); err != nil {
			t.Fatalf("check index %s failed: %v", idx.name, err)
		}
		if count != 1 {
			t.Fatalf("index %s on %s count = %d, want 1", idx.name, idx.table, count)
		}
	}

	now := clock.FormatRFC3339(clock.Now())
	for _, srvID := range []string{"srv-wkl-1", "srv-wkl-2"} {
		if _, err := db.ExecContext(ctx, `
			INSERT INTO servers (
				id, name, host, port, username, auth_type, ssh_secret, created_at, updated_at
			) VALUES (?, ?, '127.0.0.1', 22, 'root', 'password', 'secret', ?, ?)
		`, srvID, "server-"+srvID, now, now); err != nil {
			t.Fatalf("insert server %s failed: %v", srvID, err)
		}
	}

	if _, err := db.ExecContext(ctx, `
		INSERT INTO artifacts (id, name, version, filename, sha256, size_bytes, storage_path, created_at)
		VALUES ('art-1', 'demo', 'v1', 'demo', 'deadbeef', 8, 'artifacts/deadbeef', ?)
	`, now); err != nil {
		t.Fatalf("insert artifact failed: %v", err)
	}

	// Verify all 4 spec-defined types pass the CHECK constraint and invalid type fails.
	for i, wtype := range []string{"binary", "systemd_service", "docker_compose", "systemd_timer"} {
		if _, err := db.ExecContext(ctx, `
			INSERT INTO workloads (
				id, server_id, slug, name, type, spec_json, desired_state, created_at, updated_at
			) VALUES (?, 'srv-wkl-1', ?, ?, ?, '{}', 'running', ?, ?)
		`, fmt.Sprintf("wkl-type-%d", i), fmt.Sprintf("app-%d", i), "App", wtype, now, now); err != nil {
			t.Fatalf("insert workload type %q failed: %v", wtype, err)
		}
	}
	if _, err := db.ExecContext(ctx, `
		INSERT INTO workloads (
			id, server_id, slug, name, type, spec_json, desired_state, created_at, updated_at
		) VALUES ('wkl-bad-type', 'srv-wkl-1', 'bad-type', 'Bad', 'invalid_type', '{}', 'running', ?, ?)
	`, now, now); err == nil {
		t.Fatal("insert invalid workload type succeeded, want CHECK constraint error")
	}

	// Verify UNIQUE(server_id, slug) blocks same-server duplicate and allows cross-server reuse.
	if _, err := db.ExecContext(ctx, `
		INSERT INTO workloads (
			id, server_id, slug, name, type, spec_json, desired_state, created_at, updated_at
		) VALUES ('wkl-dup', 'srv-wkl-1', 'app-0', 'Dup', 'binary', '{}', 'running', ?, ?)
	`, now, now); err == nil {
		t.Fatal("insert duplicate (server_id, slug) succeeded, want UNIQUE constraint error")
	}
	if _, err := db.ExecContext(ctx, `
		INSERT INTO workloads (
			id, server_id, slug, name, type, spec_json, desired_state, created_at, updated_at
		) VALUES ('wkl-other-srv', 'srv-wkl-2', 'app-0', 'Other', 'binary', '{}', 'running', ?, ?)
	`, now, now); err != nil {
		t.Fatalf("insert same slug on another server failed: %v", err)
	}

	// Verify server ON DELETE RESTRICT while workloads exist.
	if _, err := db.ExecContext(ctx, `DELETE FROM servers WHERE id = 'srv-wkl-2'`); err == nil {
		t.Fatal("delete server with workload succeeded, want ON DELETE RESTRICT error")
	}

	// Verify workload_artifact_refs RESTRICT on artifact and CASCADE on workload.
	if _, err := db.ExecContext(ctx, `
		INSERT INTO workload_artifact_refs (workload_id, artifact_id) VALUES ('wkl-other-srv', 'art-1')
	`); err != nil {
		t.Fatalf("insert workload_artifact_refs failed: %v", err)
	}
	if _, err := db.ExecContext(ctx, `DELETE FROM artifacts WHERE id = 'art-1'`); err == nil {
		t.Fatal("delete referenced artifact succeeded, want ON DELETE RESTRICT error")
	}
	if _, err := db.ExecContext(ctx, `DELETE FROM workloads WHERE id = 'wkl-other-srv'`); err != nil {
		t.Fatalf("delete workload failed: %v", err)
	}
	var refCount int
	if err := db.QueryRowContext(ctx, `SELECT COUNT(*) FROM workload_artifact_refs WHERE workload_id = 'wkl-other-srv'`).Scan(&refCount); err != nil {
		t.Fatalf("count cascaded workload_artifact_refs failed: %v", err)
	}
	if refCount != 0 {
		t.Fatalf("remaining workload_artifact_refs = %d, want 0", refCount)
	}
	if _, err := db.ExecContext(ctx, `DELETE FROM artifacts WHERE id = 'art-1'`); err != nil {
		t.Fatalf("delete unreferenced artifact failed: %v", err)
	}
	if _, err := db.ExecContext(ctx, `DELETE FROM servers WHERE id = 'srv-wkl-2'`); err != nil {
		t.Fatalf("delete server without workloads failed: %v", err)
	}

	// Reopen database to verify 005_workloads.sql migration idempotency.
	if err := db.Close(); err != nil {
		t.Fatalf("close db failed: %v", err)
	}
	closed = true

	reopened, err := store.OpenM5Fixture(ctx, dbPath)
	if err != nil {
		t.Fatalf("reopen db failed: %v", err)
	}
	t.Cleanup(func() {
		_ = reopened.Close()
	})
	var applied int
	if err := reopened.QueryRowContext(ctx, `SELECT COUNT(*) FROM schema_migrations WHERE version = '005_workloads.sql'`).Scan(&applied); err != nil {
		t.Fatalf("query 005_workloads.sql after reopen failed: %v", err)
	}
	if applied != 1 {
		t.Fatalf("005_workloads.sql migration rows = %d, want 1", applied)
	}
}

func TestOpen_Migration006TasksSchemaAndConstraints(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	dbPath := filepath.Join(t.TempDir(), "tasks.db")

	db, err := store.OpenM5Fixture(ctx, dbPath)
	if err != nil {
		t.Fatalf("Open(%q) failed: %v", dbPath, err)
	}
	closed := false
	t.Cleanup(func() {
		if !closed {
			_ = db.Close()
		}
	})

	// Verify expected columns on tasks table.
	rows, err := db.QueryContext(ctx, `PRAGMA table_info(tasks)`)
	if err != nil {
		t.Fatalf("PRAGMA table_info(tasks) failed: %v", err)
	}
	var taskCols []string
	for rows.Next() {
		var (
			cid        int
			name, ctyp string
			notnull    int
			dflt       sql.NullString
			pk         int
		)
		if err := rows.Scan(&cid, &name, &ctyp, &notnull, &dflt, &pk); err != nil {
			_ = rows.Close()
			t.Fatalf("scan tasks column failed: %v", err)
		}
		taskCols = append(taskCols, name)
	}
	_ = rows.Close()
	wantTaskCols := []string{
		"id", "server_id", "workload_id", "action", "status",
		"payload_json", "output", "error_code", "error_message",
		"started_at", "finished_at", "created_at", "sync_failure_stage",
	}
	if !slices.Equal(taskCols, wantTaskCols) {
		t.Fatalf("tasks columns = %v, want %v", taskCols, wantTaskCols)
	}

	// Verify expected columns on task_executions table.
	execRows, err := db.QueryContext(ctx, `PRAGMA table_info(task_executions)`)
	if err != nil {
		t.Fatalf("PRAGMA table_info(task_executions) failed: %v", err)
	}
	var execCols []string
	for execRows.Next() {
		var (
			cid        int
			name, ctyp string
			notnull    int
			dflt       sql.NullString
			pk         int
		)
		if err := execRows.Scan(&cid, &name, &ctyp, &notnull, &dflt, &pk); err != nil {
			_ = execRows.Close()
			t.Fatalf("scan task_executions column failed: %v", err)
		}
		execCols = append(execCols, name)
	}
	_ = execRows.Close()
	wantExecCols := []string{"task_id", "workload_id", "artifact_id", "input_json", "created_at"}
	if !slices.Equal(execCols, wantExecCols) {
		t.Fatalf("task_executions columns = %v, want %v", execCols, wantExecCols)
	}

	// Verify all required indexes exist.
	for _, idx := range []struct {
		name  string
		table string
	}{
		{"idx_tasks_active_workload", "tasks"},
		{"idx_tasks_workload_created", "tasks"},
		{"idx_tasks_server_created", "tasks"},
		{"idx_tasks_status_created", "tasks"},
		{"idx_task_executions_artifact", "task_executions"},
	} {
		var count int
		if err := db.QueryRowContext(
			ctx,
			`SELECT COUNT(*) FROM sqlite_master WHERE type = 'index' AND name = ? AND tbl_name = ?`,
			idx.name, idx.table,
		).Scan(&count); err != nil {
			t.Fatalf("query index %s failed: %v", idx.name, err)
		}
		if count != 1 {
			t.Fatalf("index %s on %s count = %d, want 1", idx.name, idx.table, count)
		}
	}

	now := clock.FormatRFC3339(clock.Now())
	for _, srvID := range []string{"srv-tsk-1", "srv-tsk-2"} {
		if _, err := db.ExecContext(ctx, `
			INSERT INTO servers (id, name, host, port, username, auth_type, ssh_secret, created_at, updated_at)
			VALUES (?, ?, '127.0.0.1', 22, 'root', 'password', 'secret', ?, ?)
		`, srvID, "server-"+srvID, now, now); err != nil {
			t.Fatalf("insert server %s failed: %v", srvID, err)
		}
	}
	for _, wkl := range []struct{ id, srv, slug string }{
		{"wkl-tsk-1", "srv-tsk-1", "app-1"},
		{"wkl-tsk-2", "srv-tsk-1", "app-2"},
		{"wkl-tsk-3", "srv-tsk-2", "app-3"},
	} {
		if _, err := db.ExecContext(ctx, `
			INSERT INTO workloads (id, server_id, slug, name, type, spec_json, desired_state, created_at, updated_at)
			VALUES (?, ?, ?, 'App', 'binary', '{}', 'running', ?, ?)
		`, wkl.id, wkl.srv, wkl.slug, now, now); err != nil {
			t.Fatalf("insert workload %s failed: %v", wkl.id, err)
		}
	}
	if _, err := db.ExecContext(ctx, `
		INSERT INTO artifacts (id, name, version, filename, sha256, size_bytes, storage_path, created_at)
		VALUES ('art-tsk-1', 'demo', 'v1', 'demo', 'cafe0001', 12, 'artifacts/cafe0001', ?)
	`, now); err != nil {
		t.Fatalf("insert artifact failed: %v", err)
	}

	// Verify action CHECK accepts all 6 spec-defined actions and rejects invalid values.
	for i, action := range []string{"deploy", "start", "stop", "restart", "remove", "trigger"} {
		if _, err := db.ExecContext(ctx, `
			INSERT INTO tasks (id, server_id, workload_id, action, status, created_at)
			VALUES (?, 'srv-tsk-1', 'wkl-tsk-1', ?, 'succeeded', ?)
		`, fmt.Sprintf("tsk-act-%d", i), action, now); err != nil {
			t.Fatalf("insert valid action %q failed: %v", action, err)
		}
	}
	if _, err := db.ExecContext(ctx, `
		INSERT INTO tasks (id, server_id, workload_id, action, status, created_at)
		VALUES ('tsk-bad-act', 'srv-tsk-1', 'wkl-tsk-1', 'invalid_action', 'pending', ?)
	`, now); err == nil {
		t.Fatal("insert invalid action succeeded, want CHECK constraint error")
	}

	// Verify status CHECK rejects invalid status.
	if _, err := db.ExecContext(ctx, `
		INSERT INTO tasks (id, server_id, workload_id, action, status, created_at)
		VALUES ('tsk-bad-status', 'srv-tsk-1', 'wkl-tsk-1', 'deploy', 'cancelled', ?)
	`, now); err == nil {
		t.Fatal("insert invalid status succeeded, want CHECK constraint error")
	}

	// Verify partial unique index idx_tasks_active_workload:
	// - one pending task on wkl-tsk-1 succeeds
	if _, err := db.ExecContext(ctx, `
		INSERT INTO tasks (id, server_id, workload_id, action, status, created_at)
		VALUES ('tsk-active-1', 'srv-tsk-1', 'wkl-tsk-1', 'deploy', 'pending', ?)
	`, now); err != nil {
		t.Fatalf("insert first pending task failed: %v", err)
	}
	// - second pending task on same workload fails
	if _, err := db.ExecContext(ctx, `
		INSERT INTO tasks (id, server_id, workload_id, action, status, created_at)
		VALUES ('tsk-active-dup-pending', 'srv-tsk-1', 'wkl-tsk-1', 'restart', 'pending', ?)
	`, now); err == nil {
		t.Fatal("insert second pending task on same workload succeeded, want partial unique index violation")
	}
	// - running task on same workload also fails
	if _, err := db.ExecContext(ctx, `
		INSERT INTO tasks (id, server_id, workload_id, action, status, created_at)
		VALUES ('tsk-active-dup-running', 'srv-tsk-1', 'wkl-tsk-1', 'restart', 'running', ?)
	`, now); err == nil {
		t.Fatal("insert running task while pending exists on same workload succeeded, want partial unique index violation")
	}
	// - active task on a different workload succeeds
	if _, err := db.ExecContext(ctx, `
		INSERT INTO tasks (id, server_id, workload_id, action, status, created_at)
		VALUES ('tsk-active-2', 'srv-tsk-1', 'wkl-tsk-2', 'deploy', 'running', ?)
	`, now); err != nil {
		t.Fatalf("insert active task on different workload failed: %v", err)
	}
	// - failed/succeeded tasks on same workload remain allowed alongside active task
	if _, err := db.ExecContext(ctx, `
		INSERT INTO tasks (id, server_id, workload_id, action, status, created_at)
		VALUES ('tsk-hist-failed', 'srv-tsk-1', 'wkl-tsk-1', 'deploy', 'failed', ?)
	`, now); err != nil {
		t.Fatalf("insert historical failed task failed: %v", err)
	}
	// - once active task transitions to succeeded, a new pending task is allowed
	if _, err := db.ExecContext(ctx, `UPDATE tasks SET status = 'succeeded' WHERE id = 'tsk-active-1'`); err != nil {
		t.Fatalf("transition task to succeeded failed: %v", err)
	}
	if _, err := db.ExecContext(ctx, `
		INSERT INTO tasks (id, server_id, workload_id, action, status, created_at)
		VALUES ('tsk-active-next', 'srv-tsk-1', 'wkl-tsk-1', 'deploy', 'pending', ?)
	`, now); err != nil {
		t.Fatalf("insert new pending task after completion failed: %v", err)
	}

	// Verify task_executions FK ON DELETE RESTRICT on artifacts(id) and ON DELETE CASCADE on tasks(id).
	if _, err := db.ExecContext(ctx, `
		INSERT INTO task_executions (task_id, workload_id, artifact_id, input_json, created_at)
		VALUES ('tsk-active-next', 'wkl-tsk-1', 'art-tsk-1', '{"rev":1}', ?)
	`, now); err != nil {
		t.Fatalf("insert task_executions failed: %v", err)
	}
	if _, err := db.ExecContext(ctx, `DELETE FROM artifacts WHERE id = 'art-tsk-1'`); err == nil {
		t.Fatal("delete artifact referenced by task_executions succeeded, want ON DELETE RESTRICT error")
	}

	// Verify tasks.workload_id ON DELETE SET NULL when workload is deleted.
	if _, err := db.ExecContext(ctx, `DELETE FROM workloads WHERE id = 'wkl-tsk-1'`); err != nil {
		t.Fatalf("delete workload failed: %v", err)
	}
	var nullWorkloadID sql.NullString
	if err := db.QueryRowContext(ctx, `SELECT workload_id FROM tasks WHERE id = 'tsk-active-1'`).Scan(&nullWorkloadID); err != nil {
		t.Fatalf("query task after workload delete failed: %v", err)
	}
	if nullWorkloadID.Valid {
		t.Fatalf("tasks.workload_id after workload delete = %q, want NULL", nullWorkloadID.String)
	}

	// Deleting task cascades task_executions and releases artifact RESTRICT lock.
	if _, err := db.ExecContext(ctx, `DELETE FROM tasks WHERE id = 'tsk-active-next'`); err != nil {
		t.Fatalf("delete task failed: %v", err)
	}
	var execCount int
	if err := db.QueryRowContext(ctx, `SELECT COUNT(*) FROM task_executions WHERE task_id = 'tsk-active-next'`).Scan(&execCount); err != nil {
		t.Fatalf("count cascaded task_executions failed: %v", err)
	}
	if execCount != 0 {
		t.Fatalf("task_executions count after task delete = %d, want 0", execCount)
	}
	if _, err := db.ExecContext(ctx, `DELETE FROM artifacts WHERE id = 'art-tsk-1'`); err != nil {
		t.Fatalf("delete unreferenced artifact failed: %v", err)
	}

	// Verify tasks.server_id ON DELETE CASCADE cleans up tasks when server is removed (after workloads removed).
	if _, err := db.ExecContext(ctx, `
		INSERT INTO tasks (id, server_id, workload_id, action, status, created_at)
		VALUES ('tsk-srv2', 'srv-tsk-2', 'wkl-tsk-3', 'deploy', 'succeeded', ?)
	`, now); err != nil {
		t.Fatalf("insert task on srv-tsk-2 failed: %v", err)
	}
	if _, err := db.ExecContext(ctx, `DELETE FROM workloads WHERE id = 'wkl-tsk-3'`); err != nil {
		t.Fatalf("delete wkl-tsk-3 failed: %v", err)
	}
	if _, err := db.ExecContext(ctx, `DELETE FROM servers WHERE id = 'srv-tsk-2'`); err != nil {
		t.Fatalf("delete srv-tsk-2 failed: %v", err)
	}
	var srv2Tasks int
	if err := db.QueryRowContext(ctx, `SELECT COUNT(*) FROM tasks WHERE id = 'tsk-srv2'`).Scan(&srv2Tasks); err != nil {
		t.Fatalf("count srv-tsk-2 tasks failed: %v", err)
	}
	if srv2Tasks != 0 {
		t.Fatalf("tasks remaining after server delete = %d, want 0", srv2Tasks)
	}

	// Reopen DB to verify 006_tasks.sql idempotency.
	if err := db.Close(); err != nil {
		t.Fatalf("close db failed: %v", err)
	}
	closed = true

	reopened, err := store.OpenM5Fixture(ctx, dbPath)
	if err != nil {
		t.Fatalf("reopen db failed: %v", err)
	}
	t.Cleanup(func() { _ = reopened.Close() })

	var applied int
	if err := reopened.QueryRowContext(ctx, `SELECT COUNT(*) FROM schema_migrations WHERE version = '006_tasks.sql'`).Scan(&applied); err != nil {
		t.Fatalf("query 006_tasks.sql after reopen failed: %v", err)
	}
	if applied != 1 {
		t.Fatalf("006_tasks.sql migration rows = %d, want 1", applied)
	}
}
