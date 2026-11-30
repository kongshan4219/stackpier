package store

import (
	"context"
	"database/sql"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"testing/fstest"
	"time"

	"modernc.org/sqlite"
)

func openMigrationTestDB(t *testing.T) *sql.DB {
	t.Helper()

	ctx := context.Background()
	dbPath := filepath.Join(t.TempDir(), "migrations.db")
	baseConnector, err := sqlite.NewConnector(dbPath)
	if err != nil {
		t.Fatalf("sqlite.NewConnector(%q) failed: %v", dbPath, err)
	}
	db := sql.OpenDB(&pragmaConnector{base: baseConnector})
	db.SetMaxOpenConns(1)
	db.SetMaxIdleConns(1)
	t.Cleanup(func() {
		_ = db.Close()
	})

	if err := db.PingContext(ctx); err != nil {
		t.Fatalf("db.PingContext failed: %v", err)
	}
	if err := applyPragmas(ctx, db); err != nil {
		t.Fatalf("applyPragmas failed: %v", err)
	}
	if err := ensureMigrationsTable(ctx, db); err != nil {
		t.Fatalf("ensureMigrationsTable failed: %v", err)
	}
	return db
}

func assertMigrationShanghaiRFC3339(t *testing.T, version, value string) {
	t.Helper()
	if !strings.HasSuffix(value, "+08:00") {
		t.Fatalf("schema_migrations[%q].applied_at = %q, want +08:00 suffix", version, value)
	}
	if _, err := time.Parse(time.RFC3339, value); err != nil {
		t.Fatalf("schema_migrations[%q].applied_at = %q is invalid RFC3339: %v", version, value, err)
	}
}

func listRecordedMigrations(t *testing.T, ctx context.Context, db *sql.DB) map[string]string {
	t.Helper()

	rows, err := db.QueryContext(ctx, `SELECT version, applied_at FROM schema_migrations ORDER BY version ASC`)
	if err != nil {
		t.Fatalf("query schema_migrations failed: %v", err)
	}
	defer func() {
		_ = rows.Close()
	}()

	result := make(map[string]string)
	for rows.Next() {
		var version, appliedAt string
		if err := rows.Scan(&version, &appliedAt); err != nil {
			t.Fatalf("scan schema_migrations row failed: %v", err)
		}
		result[version] = appliedAt
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("iterate schema_migrations rows failed: %v", err)
	}
	return result
}

func TestApplyMigrations_ExecutesMultipleFilesInAscendingOrder(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	db := openMigrationTestDB(t)

	// Populate files in intentionally scrambled order, plus non-.sql entries that must be ignored.
	fsys := fstest.MapFS{
		"migrations/003_third.sql": &fstest.MapFile{
			Data: []byte(`INSERT INTO order_log (step, note) VALUES ('003', 'depends-on-002-col');`),
		},
		"migrations/README.txt": &fstest.MapFile{
			Data: []byte(`not a sql migration and must be skipped`),
		},
		"migrations/subdir/000_nested.sql": &fstest.MapFile{
			Data: []byte(`THIS WOULD FAIL IF SUBDIRECTORIES WERE EXECUTED;`),
		},
		"migrations/001_first.sql": &fstest.MapFile{
			Data: []byte(`
				CREATE TABLE order_log (
					seq  INTEGER PRIMARY KEY AUTOINCREMENT,
					step TEXT NOT NULL
				);
				INSERT INTO order_log (step) VALUES ('001');
			`),
		},
		"migrations/002_second.sql": &fstest.MapFile{
			Data: []byte(`
				ALTER TABLE order_log ADD COLUMN note TEXT NOT NULL DEFAULT '';
				INSERT INTO order_log (step, note) VALUES ('002', 'added-in-002');
			`),
		},
	}

	if err := applyMigrations(ctx, db, fsys, "migrations"); err != nil {
		t.Fatalf("applyMigrations failed: %v", err)
	}

	rows, err := db.QueryContext(ctx, `SELECT step FROM order_log ORDER BY seq ASC`)
	if err != nil {
		t.Fatalf("query order_log failed: %v", err)
	}
	defer func() {
		_ = rows.Close()
	}()

	var gotSteps []string
	for rows.Next() {
		var step string
		if err := rows.Scan(&step); err != nil {
			t.Fatalf("scan order_log failed: %v", err)
		}
		gotSteps = append(gotSteps, step)
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("iterate order_log failed: %v", err)
	}

	wantSteps := []string{"001", "002", "003"}
	if !slices.Equal(gotSteps, wantSteps) {
		t.Fatalf("executed migration step order = %v, want %v", gotSteps, wantSteps)
	}

	recorded := listRecordedMigrations(t, ctx, db)
	wantVersions := []string{"001_first.sql", "002_second.sql", "003_third.sql"}
	if len(recorded) != len(wantVersions) {
		t.Fatalf("schema_migrations count = %d (%v), want %d", len(recorded), recorded, len(wantVersions))
	}
	for _, v := range wantVersions {
		appliedAt, ok := recorded[v]
		if !ok {
			t.Fatalf("schema_migrations missing %q", v)
		}
		assertMigrationShanghaiRFC3339(t, v, appliedAt)
	}
}

