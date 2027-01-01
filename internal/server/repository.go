package server

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"path"
	"runtime"
	"strings"
	"sync"
	"weak"

	"github.com/google/uuid"
	"github.com/kongshan4219/stackpier/internal/apperr"
	"github.com/kongshan4219/stackpier/internal/clock"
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
	deletions          *Deletions
	legacyMappings     bool
	backupCacheMu      sync.Mutex
	backupCacheChecked bool
	hasBackupCache     bool
	db                 *sql.DB
	operations         operationGates
}

var (
	repositoriesMu sync.Mutex
	repositories   = make(map[weak.Pointer[sql.DB]]weak.Pointer[Repository])
)

// NewRepository constructs a Repository backed by db. Repositories sharing a
// non-nil *sql.DB share per-server operation gates so server mutations, remote
// cleanups, and workload config writes serialize on the same server ID.
func NewRepository(db *sql.DB) *Repository {
	if db == nil {
		return &Repository{}
	}
	key := weak.Make(db)
	repositoriesMu.Lock()
	if existing, ok := repositories[key]; ok {
		if repo := existing.Value(); repo != nil {
			repositoriesMu.Unlock()
			return repo
		}
		repo := &Repository{db: db}
		repositories[key] = weak.Make(repo)
		repositoriesMu.Unlock()
		return repo
	}
	repo := &Repository{db: db}
	repositories[key] = weak.Make(repo)
	repositoriesMu.Unlock()
	runtime.AddCleanup(db, func(k weak.Pointer[sql.DB]) {
		repositoriesMu.Lock()
		delete(repositories, k)
		repositoriesMu.Unlock()
	}, key)
	return repo
}

const serverSelectColumns = `
	id, name, host, port, username, auth_type, ssh_secret, ssh_passphrase,
	host_key_fingerprint, use_sudo, managed_root, backup_cache_root, backup_local_stream,
	monitor_enabled, monitor_interval_sec,
	status, last_error, os_info, arch, cpu_cores, memory_total_bytes,
	capabilities_json, last_seen_at, created_at, updated_at, observation_generation
`

const serverSelectColumnsLegacy = `
	id, name, host, port, username, auth_type, ssh_secret, ssh_passphrase,
	host_key_fingerprint, use_sudo, managed_root, '', 0,
	monitor_enabled, monitor_interval_sec,
	status, last_error, os_info, arch, cpu_cores, memory_total_bytes,
	capabilities_json, last_seen_at, created_at, updated_at, observation_generation
`

type rowQueryer interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
}

func (r *Repository) hasBackupCacheColumns(ctx context.Context, q rowQueryer) bool {
	r.backupCacheMu.Lock()
	if r.backupCacheChecked {
		has := r.hasBackupCache
		r.backupCacheMu.Unlock()
		return has
	}
	r.backupCacheMu.Unlock()
	if q == nil {
		q = r.db
	}
	var count int
	has := false
	if err := q.QueryRowContext(ctx, `SELECT count(*) FROM pragma_table_info('servers') WHERE name IN ('backup_cache_root','backup_local_stream')`).Scan(&count); err == nil {
		has = count == 2
		r.backupCacheMu.Lock()
		r.backupCacheChecked = true
		r.hasBackupCache = has
		r.backupCacheMu.Unlock()
	}
	return has
}

