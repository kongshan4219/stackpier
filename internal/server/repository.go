package server

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"

	"github.com/kongshan4219/stackpier/internal/apperr"
	"modernc.org/sqlite"
)

const sqliteConstraintForeignKeyCode = 787

// Repository sentinel errors.
var (
	ErrNotFound           = errors.New("server not found")
	ErrServerHasWorkloads = errors.New("server has associated workloads")
	ErrEndpointChanged    = errors.New("server endpoint changed concurrently")
)

// Repository manages SQLite persistence for the servers table.
type Repository struct {
	db         *sql.DB
	operations operationGates
}

// NewRepository constructs a Repository backed by db.
func NewRepository(db *sql.DB) *Repository {
	return &Repository{db: db}
}

const serverSelectColumns = `
	id, name, host, port, username, auth_type, ssh_secret, ssh_passphrase,
	host_key_fingerprint, use_sudo, managed_root, monitor_enabled, monitor_interval_sec,
	status, last_error, os_info, arch, cpu_cores, memory_total_bytes,
	capabilities_json, last_seen_at, created_at, updated_at, observation_generation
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
	release, err := r.AcquireOperation(ctx, srv.ID)
	if err != nil {
		return err
	}
	defer release()
	tx, err := r.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var existing Server
	err = tx.QueryRowContext(ctx, `SELECT host,port,managed_root FROM servers WHERE id=?`, srv.ID).Scan(&existing.Host, &existing.Port, &existing.ManagedRoot)
	if errors.Is(err, sql.ErrNoRows) {
		return ErrNotFound
	}
	if err != nil {
		return err
	}
	if err := checkDeploymentDestination(ctx, tx, srv.ID, existing, srv); err != nil {
		return err
	}
	res, err := tx.ExecContext(ctx, `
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
	if err := requireRowAffected(res); err != nil {
		return err
	}
	return tx.Commit()
}

