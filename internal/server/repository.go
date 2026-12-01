package server

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"modernc.org/sqlite"
)

const sqliteConstraintForeignKeyCode = 787

// Repository sentinel errors.
var (
	ErrNotFound           = errors.New("server not found")
	ErrServerHasWorkloads = errors.New("server has associated workloads")
)

// Repository manages SQLite persistence for the servers table.
type Repository struct {
	db *sql.DB
}

// NewRepository constructs a Repository backed by db.
func NewRepository(db *sql.DB) *Repository {
	return &Repository{db: db}
}

const serverSelectColumns = `
	id, name, host, port, username, auth_type, ssh_secret, ssh_passphrase,
	host_key_fingerprint, use_sudo, managed_root, monitor_enabled, monitor_interval_sec,
	status, last_error, os_info, arch, cpu_cores, memory_total_bytes,
	capabilities_json, last_seen_at, created_at, updated_at
`

// Create inserts a new server record into SQLite.
func (r *Repository) Create(ctx context.Context, srv Server) error {
	capBytes, err := json.Marshal(srv.Capabilities)
	if err != nil {
		return fmt.Errorf("marshal capabilities: %w", err)
	}

	var lastSeen any
	if srv.LastSeenAt != nil {
		lastSeen = *srv.LastSeenAt
	}

	_, err = r.db.ExecContext(ctx, `
		INSERT INTO servers (
			id, name, host, port, username, auth_type, ssh_secret, ssh_passphrase,
			host_key_fingerprint, use_sudo, managed_root, monitor_enabled, monitor_interval_sec,
			status, last_error, os_info, arch, cpu_cores, memory_total_bytes,
			capabilities_json, last_seen_at, created_at, updated_at
		) VALUES (
			?, ?, ?, ?, ?, ?, ?, ?,
			?, ?, ?, ?, ?,
			?, ?, ?, ?, ?, ?,
			?, ?, ?, ?
		)`,
		srv.ID,
		srv.Name,
		srv.Host,
		srv.Port,
		srv.Username,
		srv.AuthType,
		srv.SSHSecret,
		srv.SSHPassphrase,
		srv.HostKeyFingerprint,
		boolToInt(srv.UseSudo),
		srv.ManagedRoot,
		boolToInt(srv.MonitorEnabled),
		srv.MonitorIntervalSec,
		srv.Status,
		srv.LastError,
		srv.OSInfo,
		srv.Arch,
		srv.CPUCores,
		srv.MemoryTotalBytes,
		string(capBytes),
		lastSeen,
		srv.CreatedAt,
		srv.UpdatedAt,
	)
	if err != nil {
		return fmt.Errorf("insert server: %w", err)
	}
	return nil
}

// GetByID retrieves a single server record by ID. Missing rows return ErrNotFound.
func (r *Repository) GetByID(ctx context.Context, id string) (Server, error) {
	row := r.db.QueryRowContext(ctx, `SELECT `+serverSelectColumns+` FROM servers WHERE id = ?`, id)
	srv, err := scanServer(row)
	if errors.Is(err, sql.ErrNoRows) {
		return Server{}, ErrNotFound
	}
	if err != nil {
		return Server{}, fmt.Errorf("query server by id: %w", err)
	}
	return srv, nil
}

// List returns all server records ordered by created_at ascending, then id ascending.
func (r *Repository) List(ctx context.Context) ([]Server, error) {
	rows, err := r.db.QueryContext(ctx, `SELECT `+serverSelectColumns+` FROM servers ORDER BY created_at ASC, id ASC`)
	if err != nil {
		return nil, fmt.Errorf("list servers: %w", err)
	}
	defer func() {
		_ = rows.Close()
	}()

	servers := make([]Server, 0)
	for rows.Next() {
		srv, err := scanServer(rows)
		if err != nil {
			return nil, fmt.Errorf("scan server row: %w", err)
		}
		servers = append(servers, srv)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate server rows: %w", err)
	}
	return servers, nil
}

// Update saves mutable configuration, host key fingerprint, and status fields of a server record.
func (r *Repository) Update(ctx context.Context, srv Server) error {
	res, err := r.db.ExecContext(ctx, `
		UPDATE servers
		SET name = ?,
			host = ?,
			port = ?,
			username = ?,
			auth_type = ?,
			ssh_secret = ?,
			ssh_passphrase = ?,
			host_key_fingerprint = ?,
			use_sudo = ?,
			managed_root = ?,
			monitor_enabled = ?,
			monitor_interval_sec = ?,
			status = ?,
			last_error = ?,
			updated_at = ?
		WHERE id = ?`,
		srv.Name,
		srv.Host,
		srv.Port,
		srv.Username,
		srv.AuthType,
		srv.SSHSecret,
		srv.SSHPassphrase,
		srv.HostKeyFingerprint,
		boolToInt(srv.UseSudo),
		srv.ManagedRoot,
		boolToInt(srv.MonitorEnabled),
		srv.MonitorIntervalSec,
		srv.Status,
		srv.LastError,
		srv.UpdatedAt,
		srv.ID,
	)
	if err != nil {
		return fmt.Errorf("update server: %w", err)
	}
	return requireRowAffected(res)
}