func (r *Repository) selectColumns(ctx context.Context, q rowQueryer) string {
	if r.hasBackupCacheColumns(ctx, q) {
		return serverSelectColumns
	}
	return serverSelectColumnsLegacy
}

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

	if r.hasBackupCacheColumns(ctx, r.db) {
		_, err = r.db.ExecContext(ctx, `
		INSERT INTO servers (
			id, name, host, port, username, auth_type, ssh_secret, ssh_passphrase,
			host_key_fingerprint, use_sudo, managed_root, backup_cache_root, backup_local_stream,
			monitor_enabled, monitor_interval_sec,
			status, last_error, os_info, arch, cpu_cores, memory_total_bytes,
			capabilities_json, last_seen_at, created_at, updated_at
		) VALUES (
			?, ?, ?, ?, ?, ?, ?, ?,
			?, ?, ?, ?, ?,
			?, ?,
			?, ?, ?, ?, ?, ?,
			?, ?, ?, ?
		)`,
			srv.ID, srv.Name, srv.Host, srv.Port, srv.Username, srv.AuthType, srv.SSHSecret, srv.SSHPassphrase,
			srv.HostKeyFingerprint, boolToInt(srv.UseSudo), srv.ManagedRoot, srv.BackupCacheRoot, boolToInt(srv.BackupLocalStream),
			boolToInt(srv.MonitorEnabled), srv.MonitorIntervalSec, srv.Status, srv.LastError, srv.OSInfo, srv.Arch, srv.CPUCores, srv.MemoryTotalBytes,
			string(capBytes), lastSeen, srv.CreatedAt, srv.UpdatedAt,
		)
	} else {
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
			srv.ID, srv.Name, srv.Host, srv.Port, srv.Username, srv.AuthType, srv.SSHSecret, srv.SSHPassphrase,
			srv.HostKeyFingerprint, boolToInt(srv.UseSudo), srv.ManagedRoot,
			boolToInt(srv.MonitorEnabled), srv.MonitorIntervalSec, srv.Status, srv.LastError, srv.OSInfo, srv.Arch, srv.CPUCores, srv.MemoryTotalBytes,
			string(capBytes), lastSeen, srv.CreatedAt, srv.UpdatedAt,
		)
	}
	if err != nil {
		return fmt.Errorf("insert server: %w", err)
	}
	return nil
}

// GetByID retrieves a single server record by ID. Missing rows return ErrNotFound.
func (r *Repository) GetByID(ctx context.Context, id string) (Server, error) {
	row := r.db.QueryRowContext(ctx, `SELECT `+r.selectColumns(ctx, r.db)+` FROM servers WHERE id = ?`, id)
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
	rows, err := r.db.QueryContext(ctx, `SELECT `+r.selectColumns(ctx, r.db)+` FROM servers ORDER BY created_at ASC, id ASC`)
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
	var existingSudo int
	err = tx.QueryRowContext(ctx, `SELECT host,port,username,use_sudo,managed_root,host_key_fingerprint FROM servers WHERE id=?`, srv.ID).Scan(&existing.Host, &existing.Port, &existing.Username, &existingSudo, &existing.ManagedRoot, &existing.HostKeyFingerprint)
	existing.UseSudo = existingSudo != 0
	if errors.Is(err, sql.ErrNoRows) {
		return ErrNotFound
	}
	if err != nil {
		return err
	}
	if err := checkDeploymentDestination(ctx, tx, srv.ID, existing, srv); err != nil {
		return err
	}
	var res sql.Result
	if r.hasBackupCacheColumns(ctx, tx) {
		res, err = tx.ExecContext(ctx, `
		UPDATE servers
		SET name = ?, host = ?, port = ?, username = ?, auth_type = ?, ssh_secret = ?, ssh_passphrase = ?,
			host_key_fingerprint = ?, use_sudo = ?, managed_root = ?, backup_cache_root = ?, backup_local_stream = ?,
			monitor_enabled = ?, monitor_interval_sec = ?, status = ?, last_error = ?, updated_at = ?
		WHERE id = ?`,
			srv.Name, srv.Host, srv.Port, srv.Username, srv.AuthType, srv.SSHSecret, srv.SSHPassphrase,
			srv.HostKeyFingerprint, boolToInt(srv.UseSudo), srv.ManagedRoot, srv.BackupCacheRoot, boolToInt(srv.BackupLocalStream),
			boolToInt(srv.MonitorEnabled), srv.MonitorIntervalSec, srv.Status, srv.LastError, srv.UpdatedAt, srv.ID,
		)
	} else {
		res, err = tx.ExecContext(ctx, `
		UPDATE servers
		SET name = ?, host = ?, port = ?, username = ?, auth_type = ?, ssh_secret = ?, ssh_passphrase = ?,
			host_key_fingerprint = ?, use_sudo = ?, managed_root = ?,
			monitor_enabled = ?, monitor_interval_sec = ?, status = ?, last_error = ?, updated_at = ?
		WHERE id = ?`,
			srv.Name, srv.Host, srv.Port, srv.Username, srv.AuthType, srv.SSHSecret, srv.SSHPassphrase,
			srv.HostKeyFingerprint, boolToInt(srv.UseSudo), srv.ManagedRoot,
			boolToInt(srv.MonitorEnabled), srv.MonitorIntervalSec, srv.Status, srv.LastError, srv.UpdatedAt, srv.ID,
		)
	}
	if err != nil {
		return fmt.Errorf("update server: %w", err)
	}
	if err := requireRowAffected(res); err != nil {
		return err
	}
	if err := r.syncMappingHistoryOnDestinationChangeTx(ctx, tx, srv.ID, existing, srv); err != nil {
		return err
	}
	return tx.Commit()
}

