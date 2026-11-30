package store

import (
	"context"
	"database/sql"
	"embed"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strings"

	"github.com/kongshan4219/stackpier/internal/clock"
	_ "modernc.org/sqlite"
)

const (
	// SettingKeyMasterKey is the system_settings key storing the synced master key.
	SettingKeyMasterKey = "master_key"

	sqliteDriverName     = "sqlite"
	migrationsDir        = "migrations"
	defaultBusyTimeoutMS = 5000
)

//go:embed migrations/*.sql
var migrationsFS embed.FS

// Open initializes a pure-Go SQLite database at dbPath, configures WAL/FK/busy_timeout
// pragmas on a single persistent connection, and idempotently applies embedded SQL migrations.
func Open(ctx context.Context, dbPath string) (*sql.DB, error) {
	if ctx == nil {
		ctx = context.Background()
	}

	trimmedPath := strings.TrimSpace(dbPath)
	if trimmedPath == "" {
		return nil, errors.New("sqlite db path must not be empty")
	}

	cleanedPath := filepath.Clean(trimmedPath)
	if info, err := os.Stat(cleanedPath); err == nil && info.IsDir() {
		return nil, fmt.Errorf("sqlite db path %q is a directory", cleanedPath)
	}

	if err := ctx.Err(); err != nil {
		return nil, fmt.Errorf("open sqlite database: %w", err)
	}

	parentDir := filepath.Dir(cleanedPath)
	if parentDir != "" && parentDir != "." {
		if err := os.MkdirAll(parentDir, 0o755); err != nil {
			return nil, fmt.Errorf("create sqlite parent directory: %w", err)
		}
	}

	db, err := sql.Open(sqliteDriverName, cleanedPath)
	if err != nil {
		return nil, fmt.Errorf("open sqlite database: %w", err)
	}

	cleanup := true
	defer func() {
		if cleanup {
			_ = db.Close()
		}
	}()

	// Pin to a single non-expiring connection so connection-level PRAGMAs
	// (foreign_keys, busy_timeout) persist and concurrent writes serialize cleanly.
	db.SetMaxOpenConns(1)
	db.SetMaxIdleConns(1)
	db.SetConnMaxLifetime(0)
	db.SetConnMaxIdleTime(0)

	if err := db.PingContext(ctx); err != nil {
		return nil, fmt.Errorf("ping sqlite database: %w", err)
	}

	if err := applyPragmas(ctx, db); err != nil {
		return nil, err
	}

	if err := ensureMigrationsTable(ctx, db); err != nil {
		return nil, err
	}

	if err := applyMigrations(ctx, db, migrationsFS, migrationsDir); err != nil {
		return nil, err
	}

	cleanup = false
	return db, nil
}

// SyncMasterKey performs a one-way sync of masterKey into system_settings.
// It returns (true, nil) when inserted or updated, and (false, nil) when unchanged.
func SyncMasterKey(ctx context.Context, db *sql.DB, masterKey string) (bool, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if db == nil {
		return false, errors.New("sqlite db must not be nil")
	}
	if strings.TrimSpace(masterKey) == "" {
		return false, errors.New("master_key must not be empty")
	}

	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return false, fmt.Errorf("begin master_key sync transaction: %w", err)
	}
	defer func() {
		_ = tx.Rollback()
	}()

	var current string
	err = tx.QueryRowContext(
		ctx,
		`SELECT value FROM system_settings WHERE key = ?`,
		SettingKeyMasterKey,
	).Scan(&current)

	switch {
	case errors.Is(err, sql.ErrNoRows):
		now := clock.FormatRFC3339(clock.Now())
		if _, err := tx.ExecContext(
			ctx,
			`INSERT INTO system_settings (key, value, updated_at) VALUES (?, ?, ?)`,
			SettingKeyMasterKey,
			masterKey,
			now,
		); err != nil {
			return false, fmt.Errorf("insert master_key setting: %w", err)
		}
		if err := tx.Commit(); err != nil {
			return false, fmt.Errorf("commit master_key insert: %w", err)
		}
		return true, nil

	case err != nil:
		return false, fmt.Errorf("query master_key setting: %w", err)

	case current == masterKey:
		if err := tx.Rollback(); err != nil && !errors.Is(err, sql.ErrTxDone) {
			return false, fmt.Errorf("rollback unchanged master_key transaction: %w", err)
		}
		return false, nil

	default:
		now := clock.FormatRFC3339(clock.Now())
		if _, err := tx.ExecContext(
			ctx,
			`UPDATE system_settings SET value = ?, updated_at = ? WHERE key = ?`,
			masterKey,
			now,
			SettingKeyMasterKey,
		); err != nil {
			return false, fmt.Errorf("update master_key setting: %w", err)
		}
		if err := tx.Commit(); err != nil {
			return false, fmt.Errorf("commit master_key update: %w", err)
		}
		return true, nil
	}
}