// Delete removes a server record by ID. Foreign key restriction failures return ErrServerHasWorkloads.
func (r *Repository) Delete(ctx context.Context, id string) error {
	res, err := r.db.ExecContext(ctx, `DELETE FROM servers WHERE id = ?`, id)
	if err != nil {
		if isForeignKeyConstraintError(err) {
			return ErrServerHasWorkloads
		}
		return fmt.Errorf("delete server: %w", err)
	}
	return requireRowAffected(res)
}

// CountWorkloads returns the count of workloads referencing serverID if the workloads
// table exists. When the workloads table has not been migrated yet, it returns (0, false).
func (r *Repository) CountWorkloads(ctx context.Context, serverID string) (int, bool) {
	var count int
	err := r.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM workloads WHERE server_id = ?`, serverID).Scan(&count)
	if err != nil {
		return 0, false
	}
	return count, true
}

// UpdateHostKeyFingerprint persists a learned or confirmed SSH host key fingerprint.
func (r *Repository) UpdateHostKeyFingerprint(ctx context.Context, id, fingerprint, updatedAt string) error {
	res, err := r.db.ExecContext(ctx, `
		UPDATE servers
		SET host_key_fingerprint = ?,
			updated_at = ?
		WHERE id = ?`,
		fingerprint,
		updatedAt,
		id,
	)
	if err != nil {
		return fmt.Errorf("update server host key fingerprint: %w", err)
	}
	return requireRowAffected(res)
}

// UpdateProbeResult persists host metadata, capabilities, and marks the server online.
func (r *Repository) UpdateProbeResult(ctx context.Context, id string, res ProbeUpdate) error {
	capBytes, err := json.Marshal(res.Capabilities)
	if err != nil {
		return fmt.Errorf("marshal capabilities: %w", err)
	}

	sqlRes, err := r.db.ExecContext(ctx, `
		UPDATE servers
		SET status = ?,
			last_error = '',
			os_info = ?,
			arch = ?,
			cpu_cores = ?,
			memory_total_bytes = ?,
			capabilities_json = ?,
			last_seen_at = ?,
			updated_at = ?
		WHERE id = ?`,
		StatusOnline,
		res.OSInfo,
		res.Arch,
		res.CPUCores,
		res.MemoryTotalBytes,
		string(capBytes),
		res.LastSeenAt,
		res.UpdatedAt,
		id,
	)
	if err != nil {
		return fmt.Errorf("update server probe result: %w", err)
	}
	return requireRowAffected(sqlRes)
}

// MarkOffline marks a server offline and records a sanitized last_error summary.
func (r *Repository) MarkOffline(ctx context.Context, id, lastError, updatedAt string) error {
	res, err := r.db.ExecContext(ctx, `
		UPDATE servers
		SET status = ?,
			last_error = ?,
			updated_at = ?
		WHERE id = ?`,
		StatusOffline,
		lastError,
		updatedAt,
		id,
	)
	if err != nil {
		return fmt.Errorf("mark server offline: %w", err)
	}
	return requireRowAffected(res)
}

type rowScanner interface {
	Scan(dest ...any) error
}

func scanServer(scanner rowScanner) (Server, error) {
	var (
		srv            Server
		useSudo        int
		monitorEnabled int
		capJSON        string
		lastSeenAt     sql.NullString
	)

	err := scanner.Scan(
		&srv.ID,
		&srv.Name,
		&srv.Host,
		&srv.Port,
		&srv.Username,
		&srv.AuthType,
		&srv.SSHSecret,
		&srv.SSHPassphrase,
		&srv.HostKeyFingerprint,
		&useSudo,
		&srv.ManagedRoot,
		&monitorEnabled,
		&srv.MonitorIntervalSec,
		&srv.Status,
		&srv.LastError,
		&srv.OSInfo,
		&srv.Arch,
		&srv.CPUCores,
		&srv.MemoryTotalBytes,
		&capJSON,
		&lastSeenAt,
		&srv.CreatedAt,
		&srv.UpdatedAt,
	)
	if err != nil {
		return Server{}, err
	}

	srv.UseSudo = useSudo != 0
	srv.MonitorEnabled = monitorEnabled != 0
	if lastSeenAt.Valid {
		ts := lastSeenAt.String
		srv.LastSeenAt = &ts
	}
	if trimmed := strings.TrimSpace(capJSON); trimmed != "" && trimmed != "{}" {
		if err := json.Unmarshal([]byte(trimmed), &srv.Capabilities); err != nil {
			return Server{}, fmt.Errorf("unmarshal capabilities_json: %w", err)
		}
	}
	return srv, nil
}

func requireRowAffected(res sql.Result) error {
	n, err := res.RowsAffected()
	if err != nil {
		return fmt.Errorf("check rows affected: %w", err)
	}
	if n == 0 {
		return ErrNotFound
	}
	return nil
}

func isForeignKeyConstraintError(err error) bool {
	var sqliteErr *sqlite.Error
	if errors.As(err, &sqliteErr) && sqliteErr.Code() == sqliteConstraintForeignKeyCode {
		return true
	}
	return strings.Contains(strings.ToLower(err.Error()), "foreign key constraint failed")
}

func boolToInt(v bool) int {
	if v {
		return 1
	}
	return 0
}