func certificateSyncTargetIDs(ctx context.Context, q interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
	QueryContext(context.Context, string, ...any) (*sql.Rows, error)
}, serverID string) ([]string, error) {
	var exists bool
	if err := q.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM sqlite_schema WHERE name='certificate_sync_targets')`).Scan(&exists); err != nil {
		return nil, err
	}
	if !exists {
		return nil, nil
	}
	rows, err := q.QueryContext(ctx, `SELECT id FROM certificate_sync_targets WHERE server_id=? ORDER BY id`, serverID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var ids []string
	for rows.Next() {
		var tid string
		if err := rows.Scan(&tid); err != nil {
			return nil, err
		}
		ids = append(ids, tid)
	}
	return ids, rows.Err()
}

func syncTargetsExistError(serverID string, targetIDs []string) error {
	return apperr.New(
		http.StatusConflict,
		apperr.CodeConflict,
		"服务器存在证书同步关系，请先解除关系后再变更目标身份或删除服务器",
		map[string]any{"reason": "sync_targets_exist", "server_id": serverID, "target_ids": targetIDs},
	)
}

func checkDeploymentDestination(ctx context.Context, tx *sql.Tx, id string, existing, next Server) error {
	migratingRoot := existing.Username != "root" && next.Username == "root" && existing.Host == next.Host && existing.Port == next.Port && existing.ManagedRoot == next.ManagedRoot
	if migratingRoot {
		var active bool
		if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM tasks WHERE server_id=? AND status IN ('pending','running'))`, id).Scan(&active); err != nil {
			return err
		}
		if active {
			return apperr.New(http.StatusConflict, apperr.CodeConflict, "存在活跃任务，暂不能迁移 root 连接", map[string]any{"reason": "task_active"})
		}
	}
	identityChanged := existing.Host != next.Host || existing.Port != next.Port ||
		existing.Username != next.Username || existing.UseSudo != next.UseSudo ||
		existing.ManagedRoot != next.ManagedRoot ||
		(existing.HostKeyFingerprint != "" && next.HostKeyFingerprint != "" && existing.HostKeyFingerprint != next.HostKeyFingerprint)
	if identityChanged && !migratingRoot {
		targetIDs, err := certificateSyncTargetIDs(ctx, tx, id)
		if err != nil {
			return fmt.Errorf("check certificate sync targets: %w", err)
		}
		if len(targetIDs) > 0 {
			return syncTargetsExistError(id, targetIDs)
		}
	}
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

type draftMappingSpec struct {
	File      []string `json:"file"`
	Directory []string `json:"directory"`
}

type relocatedDraftMapping struct {
	kind       string
	rawMapping string
	targetPath string
}

type draftWorkloadMappingsRow struct {
	id               string
	slug             string
	name             string
	dataMappingsJSON string
}

// EnableM5FixtureMappings is used only by historical mapping test fixtures.
func (r *Repository) EnableM5FixtureMappings() { r.legacyMappings = true }