// GetSetting retrieves the stored value for key from system_settings.
// Missing keys return an error wrapping sql.ErrNoRows.
func GetSetting(ctx context.Context, db *sql.DB, key string) (string, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if db == nil {
		return "", errors.New("sqlite db must not be nil")
	}

	var value string
	if err := db.QueryRowContext(
		ctx,
		`SELECT value FROM system_settings WHERE key = ?`,
		key,
	).Scan(&value); err != nil {
		return "", fmt.Errorf("get setting %q: %w", key, err)
	}
	return value, nil
}

func applyPragmas(ctx context.Context, db *sql.DB) error {
	var busyTimeout int
	if err := db.QueryRowContext(ctx, fmt.Sprintf("PRAGMA busy_timeout = %d", defaultBusyTimeoutMS)).Scan(&busyTimeout); err != nil {
		return fmt.Errorf("apply PRAGMA busy_timeout: %w", err)
	}
	if busyTimeout != defaultBusyTimeoutMS {
		return fmt.Errorf("verify PRAGMA busy_timeout: got %d, want %d", busyTimeout, defaultBusyTimeoutMS)
	}

	var journalMode string
	if err := db.QueryRowContext(ctx, `PRAGMA journal_mode = WAL`).Scan(&journalMode); err != nil {
		return fmt.Errorf("apply PRAGMA journal_mode: %w", err)
	}
	if !strings.EqualFold(journalMode, "wal") {
		return fmt.Errorf("verify PRAGMA journal_mode: got %q, want %q", journalMode, "wal")
	}

	if _, err := db.ExecContext(ctx, `PRAGMA foreign_keys = ON`); err != nil {
		return fmt.Errorf("apply PRAGMA foreign_keys: %w", err)
	}
	var foreignKeys int
	if err := db.QueryRowContext(ctx, `PRAGMA foreign_keys`).Scan(&foreignKeys); err != nil {
		return fmt.Errorf("verify PRAGMA foreign_keys: %w", err)
	}
	if foreignKeys != 1 {
		return fmt.Errorf("verify PRAGMA foreign_keys: got %d, want 1", foreignKeys)
	}

	return nil
}

func ensureMigrationsTable(ctx context.Context, db *sql.DB) error {
	const ddl = `
CREATE TABLE IF NOT EXISTS schema_migrations (
    version    TEXT PRIMARY KEY,
    applied_at TEXT NOT NULL
);`
	if _, err := db.ExecContext(ctx, ddl); err != nil {
		return fmt.Errorf("create schema_migrations table: %w", err)
	}
	return nil
}

func applyMigrations(ctx context.Context, db *sql.DB, fsys fs.FS, dir string) error {
	entries, err := fs.ReadDir(fsys, dir)
	if err != nil {
		return fmt.Errorf("read embedded migrations: %w", err)
	}

	names := make([]string, 0, len(entries))
	for _, entry := range entries {
		if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".sql") {
			continue
		}
		names = append(names, entry.Name())
	}
	sort.Strings(names)

	for _, name := range names {
		if err := applyMigrationFile(ctx, db, fsys, dir, name); err != nil {
			return err
		}
	}
	return nil
}

func applyMigrationFile(ctx context.Context, db *sql.DB, fsys fs.FS, dir, name string) error {
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin migration transaction %s: %w", name, err)
	}
	defer func() {
		_ = tx.Rollback()
	}()

	var existing string
	err = tx.QueryRowContext(
		ctx,
		`SELECT version FROM schema_migrations WHERE version = ?`,
		name,
	).Scan(&existing)
	if err == nil {
		if err := tx.Rollback(); err != nil && !errors.Is(err, sql.ErrTxDone) {
			return fmt.Errorf("rollback no-op migration transaction %s: %w", name, err)
		}
		return nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return fmt.Errorf("check migration %s: %w", name, err)
	}

	sqlBytes, err := fs.ReadFile(fsys, path.Join(dir, name))
	if err != nil {
		return fmt.Errorf("read migration %s: %w", name, err)
	}
	if strings.TrimSpace(string(sqlBytes)) == "" {
		return fmt.Errorf("migration %s is empty", name)
	}

	if _, err := tx.ExecContext(ctx, string(sqlBytes)); err != nil {
		return fmt.Errorf("apply migration %s: %w", name, err)
	}

	appliedAt := clock.FormatRFC3339(clock.Now())
	if _, err := tx.ExecContext(
		ctx,
		`INSERT INTO schema_migrations (version, applied_at) VALUES (?, ?)`,
		name,
		appliedAt,
	); err != nil {
		return fmt.Errorf("record migration %s: %w", name, err)
	}

	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit migration %s: %w", name, err)
	}
	return nil
}