func TestApplyMigrations_IncrementalRunSkipsAppliedAndPreservesAppliedAt(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	db := openMigrationTestDB(t)

	// Non-idempotent CREATE TABLE (without IF NOT EXISTS) ensures re-executing 001/002 would fail.
	fsV1 := fstest.MapFS{
		"migrations/001_init.sql": &fstest.MapFile{
			Data: []byte(`
				CREATE TABLE events (id INTEGER PRIMARY KEY AUTOINCREMENT, name TEXT NOT NULL);
				INSERT INTO events (name) VALUES ('from_001');
			`),
		},
		"migrations/002_second.sql": &fstest.MapFile{
			Data: []byte(`
				CREATE TABLE extra (id TEXT PRIMARY KEY);
				INSERT INTO events (name) VALUES ('from_002');
			`),
		},
	}

	if err := applyMigrations(ctx, db, fsV1, "migrations"); err != nil {
		t.Fatalf("initial applyMigrations failed: %v", err)
	}

	// Pin historical sentinel timestamps to deterministically prove applied_at is untouched on incremental run.
	const (
		sentinel001 = "2020-01-01T00:00:01+08:00"
		sentinel002 = "2020-01-01T00:00:02+08:00"
	)
	if _, err := db.ExecContext(ctx, `UPDATE schema_migrations SET applied_at = ? WHERE version = ?`, sentinel001, "001_init.sql"); err != nil {
		t.Fatalf("set sentinel applied_at for 001 failed: %v", err)
	}
	if _, err := db.ExecContext(ctx, `UPDATE schema_migrations SET applied_at = ? WHERE version = ?`, sentinel002, "002_second.sql"); err != nil {
		t.Fatalf("set sentinel applied_at for 002 failed: %v", err)
	}

	fsV2 := fstest.MapFS{
		"migrations/001_init.sql":   fsV1["migrations/001_init.sql"],
		"migrations/002_second.sql": fsV1["migrations/002_second.sql"],
		"migrations/003_third.sql": &fstest.MapFile{
			Data: []byte(`
				INSERT INTO extra (id) VALUES ('extra-1');
				INSERT INTO events (name) VALUES ('from_003');
			`),
		},
	}

	if err := applyMigrations(ctx, db, fsV2, "migrations"); err != nil {
		t.Fatalf("incremental applyMigrations failed: %v", err)
	}

	recorded := listRecordedMigrations(t, ctx, db)
	if len(recorded) != 3 {
		t.Fatalf("schema_migrations count = %d (%v), want 3", len(recorded), recorded)
	}
	if recorded["001_init.sql"] != sentinel001 {
		t.Fatalf("001_init.sql applied_at = %q, want unchanged %q", recorded["001_init.sql"], sentinel001)
	}
	if recorded["002_second.sql"] != sentinel002 {
		t.Fatalf("002_second.sql applied_at = %q, want unchanged %q", recorded["002_second.sql"], sentinel002)
	}
	assertMigrationShanghaiRFC3339(t, "003_third.sql", recorded["003_third.sql"])

	rows, err := db.QueryContext(ctx, `SELECT name FROM events ORDER BY id ASC`)
	if err != nil {
		t.Fatalf("query events failed: %v", err)
	}
	defer func() {
		_ = rows.Close()
	}()

	var gotEvents []string
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			t.Fatalf("scan events failed: %v", err)
		}
		gotEvents = append(gotEvents, name)
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("iterate events failed: %v", err)
	}

	wantEvents := []string{"from_001", "from_002", "from_003"}
	if !slices.Equal(gotEvents, wantEvents) {
		t.Fatalf("events = %v, want %v (previously applied migrations must not re-run)", gotEvents, wantEvents)
	}
}

