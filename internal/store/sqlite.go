package store

import (
	"context"
	"database/sql"
	"database/sql/driver"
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
	"modernc.org/sqlite"
)

const (
	// SettingKeyMasterKey is the system_settings key storing the synced master key.
	SettingKeyMasterKey = "master_key"

	migrationsDir        = "migrations"
	defaultBusyTimeoutMS = 5000
	dbDirPerm            = 0o700
	dbFilePerm           = 0o600
)

//go:embed migrations/*.sql
var migrationsFS embed.FS

// OpenM5Fixture only constructs historical test fixtures. The server always uses Open.
func OpenM5Fixture(ctx context.Context, dbPath string) (*sql.DB, error) {
	return openSQLite(ctx, dbPath, true, false)
}

func openSQLite(ctx context.Context, dbPath string, historical, fresh bool) (*sql.DB, error) {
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
		if err := os.MkdirAll(parentDir, dbDirPerm); err != nil {
			return nil, fmt.Errorf("create sqlite parent directory: %w", err)
		}
	}

	baseConnector, err := sqlite.NewConnector(cleanedPath)
	if err != nil {
		return nil, fmt.Errorf("open sqlite database: %w", err)
	}
	db := sql.OpenDB(&pragmaConnector{base: baseConnector})

	cleanup := true
	defer func() {
		if cleanup {
			_ = db.Close()
		}
	}()

	// Serialize writes through a single pooled connection; connection-level PRAGMAs
	// (busy_timeout, foreign_keys) are applied on every new connection by pragmaConnector.
	db.SetMaxOpenConns(1)
	db.SetMaxIdleConns(1)
	db.SetConnMaxLifetime(0)
	db.SetConnMaxIdleTime(0)

	if err := db.PingContext(ctx); err != nil {
		return nil, fmt.Errorf("ping sqlite database: %w", err)
	}

	// Tighten database file permissions before WAL mode creates -wal/-shm sidecar files.
	if err := os.Chmod(cleanedPath, dbFilePerm); err != nil {
		return nil, fmt.Errorf("chmod sqlite database file: %w", err)
	}

	if err := applyPragmas(ctx, db); err != nil {
		return nil, err
	}

	if !historical {
		var version int
		if !fresh {
			if err := db.QueryRowContext(ctx, "SELECT schema_version FROM stackpier_metadata WHERE id=1").Scan(&version); err != nil {
				return nil, err
			}
		}
		if version < len(m6Schemas) {
			tx, err := db.BeginTx(ctx, nil)
			if err != nil {
				return nil, err
			}
			defer tx.Rollback()
			if version > 0 && version <= 4 {
				if err = checkTemplateMigration(ctx, tx, version); err != nil {
					return nil, err
				}
			}
			schema := strings.Join(m6Schemas[version:], "")
			if _, err = tx.ExecContext(ctx, schema); err != nil {
				return nil, fmt.Errorf("initialize M6: %w", err)
			}
			if err = tx.Commit(); err != nil {
				return nil, err
			}
		}
		cleanup = false
		return db, nil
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

type pragmaConnector struct {
	base driver.Connector
}

func (c *pragmaConnector) Connect(ctx context.Context) (driver.Conn, error) {
	conn, err := c.base.Connect(ctx)
	if err != nil {
		return nil, err
	}
	if err := applyConnectionPragmas(ctx, conn); err != nil {
		_ = conn.Close()
		return nil, err
	}
	return conn, nil
}

func (c *pragmaConnector) Driver() driver.Driver {
	return c.base.Driver()
}

func applyConnectionPragmas(ctx context.Context, conn driver.Conn) error {
	execer, ok := conn.(driver.ExecerContext)
	if !ok {
		return errors.New("sqlite driver connection does not implement ExecerContext")
	}
	queryer, ok := conn.(driver.QueryerContext)
	if !ok {
		return errors.New("sqlite driver connection does not implement QueryerContext")
	}

	busyTimeout, err := queryConnInt64(ctx, queryer, fmt.Sprintf("PRAGMA busy_timeout = %d", defaultBusyTimeoutMS))
	if err != nil {
		return fmt.Errorf("apply PRAGMA busy_timeout: %w", err)
	}
	if busyTimeout != defaultBusyTimeoutMS {
		return fmt.Errorf("verify PRAGMA busy_timeout: got %d, want %d", busyTimeout, defaultBusyTimeoutMS)
	}

	if _, err := execer.ExecContext(ctx, `PRAGMA foreign_keys = ON`, nil); err != nil {
		return fmt.Errorf("apply PRAGMA foreign_keys: %w", err)
	}
	foreignKeys, err := queryConnInt64(ctx, queryer, `PRAGMA foreign_keys`)
	if err != nil {
		return fmt.Errorf("verify PRAGMA foreign_keys: %w", err)
	}
	if foreignKeys != 1 {
		return fmt.Errorf("verify PRAGMA foreign_keys: got %d, want 1", foreignKeys)
	}

	// Migrations 011, 012, and 014 check connection-local capabilities, never
	// persistent flags an older process could inherit after a downgrade.
	if _, err := execer.ExecContext(ctx, `CREATE TEMP TABLE stackpier_writer_011(marker INTEGER)`, nil); err != nil {
		return fmt.Errorf("declare SQLite 011 writer: %w", err)
	}
	if _, err := execer.ExecContext(ctx, `CREATE TEMP TABLE stackpier_writer_012(marker INTEGER)`, nil); err != nil {
		return fmt.Errorf("declare SQLite 012 writer: %w", err)
	}
	if _, err := execer.ExecContext(ctx, `CREATE TEMP TABLE stackpier_writer_014(marker INTEGER)`, nil); err != nil {
		return fmt.Errorf("declare SQLite 014 writer: %w", err)
	}
	return nil
}

func queryConnInt64(ctx context.Context, queryer driver.QueryerContext, query string) (int64, error) {
	rows, err := queryer.QueryContext(ctx, query, nil)
	if err != nil {
		return 0, err
	}
	defer func() {
		_ = rows.Close()
	}()

	dest := make([]driver.Value, 1)
	if err := rows.Next(dest); err != nil {
		return 0, err
	}
	value, ok := dest[0].(int64)
	if !ok {
		return 0, fmt.Errorf("unexpected pragma value type %T", dest[0])
	}
	return value, nil
}

func applyPragmas(ctx context.Context, db *sql.DB) error {
	var journalMode string
	if err := db.QueryRowContext(ctx, `PRAGMA journal_mode = WAL`).Scan(&journalMode); err != nil {
		return fmt.Errorf("apply PRAGMA journal_mode: %w", err)
	}
	if !strings.EqualFold(journalMode, "wal") {
		return fmt.Errorf("verify PRAGMA journal_mode: got %q, want %q", journalMode, "wal")
	}

	var busyTimeout int
	if err := db.QueryRowContext(ctx, `PRAGMA busy_timeout`).Scan(&busyTimeout); err != nil {
		return fmt.Errorf("verify PRAGMA busy_timeout: %w", err)
	}
	if busyTimeout != defaultBusyTimeoutMS {
		return fmt.Errorf("verify PRAGMA busy_timeout: got %d, want %d", busyTimeout, defaultBusyTimeoutMS)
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