func checkDeploymentDestination(ctx context.Context, tx *sql.Tx, id string, existing, next Server) error {
	if existing.Host == next.Host && existing.Port == next.Port && existing.ManagedRoot == next.ManagedRoot {
		return nil
	}
	var bound bool
	err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM workloads WHERE server_id=? AND (deployed_revision>0 OR remote_touched=1)) OR EXISTS(SELECT 1 FROM tasks WHERE server_id=? AND status IN ('pending','running'))`, id, id).Scan(&bound)
	if err != nil {
		return fmt.Errorf("check deployment destination: %w", err)
	}
	if bound {
		return apperr.New(http.StatusConflict, apperr.CodeConflict, "cannot change host, port or managed_root while workloads are deployed or tasks are active", map[string]any{"server_id": id})
	}
	return nil
}

// Delete removes a server record by ID. Foreign key restriction failures return ErrServerHasWorkloads.
func (r *Repository) Delete(ctx context.Context, id string) error {
	release, err := r.AcquireOperation(ctx, id)
	if err != nil {
		return err
	}
	defer release()
	return r.deleteLocked(ctx, id)
}

func (r *Repository) deleteLocked(ctx context.Context, id string) error {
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

// UpdateInTx atomically reads a server record, computes its updated values via fn,
// persists configuration columns (without clobbering concurrent fingerprint/status
// when endpointChanged is false), and returns the committed record.
func (r *Repository) UpdateInTx(
	ctx context.Context,
	id string,
	fn func(existing Server) (next Server, endpointChanged bool, err error),
) (Server, error) {
	release, err := r.AcquireOperation(ctx, id)
	if err != nil {
		return Server{}, err
	}
	defer release()
	return r.updateInTxLocked(ctx, id, fn)
}

func (r *Repository) updateInTxLocked(
	ctx context.Context,
	id string,
	fn func(existing Server) (next Server, endpointChanged bool, err error),
) (Server, error) {
	tx, err := r.db.BeginTx(ctx, nil)
	if err != nil {
		return Server{}, fmt.Errorf("begin server update transaction: %w", err)
	}
	defer func() {
		_ = tx.Rollback()
	}()

	row := tx.QueryRowContext(ctx, `SELECT `+serverSelectColumns+` FROM servers WHERE id = ?`, id)
	existing, err := scanServer(row)
	if errors.Is(err, sql.ErrNoRows) {
		return Server{}, ErrNotFound
	}
	if err != nil {
		return Server{}, fmt.Errorf("query server in tx: %w", err)
	}

	next, endpointChanged, err := fn(existing)
	if err != nil {
		return Server{}, err
	}

	if err := checkDeploymentDestination(ctx, tx, id, existing, next); err != nil {
		return Server{}, err
	}
	if endpointChanged {
		res, err := tx.ExecContext(ctx, `
			UPDATE servers
			SET name = ?,
				host = ?,
				port = ?,
				username = ?,
				auth_type = ?,
				ssh_secret = ?,
				ssh_passphrase = ?,
				host_key_fingerprint = '',
				use_sudo = ?,
				managed_root = ?,
				monitor_enabled = ?,
				monitor_interval_sec = ?,
				status = ?,
				last_error = '',
				updated_at = ?
			WHERE id = ?`,
			next.Name,
			next.Host,
			next.Port,
			next.Username,
			next.AuthType,
			next.SSHSecret,
			next.SSHPassphrase,
			boolToInt(next.UseSudo),
			next.ManagedRoot,
			boolToInt(next.MonitorEnabled),
			next.MonitorIntervalSec,
			StatusUnknown,
			next.UpdatedAt,
			id,
		)
		if err != nil {
			return Server{}, fmt.Errorf("update server with endpoint reset: %w", err)
		}
		if err := requireRowAffected(res); err != nil {
			return Server{}, err
		}
	} else {
		res, err := tx.ExecContext(ctx, `
			UPDATE servers
			SET name = ?,
				host = ?,
				port = ?,
				username = ?,
				auth_type = ?,
				ssh_secret = ?,
				ssh_passphrase = ?,
				use_sudo = ?,
				managed_root = ?,
				monitor_enabled = ?,
				monitor_interval_sec = ?,
				updated_at = ?
			WHERE id = ?`,
			next.Name,
			next.Host,
			next.Port,
			next.Username,
			next.AuthType,
			next.SSHSecret,
			next.SSHPassphrase,
			boolToInt(next.UseSudo),
			next.ManagedRoot,
			boolToInt(next.MonitorEnabled),
			next.MonitorIntervalSec,
			next.UpdatedAt,
			id,
		)
		if err != nil {
			return Server{}, fmt.Errorf("update server config: %w", err)
		}
		if err := requireRowAffected(res); err != nil {
			return Server{}, err
		}
	}

	updatedRow := tx.QueryRowContext(ctx, `SELECT `+serverSelectColumns+` FROM servers WHERE id = ?`, id)
	committed, err := scanServer(updatedRow)
	if err != nil {
		return Server{}, fmt.Errorf("reload server in tx: %w", err)
	}

	if err := tx.Commit(); err != nil {
		return Server{}, fmt.Errorf("commit server update: %w", err)
	}
	return committed, nil
}

// LearnHostKeyFingerprint persists a newly learned host key fingerprint only if the
// server still points to (expectedHost, expectedPort) and has no conflicting fingerprint.
func (r *Repository) LearnHostKeyFingerprint(
	ctx context.Context,
	id, expectedHost string,
	expectedPort int,
	fingerprint, updatedAt string,
) error {
	res, err := r.db.ExecContext(ctx, `
		UPDATE servers
		SET host_key_fingerprint = ?,
			updated_at = ?
		WHERE id = ?
		  AND host = ?
		  AND port = ?
		  AND (host_key_fingerprint = '' OR host_key_fingerprint = ?)`,
		fingerprint,
		updatedAt,
		id,
		expectedHost,
		expectedPort,
		fingerprint,
	)
	if err != nil {
		return fmt.Errorf("learn server host key fingerprint: %w", err)
	}
	return r.requireEndpointMatch(ctx, id, res)
}

// TrustHostKeyFingerprint overwrites a server's host key fingerprint only if the
// server still points to (expectedHost, expectedPort).
func (r *Repository) TrustHostKeyFingerprint(
	ctx context.Context,
	id, expectedHost string,
	expectedPort int,
	fingerprint, updatedAt string,
) error {
	res, err := r.db.ExecContext(ctx, `
		UPDATE servers
		SET host_key_fingerprint = ?,
			updated_at = ?
		WHERE id = ? AND host = ? AND port = ?`,
		fingerprint,
		updatedAt,
		id,
		expectedHost,
		expectedPort,
	)
	if err != nil {
		return fmt.Errorf("trust server host key fingerprint: %w", err)
	}
	return r.requireEndpointMatch(ctx, id, res)
}

// UpdateProbeResultForEndpoint persists probe metadata and marks the server online only
// if the server still points to (expectedHost, expectedPort).
func (r *Repository) UpdateProbeResultForEndpoint(
	ctx context.Context,
	id, expectedHost string,
	expectedPort int,
	res ProbeUpdate,
) error {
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
		WHERE id = ? AND host = ? AND port = ?`,
		StatusOnline,
		res.OSInfo,
		res.Arch,
		res.CPUCores,
		res.MemoryTotalBytes,
		string(capBytes),
		res.LastSeenAt,
		res.UpdatedAt,
		id,
		expectedHost,
		expectedPort,
	)
	if err != nil {
		return fmt.Errorf("update server probe result for endpoint: %w", err)
	}
	return r.requireEndpointMatch(ctx, id, sqlRes)
}