func TestApplyMigrations_RollsBackFailedMigrationTransaction(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	db := openMigrationTestDB(t)

	fsWithFailure := fstest.MapFS{
		"migrations/001_good.sql": &fstest.MapFile{
			Data: []byte(`
				CREATE TABLE items (id TEXT PRIMARY KEY);
				INSERT INTO items (id) VALUES ('committed-by-001');
			`),
		},
		"migrations/002_broken.sql": &fstest.MapFile{
			Data: []byte(`
				CREATE TABLE partial_table (id TEXT PRIMARY KEY);
				INSERT INTO items (id) VALUES ('must-roll-back');
				THIS IS INVALID SQL SYNTAX;
			`),
		},
		"migrations/003_unreachable.sql": &fstest.MapFile{
			Data: []byte(`
				CREATE TABLE unreachable_table (id TEXT PRIMARY KEY);
			`),
		},
	}

	err := applyMigrations(ctx, db, fsWithFailure, "migrations")
	if err == nil {
		t.Fatal("applyMigrations with invalid SQL succeeded, want error")
	}
	if !strings.Contains(err.Error(), "002_broken.sql") {
		t.Fatalf("error = %v, want mention of failing migration 002_broken.sql", err)
	}

	// Only 001_good.sql should be recorded; 002_broken.sql and 003_unreachable.sql must not exist.
	recorded := listRecordedMigrations(t, ctx, db)
	if len(recorded) != 1 {
		t.Fatalf("schema_migrations = %v, want only 001_good.sql", recorded)
	}
	if _, ok := recorded["001_good.sql"]; !ok {
		t.Fatalf("schema_migrations = %v, want 001_good.sql present", recorded)
	}
	if _, ok := recorded["002_broken.sql"]; ok {
		t.Fatalf("failed migration 002_broken.sql was unexpectedly recorded in schema_migrations")
	}

	// Neither partial_table nor unreachable_table should exist.
	for _, forbiddenTable := range []string{"partial_table", "unreachable_table"} {
		var count int
		if err := db.QueryRowContext(
			ctx,
			`SELECT COUNT(*) FROM sqlite_master WHERE type = 'table' AND name = ?`,
			forbiddenTable,
		).Scan(&count); err != nil {
			t.Fatalf("check table %q in sqlite_master failed: %v", forbiddenTable, err)
		}
		if count != 0 {
			t.Fatalf("table %q exists after failed migration rollback, want 0", forbiddenTable)
		}
	}

	// Row inserted inside 002_broken.sql before the syntax error must also be rolled back.
	rows, err := db.QueryContext(ctx, `SELECT id FROM items ORDER BY id ASC`)
	if err != nil {
		t.Fatalf("query items failed: %v", err)
	}
	defer func() {
		_ = rows.Close()
	}()

	var gotItems []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			t.Fatalf("scan items failed: %v", err)
		}
		gotItems = append(gotItems, id)
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("iterate items failed: %v", err)
	}

	wantItems := []string{"committed-by-001"}
	if !slices.Equal(gotItems, wantItems) {
		t.Fatalf("items after rollback = %v, want %v", gotItems, wantItems)
	}

	// Fixing 002_broken.sql and re-running must cleanly apply 002 and 003 without re-running 001.
	fsFixed := fstest.MapFS{
		"migrations/001_good.sql": fsWithFailure["migrations/001_good.sql"],
		"migrations/002_broken.sql": &fstest.MapFile{
			Data: []byte(`
				CREATE TABLE partial_table (id TEXT PRIMARY KEY);
				INSERT INTO items (id) VALUES ('committed-by-fixed-002');
			`),
		},
		"migrations/003_unreachable.sql": fsWithFailure["migrations/003_unreachable.sql"],
	}
	if err := applyMigrations(ctx, db, fsFixed, "migrations"); err != nil {
		t.Fatalf("applyMigrations after fixing 002_broken.sql failed: %v", err)
	}
	recordedAfterFix := listRecordedMigrations(t, ctx, db)
	if len(recordedAfterFix) != 3 {
		t.Fatalf("schema_migrations after fix = %v, want 3 migrations", recordedAfterFix)
	}
}