func (r *Repository) syncMappingHistoryOnDestinationChangeTx(ctx context.Context, tx *sql.Tx, serverID string, existing, next Server) error {
	if !r.legacyMappings {
		return nil
	}
	if existing.Host != next.Host || existing.Port != next.Port {
		if _, err := tx.ExecContext(ctx, `
			UPDATE workload_mapping_targets
			SET sync_state = CASE WHEN sync_state = 'synced' THEN 'unknown' ELSE sync_state END,
				last_synced_at = NULL
			WHERE server_id = ?
			  AND (sync_state = 'synced' OR last_synced_at IS NOT NULL)`,
			serverID,
		); err != nil {
			return fmt.Errorf("revoke mapping sync receipts after endpoint change: %w", err)
		}
	}
	if existing.ManagedRoot != next.ManagedRoot {
		if err := relocateActiveDraftMappingRefsTx(ctx, tx, serverID, next.ManagedRoot); err != nil {
			return err
		}
	}
	return nil
}

func relocateActiveDraftMappingRefsTx(ctx context.Context, tx *sql.Tx, serverID, managedRoot string) error {
	rows, err := tx.QueryContext(ctx, `
		SELECT id, slug, name, data_mappings_json
		FROM workloads
		WHERE server_id = ?
		  AND (
			data_mappings_json NOT IN ('', '{}')
			OR EXISTS(
				SELECT 1 FROM workload_mapping_refs r
				WHERE r.workload_id = workloads.id AND r.active = 1
			)
		  )
		ORDER BY id ASC`,
		serverID,
	)
	if err != nil {
		return fmt.Errorf("query draft workloads for managed_root relocation: %w", err)
	}
	var drafts []draftWorkloadMappingsRow
	for rows.Next() {
		var row draftWorkloadMappingsRow
		if err := rows.Scan(&row.id, &row.slug, &row.name, &row.dataMappingsJSON); err != nil {
			_ = rows.Close()
			return fmt.Errorf("scan draft workload for managed_root relocation: %w", err)
		}
		drafts = append(drafts, row)
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return fmt.Errorf("iterate draft workloads for managed_root relocation: %w", err)
	}
	if err := rows.Close(); err != nil {
		return fmt.Errorf("close draft workloads for managed_root relocation: %w", err)
	}
	if len(drafts) == 0 {
		return nil
	}

	now := clock.FormatRFC3339(clock.Now())
	for _, draft := range drafts {
		entries, err := parseDraftMappingsForRelocation(draft.dataMappingsJSON, managedRoot, draft.slug)
		if err != nil {
			return fmt.Errorf("parse draft workload %s mappings: %w", draft.id, err)
		}
		if _, err := tx.ExecContext(ctx, `
			UPDATE workload_mapping_refs
			SET active = 0, updated_at = ?
			WHERE workload_id = ? AND active = 1`,
			now, draft.id,
		); err != nil {
			return fmt.Errorf("deactivate old mapping refs for draft %s: %w", draft.id, err)
		}

		for _, entry := range entries {
			var (
				targetID         string
				existingKind     string
				existingState    string
				lastDeleteResult string
			)
			err := tx.QueryRowContext(ctx, `
				SELECT id, kind, sync_state, last_delete_result
				FROM workload_mapping_targets
				WHERE server_id = ? AND target_path = ?`,
				serverID, entry.targetPath,
			).Scan(&targetID, &existingKind, &existingState, &lastDeleteResult)

			switch {
			case errors.Is(err, sql.ErrNoRows):
				targetID = uuid.NewString()
				if _, err := tx.ExecContext(ctx, `
					INSERT INTO workload_mapping_targets (
						id, server_id, target_path, kind, workload_slug,
						sync_state, first_seen_at, last_synced_at, last_delete_result, last_delete_at
					) VALUES (?, ?, ?, ?, ?, 'configured_only', ?, NULL, '', NULL)`,
					targetID, serverID, entry.targetPath, entry.kind, draft.slug, now,
				); err != nil {
					return fmt.Errorf("insert relocated mapping target %q: %w", entry.targetPath, err)
				}
			case err != nil:
				return fmt.Errorf("query relocated mapping target %q: %w", entry.targetPath, err)
			default:
				switch {
				case lastDeleteResult == "deleted" || lastDeleteResult == "absent":
					if _, err := tx.ExecContext(ctx, `
						UPDATE workload_mapping_targets
						SET kind = ?, workload_slug = ?, sync_state = 'configured_only', last_synced_at = NULL, last_delete_result = '', last_delete_at = NULL
						WHERE id = ?`,
						entry.kind, draft.slug, targetID,
					); err != nil {
						return fmt.Errorf("reset relocated deleted mapping target %q: %w", entry.targetPath, err)
					}
				case existingKind != entry.kind:
					nextState := existingState
					if nextState == "synced" {
						nextState = "unknown"
					}
					if _, err := tx.ExecContext(ctx, `
						UPDATE workload_mapping_targets
						SET kind = ?, workload_slug = ?, sync_state = ?, last_synced_at = NULL
						WHERE id = ?`,
						entry.kind, draft.slug, nextState, targetID,
					); err != nil {
						return fmt.Errorf("switch kind for relocated mapping target %q: %w", entry.targetPath, err)
					}
				default:
					if _, err := tx.ExecContext(ctx, `
						UPDATE workload_mapping_targets
						SET workload_slug = ?
						WHERE id = ?`,
						draft.slug, targetID,
					); err != nil {
						return fmt.Errorf("update relocated mapping target %q: %w", entry.targetPath, err)
					}
				}
			}

			if _, err := tx.ExecContext(ctx, `
				INSERT INTO workload_mapping_refs (
					target_id, workload_id, workload_slug, workload_name,
					raw_mapping, active, detached, updated_at
				) VALUES (?, ?, ?, ?, ?, 1, 0, ?)
				ON CONFLICT(target_id, workload_id) DO UPDATE SET
					workload_slug = excluded.workload_slug,
					workload_name = excluded.workload_name,
					raw_mapping   = excluded.raw_mapping,
					active        = 1,
					detached      = 0,
					updated_at    = excluded.updated_at`,
				targetID, draft.id, draft.slug, draft.name, entry.rawMapping, now,
			); err != nil {
				return fmt.Errorf("upsert relocated mapping ref %q: %w", entry.targetPath, err)
			}
		}
	}
	return nil
}