// MarkOnlineForEndpoint marks a server online and updates last_seen_at only if it still
// points to (expectedHost, expectedPort), preserving existing probe metadata.
func (r *Repository) MarkOnlineForEndpoint(
	ctx context.Context,
	id, expectedHost string,
	expectedPort int,
	lastSeenAt, updatedAt string,
) error {
	res, err := r.db.ExecContext(ctx, `
		UPDATE servers
		SET status = ?,
			last_error = '',
			last_seen_at = ?,
			updated_at = ?
		WHERE id = ? AND host = ? AND port = ?`,
		StatusOnline,
		lastSeenAt,
		updatedAt,
		id,
		expectedHost,
		expectedPort,
	)
	if err != nil {
		return fmt.Errorf("mark server online for endpoint: %w", err)
	}
	return r.requireEndpointMatch(ctx, id, res)
}

// A newer observation on the same endpoint supersedes this failure, while a
// changed endpoint retains the conflict response of an in-flight probe.
func (r *Repository) markProbeOffline(ctx context.Context, obs offlineObservation) error {
	res, err := r.db.ExecContext(ctx, `UPDATE servers SET status='offline', last_error=?, updated_at=? WHERE id=? AND host=? AND port=? AND observation_generation=?`, obs.reason, obs.at, obs.id, obs.host, obs.port, obs.generation)
	if err != nil {
		return err
	}
	n, err := res.RowsAffected()
	if err != nil || n > 0 {
		return err
	}
	var same bool
	err = r.db.QueryRowContext(ctx, `SELECT host=? AND port=? FROM servers WHERE id=?`, obs.host, obs.port, obs.id).Scan(&same)
	if errors.Is(err, sql.ErrNoRows) {
		return ErrNotFound
	}
	if err == nil && !same {
		return ErrEndpointChanged
	}
	return err
}

// MarkOfflineForEndpoint marks a server offline only if it still points to (expectedHost, expectedPort).
func (r *Repository) MarkOfflineForEndpoint(
	ctx context.Context,
	id, expectedHost string,
	expectedPort int,
	lastError, updatedAt string,
) error {
	res, err := r.db.ExecContext(ctx, `
		UPDATE servers
		SET status = ?,
			last_error = ?,
			updated_at = ?
		WHERE id = ? AND host = ? AND port = ?`,
		StatusOffline,
		lastError,
		updatedAt,
		id,
		expectedHost,
		expectedPort,
	)
	if err != nil {
		return fmt.Errorf("mark server offline for endpoint: %w", err)
	}
	return r.requireEndpointMatch(ctx, id, res)
}

func (r *Repository) requireEndpointMatch(ctx context.Context, id string, res sql.Result) error {
	n, err := res.RowsAffected()
	if err != nil {
		return fmt.Errorf("check rows affected: %w", err)
	}
	if n > 0 {
		return nil
	}
	var exists int
	if err := r.db.QueryRowContext(ctx, `SELECT 1 FROM servers WHERE id = ?`, id).Scan(&exists); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return ErrNotFound
		}
		return fmt.Errorf("check server existence: %w", err)
	}
	return ErrEndpointChanged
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
		&srv.observationGeneration,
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