func parseDraftMappingsForRelocation(rawJSON, managedRoot, slug string) ([]relocatedDraftMapping, error) {
	trimmed := strings.TrimSpace(rawJSON)
	if trimmed == "" || trimmed == "{}" {
		return nil, nil
	}
	var dm draftMappingSpec
	if err := json.Unmarshal([]byte(trimmed), &dm); err != nil {
		return nil, err
	}
	entries := make([]relocatedDraftMapping, 0, len(dm.File)+len(dm.Directory))
	add := func(kind string, items []string) error {
		for _, raw := range items {
			_, dst, ok := strings.Cut(raw, ":")
			if !ok || dst == "" {
				return fmt.Errorf("invalid data mapping entry %q", raw)
			}
			entries = append(entries, relocatedDraftMapping{
				kind:       kind,
				rawMapping: raw,
				targetPath: path.Join(managedRoot, "workloads", slug, dst),
			})
		}
		return nil
	}
	if err := add("file", dm.File); err != nil {
		return nil, err
	}
	if err := add("directory", dm.Directory); err != nil {
		return nil, err
	}
	return entries, nil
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
	if targetIDs, err := certificateSyncTargetIDs(ctx, r.db, id); err != nil {
		return fmt.Errorf("check certificate sync targets: %w", err)
	} else if len(targetIDs) > 0 {
		return syncTargetsExistError(id, targetIDs)
	}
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

	row := tx.QueryRowContext(ctx, `SELECT `+r.selectColumns(ctx, tx)+` FROM servers WHERE id = ?`, id)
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
		var res sql.Result
		if r.hasBackupCacheColumns(ctx, tx) {
			res, err = tx.ExecContext(ctx, `
			UPDATE servers
			SET name = ?, host = ?, port = ?, username = ?, auth_type = ?, ssh_secret = ?, ssh_passphrase = ?,
				host_key_fingerprint = '', use_sudo = ?, managed_root = ?, backup_cache_root = ?, backup_local_stream = ?,
				monitor_enabled = ?, monitor_interval_sec = ?, status = ?, last_error = '', updated_at = ?
			WHERE id = ?`,
				next.Name, next.Host, next.Port, next.Username, next.AuthType, next.SSHSecret, next.SSHPassphrase,
				boolToInt(next.UseSudo), next.ManagedRoot, next.BackupCacheRoot, boolToInt(next.BackupLocalStream),
				boolToInt(next.MonitorEnabled), next.MonitorIntervalSec, StatusUnknown, next.UpdatedAt, id,
			)
		} else {
			res, err = tx.ExecContext(ctx, `
			UPDATE servers
			SET name = ?, host = ?, port = ?, username = ?, auth_type = ?, ssh_secret = ?, ssh_passphrase = ?,
				host_key_fingerprint = '', use_sudo = ?, managed_root = ?,
				monitor_enabled = ?, monitor_interval_sec = ?, status = ?, last_error = '', updated_at = ?
			WHERE id = ?`,
				next.Name, next.Host, next.Port, next.Username, next.AuthType, next.SSHSecret, next.SSHPassphrase,
				boolToInt(next.UseSudo), next.ManagedRoot,
				boolToInt(next.MonitorEnabled), next.MonitorIntervalSec, StatusUnknown, next.UpdatedAt, id,
			)
		}
		if err != nil {
			return Server{}, fmt.Errorf("update server with endpoint reset: %w", err)
		}
		if err := requireRowAffected(res); err != nil {
			return Server{}, err
		}
	} else {
		var res sql.Result
		if r.hasBackupCacheColumns(ctx, tx) {
			res, err = tx.ExecContext(ctx, `
			UPDATE servers
			SET name = ?, host = ?, port = ?, username = ?, auth_type = ?, ssh_secret = ?, ssh_passphrase = ?,
				use_sudo = ?, managed_root = ?, backup_cache_root = ?, backup_local_stream = ?,
				monitor_enabled = ?, monitor_interval_sec = ?, updated_at = ?
			WHERE id = ?`,
				next.Name, next.Host, next.Port, next.Username, next.AuthType, next.SSHSecret, next.SSHPassphrase,
				boolToInt(next.UseSudo), next.ManagedRoot, next.BackupCacheRoot, boolToInt(next.BackupLocalStream),
				boolToInt(next.MonitorEnabled), next.MonitorIntervalSec, next.UpdatedAt, id,
			)
		} else {
			res, err = tx.ExecContext(ctx, `
			UPDATE servers
			SET name = ?, host = ?, port = ?, username = ?, auth_type = ?, ssh_secret = ?, ssh_passphrase = ?,
				use_sudo = ?, managed_root = ?,
				monitor_enabled = ?, monitor_interval_sec = ?, updated_at = ?
			WHERE id = ?`,
				next.Name, next.Host, next.Port, next.Username, next.AuthType, next.SSHSecret, next.SSHPassphrase,
				boolToInt(next.UseSudo), next.ManagedRoot,
				boolToInt(next.MonitorEnabled), next.MonitorIntervalSec, next.UpdatedAt, id,
			)
		}
		if err != nil {
			return Server{}, fmt.Errorf("update server config: %w", err)
		}
		if err := requireRowAffected(res); err != nil {
			return Server{}, err
		}
	}

	if existing.Username != "root" && next.Username == "root" {
		if _, err := tx.ExecContext(ctx, `UPDATE servers SET status='unknown',last_error='',capabilities_json='{}',host_key_fingerprint=? WHERE id=?`, next.HostKeyFingerprint, id); err != nil {
			return Server{}, err
		}
		var migrationTable bool
		if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM sqlite_master WHERE type='table' AND name='server_root_migrations')`).Scan(&migrationTable); err != nil {
			return Server{}, err
		}
		if migrationTable {
			if _, err := tx.ExecContext(ctx, `UPDATE server_root_migrations SET verified=1 WHERE server_id=? AND username=? AND use_sudo=? AND host=? AND port=? AND managed_root=? AND fingerprint=?`, id, existing.Username, boolToInt(existing.UseSudo), existing.Host, existing.Port, existing.ManagedRoot, existing.HostKeyFingerprint); err != nil {
				return Server{}, err
			}
		}
		// M6 databases store certificate relationships separately; older fixture DBs
		// cannot contain these relationships.
		var exists bool
		if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM sqlite_master WHERE type='table' AND name='certificate_sync_targets')`).Scan(&exists); err != nil {
			return Server{}, err
		}
		if exists {
			if _, err := tx.ExecContext(ctx, `UPDATE certificate_sync_targets SET target_identity_json=json_set(target_identity_json,'$.username','root','$.use_sudo',json('false')), auto_sync=0, revision=revision+1
     WHERE server_id=? AND json_extract(target_identity_json,'$.username')=? AND json_extract(target_identity_json,'$.host_key_fingerprint')=? AND json_extract(target_identity_json,'$.host')=? AND json_extract(target_identity_json,'$.port')=? AND json_extract(target_identity_json,'$.managed_root')=?`, id, existing.Username, existing.HostKeyFingerprint, existing.Host, existing.Port, existing.ManagedRoot); err != nil {
				return Server{}, err
			}
		}
	}
	if err := r.syncMappingHistoryOnDestinationChangeTx(ctx, tx, id, existing, next); err != nil {
		return Server{}, err
	}

	updatedRow := tx.QueryRowContext(ctx, `SELECT `+r.selectColumns(ctx, tx)+` FROM servers WHERE id = ?`, id)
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
// server still points to (expectedHost, expectedPort) and has no certificate sync targets.
func (r *Repository) TrustHostKeyFingerprint(
	ctx context.Context,
	id, expectedHost string,
	expectedPort int,
	fingerprint, updatedAt string,
) error {
	tx, err := r.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin trust host key tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	targetIDs, err := certificateSyncTargetIDs(ctx, tx, id)
	if err != nil {
		return fmt.Errorf("check certificate sync targets: %w", err)
	}
	if len(targetIDs) > 0 {
		return syncTargetsExistError(id, targetIDs)
	}
	res, err := tx.ExecContext(ctx, `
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
	n, err := res.RowsAffected()
	if err != nil {
		return fmt.Errorf("check updated server rows: %w", err)
	}
	if n == 0 {
		var exists bool
		if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM servers WHERE id = ?)`, id).Scan(&exists); err != nil {
			return fmt.Errorf("check server existence: %w", err)
		}
		if !exists {
			return ErrNotFound
		}
		return ErrEndpointChanged
	}
	return tx.Commit()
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
	res, err := r.db.ExecContext(ctx, `UPDATE servers SET status=CASE WHEN ?='root_required' THEN 'root_required' ELSE 'offline' END, last_error=?, updated_at=? WHERE id=? AND host=? AND port=? AND observation_generation=?`, obs.reason, obs.reason, obs.at, obs.id, obs.host, obs.port, obs.generation)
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
		localStream    int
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
		&srv.BackupCacheRoot,
		&localStream,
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
	srv.BackupLocalStream = localStream != 0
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

// MarkRootRequiredForEndpoint reports a policy mismatch without treating it as network unreachability.
func (r *Repository) MarkRootRequiredForEndpoint(ctx context.Context, id, host string, port int, at string) error {
	_, err := r.db.ExecContext(ctx, `UPDATE servers SET status='root_required',last_error='root_required',monitor_enabled=0,updated_at=? WHERE id=? AND host=? AND port=?`, at, id, host, port)
	return err
}
