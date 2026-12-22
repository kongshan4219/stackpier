package workload

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"slices"
	"strings"
	"sync"

	"github.com/google/uuid"
	"github.com/kongshan4219/stackpier/internal/apperr"
	"github.com/kongshan4219/stackpier/internal/artifact"
	"github.com/kongshan4219/stackpier/internal/backup"
	"github.com/kongshan4219/stackpier/internal/clock"
	"github.com/kongshan4219/stackpier/internal/server"
	"github.com/kongshan4219/stackpier/internal/workload/driver"
	"modernc.org/sqlite"
)

const (
	sqliteConstraintForeignKeyCode = 787
	sqliteConstraintUniqueCode     = 2067
)

// ActiveTaskCheck inspects within the caller's transaction whether workloadID has
// an active (pending/running) task. Returning a non-empty activeTaskID blocks deletion
// with 409 WORKLOAD_BUSY.
type ActiveTaskCheck func(ctx context.Context, tx *sql.Tx, workloadID string) (activeTaskID string, err error)

// DraftDirectoryCheck verifies the canonical workload directory is absent on the target.
type DraftDirectoryCheck func(ctx context.Context, workloadType string, ref driver.WorkloadRef) error

// Service manages workload configuration persistence, validation, and artifact references.
type Service struct {
	backupMark     func() error
	backupLibrary  *backup.Library
	projects       bool
	templates      *artifact.Projects
	db             *sql.DB
	servers        *server.Repository
	logger         *slog.Logger
	checkDirectory DraftDirectoryCheck

	checkMu         sync.RWMutex
	activeTaskCheck ActiveTaskCheck
}

// NewService constructs a workload domain service backed by db.
func NewService(db *sql.DB, logger *slog.Logger, check DraftDirectoryCheck) *Service {
	if logger == nil {
		logger = slog.Default()
	}
	var servers *server.Repository
	if db != nil {
		servers = server.NewRepository(db)
	}
	return &Service{
		db:             db,
		servers:        servers,
		logger:         logger,
		checkDirectory: check,
	}
}

func (s *Service) acquireServerOperation(ctx context.Context, serverID string) (func(), error) {
	if s.servers != nil {
		return s.servers.AcquireOperation(ctx, serverID)
	}
	return server.NewRepository(s.db).AcquireOperation(ctx, serverID)
}

// SetActiveTaskCheck attaches or clears the transactional hook checked during Delete
// to guard against deleting a workload while an async task is pending or running.
func (s *Service) SetActiveTaskCheck(check ActiveTaskCheck) {
	if s == nil {
		return
	}
	s.checkMu.Lock()
	s.activeTaskCheck = check
	s.checkMu.Unlock()
}

func (s *Service) getActiveTaskCheck() ActiveTaskCheck {
	if s == nil {
		return nil
	}
	s.checkMu.RLock()
	check := s.activeTaskCheck
	s.checkMu.RUnlock()
	return check
}

func (s *Service) UseProjectTemplates(p *artifact.Projects) { s.projects = true; s.templates = p }
func (s *Service) selectColumns() string {
	if s.projects {
		return strings.Replace(workloadSelectJoinColumns, "w.data_mappings_json", `json_object('template_name',(SELECT template_name FROM project_templates WHERE template_id=w.template_id),'deployed_version',w.deployed_version,'synced_version',w.synced_version,
		'latest_version',(SELECT latest_version FROM project_templates WHERE template_id=w.template_id),
		'template_id',w.template_id,'legacy_template_name',w.legacy_template_name,
		'template_identity',w.template_identity,
		'initial_backup',json((SELECT json_object('backup_id',r.backup_id,'target_version',r.target_version,'restore_mode',r.restore_mode,'extract_subdir',r.extract_subdir,'approval_digest',r.approval_digest,'phase',r.phase,'id',r.id) FROM backup_restores r WHERE r.workload_id=w.id)),
		'touched',w.remote_touched,'runtime',json(w.runtime_json),
        'server_deleting',json(CASE WHEN EXISTS(SELECT 1 FROM server_deletions d WHERE d.server_id=w.server_id AND d.status='running') THEN 'true' ELSE 'false' END))`, 1)
	}
	return workloadSelectJoinColumns
}

const workloadSelectJoinColumns = `
	w.id, w.server_id, w.slug, w.name, w.description, w.type,
	w.spec_json, w.env_json, w.data_mappings_json, w.config_revision, w.deployed_revision,
	w.desired_state, w.observed_state, w.last_synced_at, w.created_at, w.updated_at,
	s.status
`

// beginConfigWrite runs under the repository's server gate. SSH may need the only SQLite
// connection to persist a learned host key. Finish local reads before invoking the driver.
func (s *Service) beginConfigWrite(ctx context.Context, srv server.Server, workloadType, slug string, pristine bool) (*sql.Tx, error) {
	if !pristine {
		return s.db.BeginTx(ctx, nil)
	}
	dir := WorkloadDir(srv.ManagedRoot, slug)
	if err := checkNamespaceMappingResiduals(ctx, s.db, srv.ID, dir); err != nil {
		return nil, err
	}
	if s.checkDirectory == nil {
		return nil, errors.New("draft directory check is not configured")
	}
	ref := driver.WorkloadRef{Target: s.servers.RemoteTarget(srv), ManagedRoot: srv.ManagedRoot, Slug: slug, WorkloadDir: dir}
	if err := s.checkDirectory(ctx, workloadType, ref); err != nil {
		return nil, err
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	// A task can publish mapping history while the remote check is in flight.
	if err := checkNamespaceMappingResiduals(ctx, tx, srv.ID, dir); err != nil {
		_ = tx.Rollback()
		return nil, err
	}
	return tx, nil
}

// Create validates the draft namespace and atomically records configuration and references.
func (s *Service) Create(ctx context.Context, in CreateInput) (Workload, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if s == nil || s.db == nil {
		return Workload{}, errors.New("workload service db is not configured")
	}

	serverID, err := validateServerID(in.ServerID)
	if err != nil {
		return Workload{}, err
	}
	if err := ValidateSlug(in.Slug); err != nil {
		return Workload{}, err
	}
	name, err := validateName(in.Name)
	if err != nil {
		return Workload{}, err
	}
	description, err := validateDescription(in.Description)
	if err != nil {
		return Workload{}, err
	}
	if err := validateCreateType(in.Type); err != nil {
		return Workload{}, err
	}

	desiredState := defaultDesiredState(in.Type)
	if in.DesiredState != nil {
		desiredState = *in.DesiredState
	}
	if err := validateDesiredState(in.Type, desiredState); err != nil {
		return Workload{}, err
	}

	env, err := validateEnv(in.Env)
	if err != nil {
		return Workload{}, err
	}
	envBytes, err := json.Marshal(env)
	if err != nil {
		return Workload{}, fmt.Errorf("marshal env: %w", err)
	}

	specJSON, artifactID, err := validateSpec(in.Type, in.Spec)
	if err != nil {
		return Workload{}, err
	}

	release, err := s.acquireServerOperation(ctx, serverID)
	if err != nil {
		return Workload{}, err
	}
	defer release()

	srv, err := s.servers.GetByID(ctx, serverID)
	if errors.Is(err, server.ErrNotFound) {
		return Workload{}, resourceNotFound("server", serverID)
	}
	if err != nil {
		return Workload{}, fmt.Errorf("check server existence: %w", err)
	}

	var inputDM DataMappings
	if in.DataMappings != nil {
		inputDM = *in.DataMappings
	}
	normDM, parsedEntries, err := ParseAndValidateDataMappings(inputDM, in.Type, specJSON, srv.ManagedRoot, in.Slug)
	if err != nil {
		return Workload{}, err
	}
	dmJSON, err := normDM.MarshalCanonicalJSON()
	if err != nil {
		return Workload{}, fmt.Errorf("marshal data_mappings: %w", err)
	}

	if artifactID != "" {
		var exists int
		err = s.db.QueryRowContext(ctx, `SELECT 1 FROM artifacts WHERE id = ?`, artifactID).Scan(&exists)
		if errors.Is(err, sql.ErrNoRows) {
			return Workload{}, resourceNotFound("artifact", artifactID)
		}
		if err != nil {
			return Workload{}, fmt.Errorf("check artifact existence: %w", err)
		}
	}

	var dup int
	err = s.db.QueryRowContext(ctx, `SELECT 1 FROM workloads WHERE server_id = ? AND slug = ?`, serverID, in.Slug).Scan(&dup)
	if err == nil {
		return Workload{}, slugConflictError()
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return Workload{}, fmt.Errorf("check slug uniqueness: %w", err)
	}

	tx, err := s.beginConfigWrite(ctx, srv, in.Type, in.Slug, true)
	if err != nil {
		return Workload{}, err
	}
	defer tx.Rollback()
	if err := checkCrossWorkloadMappingConflictsTx(ctx, tx, serverID, "", parsedEntries); err != nil {
		return Workload{}, err
	}

	now := clock.FormatRFC3339(clock.Now())
	w := Workload{
		ID:               uuid.NewString(),
		ServerID:         serverID,
		Slug:             in.Slug,
		Name:             name,
		Description:      description,
		Type:             in.Type,
		Spec:             specJSON,
		Env:              env,
		DataMappings:     normDM,
		ConfigRevision:   1,
		DeployedRevision: 0,
		DesiredState:     desiredState,
		ObservedState:    ObservedStateUnknown,
		LastSyncedAt:     nil,
		CreatedAt:        now,
		UpdatedAt:        now,
	}

	if _, err := tx.ExecContext(ctx, `
		INSERT INTO workloads (
			id, server_id, slug, name, description, type,
			spec_json, env_json, data_mappings_json, config_revision, deployed_revision,
			desired_state, observed_state, last_synced_at, created_at, updated_at
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		w.ID, w.ServerID, w.Slug, w.Name, w.Description, w.Type,
		string(w.Spec), string(envBytes), dmJSON, w.ConfigRevision, w.DeployedRevision,
		w.DesiredState, w.ObservedState, nil, w.CreatedAt, w.UpdatedAt,
	); err != nil {
		if isUniqueConstraintError(err) {
			return Workload{}, slugConflictError()
		}
		if isForeignKeyConstraintError(err) {
			return Workload{}, resourceNotFound("server", serverID)
		}
		return Workload{}, fmt.Errorf("insert workload: %w", err)
	}

	if artifactID != "" {
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO workload_artifact_refs (workload_id, artifact_id) VALUES (?, ?)`,
			w.ID, artifactID,
		); err != nil {
			if isForeignKeyConstraintError(err) {
				return Workload{}, resourceNotFound("artifact", artifactID)
			}
			return Workload{}, fmt.Errorf("insert workload artifact ref: %w", err)
		}
	}

	if len(parsedEntries) > 0 {
		if err := syncWorkloadMappingRefsTx(ctx, tx, w.ServerID, w.ID, w.Slug, w.Name, parsedEntries, now); err != nil {
			return Workload{}, err
		}
	}

	if err := tx.Commit(); err != nil {
		return Workload{}, fmt.Errorf("commit create workload tx: %w", err)
	}

	finalizeWorkloadDTO(&w, srv.Status)
	s.logger.Info("workload created",
		slog.String("workload_id", w.ID),
		slog.String("server_id", w.ServerID),
		slog.String("slug", w.Slug),
		slog.String("type", w.Type),
	)
	return w, nil
}

// List returns workloads filtered by optional server_id and type, joining servers.status
// so workloads on offline servers always present observed_state = "server_offline".
func (s *Service) List(ctx context.Context, filter ListFilter) ([]Workload, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if s == nil || s.db == nil {
		return nil, errors.New("workload service db is not configured")
	}

	if err := validateListType(filter.Type); err != nil {
		return nil, err
	}

	var (
		clauses []string
		args    []any
	)
	if filter.ServerID != "" {
		clauses = append(clauses, "w.server_id = ?")
		args = append(args, filter.ServerID)
	}
	if filter.Type != "" {
		clauses = append(clauses, "w.type = ?")
		args = append(args, filter.Type)
	}

	query := `SELECT ` + s.selectColumns() + ` FROM workloads w JOIN servers s ON s.id = w.server_id`
	if len(clauses) > 0 {
		query += " WHERE " + strings.Join(clauses, " AND ")
	}
	query += " ORDER BY w.created_at ASC, w.id ASC"

	rows, err := s.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("list workloads: %w", err)
	}
	defer func() {
		_ = rows.Close()
	}()

	items := make([]Workload, 0)
	for rows.Next() {
		w, serverStatus, err := s.scanWorkloadWithServerStatus(rows)
		if err != nil {
			return nil, fmt.Errorf("scan workload row: %w", err)
		}
		finalizeWorkloadDTO(&w, serverStatus)
		items = append(items, w)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate workload rows: %w", err)
	}
	return items, nil
}

// Get fetches a single workload by ID, mapping observed_state to "server_offline"
// whenever its server is currently offline.
func (s *Service) Get(ctx context.Context, id string) (Workload, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if s == nil || s.db == nil {
		return Workload{}, errors.New("workload service db is not configured")
	}

	row := s.db.QueryRowContext(ctx,
		`SELECT `+s.selectColumns()+` FROM workloads w JOIN servers s ON s.id = w.server_id WHERE w.id = ?`,
		id,
	)
	w, serverStatus, err := s.scanWorkloadWithServerStatus(row)
	if errors.Is(err, sql.ErrNoRows) {
		return Workload{}, resourceNotFound("workload", id)
	}
	if err != nil {
		return Workload{}, fmt.Errorf("query workload by id: %w", err)
	}
	finalizeWorkloadDTO(&w, serverStatus)
	w.detail = true
	return w, nil
}

// GetByIDTx retrieves a workload and its server status within an existing transaction.
// Intended for Task 3/5 deploy admission and state synchronization flows.
func (s *Service) GetByIDTx(ctx context.Context, tx *sql.Tx, id string) (Workload, string, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if tx == nil {
		return Workload{}, "", errors.New("transaction must not be nil")
	}

	row := tx.QueryRowContext(ctx,
		`SELECT `+s.selectColumns()+` FROM workloads w JOIN servers s ON s.id = w.server_id WHERE w.id = ?`,
		id,
	)
	w, serverStatus, err := s.scanWorkloadWithServerStatus(row)
	if errors.Is(err, sql.ErrNoRows) {
		return Workload{}, "", resourceNotFound("workload", id)
	}
	if err != nil {
		return Workload{}, "", fmt.Errorf("query workload in tx: %w", err)
	}
	finalizeWorkloadDTO(&w, serverStatus)
	return w, serverStatus, nil
}

// Patch updates mutable desired configuration fields (name, description, spec, env, desired_state),
// verifies the directory for untouched drafts, increments config_revision,
// and updates workload_artifact_refs within the same transaction.
func (s *Service) Patch(ctx context.Context, id string, in PatchInput) (Workload, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if s == nil || s.db == nil {
		return Workload{}, errors.New("workload service db is not configured")
	}
	if in.Name == nil && in.Description == nil && in.Spec == nil && in.Env == nil && in.DataMappings == nil && in.DesiredState == nil {
		return Workload{}, validationError("body", "empty_patch", "patch request must specify at least one updatable field")
	}

	// Look up immutable server_id outside any transaction before taking the server gate
	// so waiting on the gate never holds the single SQLite connection.
	var serverID string
	if err := s.db.QueryRowContext(ctx, `SELECT server_id FROM workloads WHERE id = ?`, id).Scan(&serverID); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return Workload{}, resourceNotFound("workload", id)
		}
		return Workload{}, fmt.Errorf("query workload server_id for patch: %w", err)
	}

	release, err := s.acquireServerOperation(ctx, serverID)
	if err != nil {
		return Workload{}, err
	}
	defer release()

	existing, err := s.Get(ctx, id)
	if err != nil {
		return Workload{}, err
	}

	srv, err := s.servers.GetByID(ctx, existing.ServerID)
	if err != nil {
		return Workload{}, fmt.Errorf("query server managed_root for patch: %w", err)
	}

	next := existing
	next.DataMappings = existing.DataMappings.Clone()
	if in.Name != nil {
		name, err := validateName(*in.Name)
		if err != nil {
			return Workload{}, err
		}
		next.Name = name
	}
	if in.Description != nil {
		desc, err := validateDescription(*in.Description)
		if err != nil {
			return Workload{}, err
		}
		next.Description = desc
	}
	if in.DesiredState != nil {
		if err := validateDesiredState(existing.Type, *in.DesiredState); err != nil {
			return Workload{}, err
		}
		next.DesiredState = *in.DesiredState
	}
	if in.Env != nil {
		env, err := validateEnv(*in.Env)
		if err != nil {
			return Workload{}, err
		}
		next.Env = env
	}

	var newArtifactID string
	if in.Spec != nil {
		specJSON, artifactID, err := validateSpec(existing.Type, *in.Spec)
		if err != nil {
			return Workload{}, err
		}
		if artifactID != "" {
			var exists int
			err = s.db.QueryRowContext(ctx, `SELECT 1 FROM artifacts WHERE id = ?`, artifactID).Scan(&exists)
			if errors.Is(err, sql.ErrNoRows) {
				return Workload{}, resourceNotFound("artifact", artifactID)
			}
			if err != nil {
				return Workload{}, fmt.Errorf("check patched artifact existence: %w", err)
			}
			newArtifactID = artifactID
		}
		next.Spec = specJSON
	}

	var parsedEntries []ParsedMappingEntry
	if in.DataMappings != nil {
		next.DataMappings = in.DataMappings.Clone()
	}
	if in.DataMappings != nil || (in.Spec != nil && !next.DataMappings.IsEmpty()) {
		normDM, entries, err := ParseAndValidateDataMappings(next.DataMappings, existing.Type, next.Spec, srv.ManagedRoot, existing.Slug)
		if err != nil {
			return Workload{}, err
		}
		next.DataMappings = normDM
		parsedEntries = entries
	}

	if next.Env == nil {
		next.Env = make(map[string]string)
	}
	envBytes, err := json.Marshal(next.Env)
	if err != nil {
		return Workload{}, fmt.Errorf("marshal patched env: %w", err)
	}
	dmJSON, err := next.DataMappings.MarshalCanonicalJSON()
	if err != nil {
		return Workload{}, fmt.Errorf("marshal patched data_mappings: %w", err)
	}

	var pristine bool
	if err := s.db.QueryRowContext(ctx, `SELECT deployed_revision=0 AND remote_touched=0 FROM workloads WHERE id=?`, id).Scan(&pristine); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return Workload{}, resourceNotFound("workload", id)
		}
		return Workload{}, err
	}
	tx, err := s.beginConfigWrite(ctx, srv, existing.Type, existing.Slug, pristine)
	if err != nil {
		return Workload{}, err
	}
	defer tx.Rollback()
	if in.DataMappings != nil {
		if err := checkCrossWorkloadMappingConflictsTx(ctx, tx, existing.ServerID, existing.ID, parsedEntries); err != nil {
			return Workload{}, err
		}
	}
	next.ConfigRevision = existing.ConfigRevision + 1
	next.UpdatedAt = clock.FormatRFC3339(clock.Now())

	if _, err := tx.ExecContext(ctx, `
		UPDATE workloads
		SET name = ?,
			description = ?,
			spec_json = ?,
			env_json = ?,
			data_mappings_json = ?,
			config_revision = ?,
			desired_state = ?,
			updated_at = ?
		WHERE id = ?`,
		next.Name,
		next.Description,
		string(next.Spec),
		string(envBytes),
		dmJSON,
		next.ConfigRevision,
		next.DesiredState,
		next.UpdatedAt,
		id,
	); err != nil {
		return Workload{}, fmt.Errorf("update workload: %w", err)
	}
	// Task completion or deletion may have raced the SSH read.
	next, _, err = s.GetByIDTx(ctx, tx, id)
	if err != nil {
		return Workload{}, err
	}

	if newArtifactID != "" {
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO workload_artifact_refs (workload_id, artifact_id)
			VALUES (?, ?)
			ON CONFLICT(workload_id) DO UPDATE SET artifact_id = excluded.artifact_id`,
			id, newArtifactID,
		); err != nil {
			if isForeignKeyConstraintError(err) {
				return Workload{}, resourceNotFound("artifact", newArtifactID)
			}
			return Workload{}, fmt.Errorf("update workload artifact ref: %w", err)
		}
	}

	if in.DataMappings != nil {
		if err := syncWorkloadMappingRefsTx(ctx, tx, existing.ServerID, existing.ID, existing.Slug, next.Name, parsedEntries, next.UpdatedAt); err != nil {
			return Workload{}, err
		}
	} else if in.Name != nil {
		if _, err := tx.ExecContext(ctx, `
			UPDATE workload_mapping_refs
			SET workload_name = ?, updated_at = ?
			WHERE workload_id = ? AND active = 1`,
			next.Name, next.UpdatedAt, existing.ID,
		); err != nil {
			return Workload{}, fmt.Errorf("update workload_name on mapping refs: %w", err)
		}
	}

	if err := tx.Commit(); err != nil {
		return Workload{}, fmt.Errorf("commit patch workload tx: %w", err)
	}

	s.logger.Info("workload patched",
		slog.String("workload_id", next.ID),
		slog.Int("config_revision", next.ConfigRevision),
		slog.Int("deployed_revision", next.DeployedRevision),
	)
	return next, nil
}

// Delete removes a workload record synchronously inside a transaction when allowed:
// - If an active task exists (via ActiveTaskCheck), returns 409 WORKLOAD_BUSY.
// - If remote deployment may have modified the destination and !forceLocal, returns 409 WORKLOAD_REMOTE_ACTIVE.
// - Otherwise deletes the workload row (cascading workload_artifact_refs).
func (s *Service) Delete(ctx context.Context, id string, forceLocal bool) error {
	if ctx == nil {
		ctx = context.Background()
	}
	if s == nil || s.db == nil {
		return errors.New("workload service db is not configured")
	}

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin delete workload tx: %w", err)
	}
	defer func() {
		_ = tx.Rollback()
	}()

	var deployedRevision int
	var remoteTouched bool
	err = tx.QueryRowContext(ctx, `SELECT deployed_revision,remote_touched FROM workloads WHERE id = ?`, id).Scan(&deployedRevision, &remoteTouched)
	if errors.Is(err, sql.ErrNoRows) {
		return resourceNotFound("workload", id)
	}
	if err != nil {
		return fmt.Errorf("query workload for delete: %w", err)
	}

	if check := s.getActiveTaskCheck(); check != nil {
		activeTaskID, err := check(ctx, tx, id)
		if err != nil {
			return err
		}
		if activeTaskID != "" {
			return apperr.New(
				http.StatusConflict,
				apperr.CodeWorkloadBusy,
				"workload has an active task in progress",
				map[string]any{
					"workload_id":    id,
					"active_task_id": activeTaskID,
				},
			)
		}
	}

	if (deployedRevision > 0 || remoteTouched) && !forceLocal {
		return apperr.New(
			http.StatusConflict,
			apperr.CodeWorkloadRemoteActive,
			"deployed workload cannot be deleted directly without force_local=true",
			map[string]any{
				"workload_id":       id,
				"deployed_revision": deployedRevision,
			},
		)
	}

	if err := deactivateWorkloadMappingRefsTx(ctx, tx, id, forceLocal); err != nil {
		return err
	}

	res, err := tx.ExecContext(ctx, `DELETE FROM workloads WHERE id = ?`, id)
	if err != nil {
		return fmt.Errorf("delete workload: %w", err)
	}
	affected, err := res.RowsAffected()
	if err != nil {
		return fmt.Errorf("check deleted workload rows: %w", err)
	}
	if affected == 0 {
		return resourceNotFound("workload", id)
	}

	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit delete workload tx: %w", err)
	}

	s.logger.Info("workload deleted",
		slog.String("workload_id", id),
		slog.Bool("force_local", forceLocal),
	)
	return nil
}

// ReferencedWorkloadIDsTx returns the sorted list of workload IDs whose desired configuration
// currently references artifactID, queried within the caller's transaction.
func (s *Service) ReferencedWorkloadIDsTx(ctx context.Context, tx *sql.Tx, artifactID string) ([]string, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if tx == nil {
		return nil, errors.New("transaction must not be nil")
	}

	rows, err := tx.QueryContext(ctx,
		`SELECT workload_id FROM workload_artifact_refs WHERE artifact_id = ? ORDER BY workload_id ASC`,
		artifactID,
	)
	if err != nil {
		return nil, fmt.Errorf("query workload artifact references: %w", err)
	}
	defer func() {
		_ = rows.Close()
	}()

	ids := make([]string, 0)
	for rows.Next() {
		var wid string
		if err := rows.Scan(&wid); err != nil {
			return nil, fmt.Errorf("scan workload artifact reference: %w", err)
		}
		ids = append(ids, wid)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate workload artifact references: %w", err)
	}
	return ids, nil
}

// ArtifactReferenceCheck returns an artifact.ReferenceCheck preventing deletion of any
// artifact referenced by a workload's desired configuration.
func (s *Service) ArtifactReferenceCheck(additional ...func(context.Context, *sql.Tx, string) ([]string, error)) artifact.ReferenceCheck {
	return func(ctx context.Context, tx *sql.Tx, artifactID string) error {
		ids, err := s.ReferencedWorkloadIDsTx(ctx, tx, artifactID)
		if err != nil {
			return err
		}
		for _, lookup := range additional {
			more, err := lookup(ctx, tx, artifactID)
			if err != nil {
				return err
			}
			ids = append(ids, more...)
		}
		slices.Sort(ids)
		ids = slices.Compact(ids)
		if len(ids) > 0 {
			return apperr.New(
				http.StatusConflict,
				apperr.CodeArtifactInUse,
				"artifact is referenced by one or more workloads",
				map[string]any{
					"artifact_id":  artifactID,
					"workload_ids": ids,
				},
			)
		}
		return nil
	}
}

// ApplyDeploySuccessTx records a successful deployment revision and observed state inside
// the caller's transaction without modifying config_revision, spec_json, or env_json
// (preserving concurrent PATCH updates per AT-09).
func (s *Service) ApplyDeploySuccessTx(
	ctx context.Context,
	tx *sql.Tx,
	id string,
	deployedRevision int,
	observedState string,
	syncedAt string,
) error {
	if ctx == nil {
		ctx = context.Background()
	}
	if tx == nil {
		return errors.New("transaction must not be nil")
	}
	now := clock.FormatRFC3339(clock.Now())
	res, err := tx.ExecContext(ctx, `
		UPDATE workloads
		SET deployed_revision = ?,
			observed_state = ?,
			last_synced_at = ?,
			updated_at = ?
		WHERE id = ?`,
		deployedRevision,
		observedState,
		syncedAt,
		now,
		id,
	)
	if err != nil {
		return fmt.Errorf("apply workload deploy result: %w", err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return fmt.Errorf("check updated workload rows: %w", err)
	}
	if n == 0 {
		return resourceNotFound("workload", id)
	}
	return nil
}

// DeleteTx deletes a workload record inside the caller's transaction (for async remove completion).
func (s *Service) DeleteTx(ctx context.Context, tx *sql.Tx, id string) error {
	if ctx == nil {
		ctx = context.Background()
	}
	if tx == nil {
		return errors.New("transaction must not be nil")
	}
	if err := deactivateWorkloadMappingRefsTx(ctx, tx, id, false); err != nil {
		return err
	}
	res, err := tx.ExecContext(ctx, `DELETE FROM workloads WHERE id = ?`, id)
	if err != nil {
		return fmt.Errorf("delete workload in tx: %w", err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return fmt.Errorf("check deleted workload rows in tx: %w", err)
	}
	if n == 0 {
		return resourceNotFound("workload", id)
	}
	return nil
}

// UpdateObservedState updates observed_state and optional last_synced_at for a workload.
func (s *Service) UpdateObservedState(ctx context.Context, id, observedState string, syncedAt *string) error {
	if ctx == nil {
		ctx = context.Background()
	}
	if s == nil || s.db == nil {
		return errors.New("workload service db is not configured")
	}

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin update workload observed state tx: %w", err)
	}
	defer func() {
		_ = tx.Rollback()
	}()
	if err := s.UpdateObservedStateTx(ctx, tx, id, observedState, syncedAt); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit update workload observed state tx: %w", err)
	}
	return nil
}

// UpdateObservedStateTx updates observed_state and optional last_synced_at within the caller's transaction.
func (s *Service) UpdateObservedStateTx(ctx context.Context, tx *sql.Tx, id, observedState string, syncedAt *string) error {
	if ctx == nil {
		ctx = context.Background()
	}
	if tx == nil {
		return errors.New("transaction must not be nil")
	}

	now := clock.FormatRFC3339(clock.Now())
	var (
		res sql.Result
		err error
	)
	if syncedAt != nil {
		res, err = tx.ExecContext(ctx, `
			UPDATE workloads
			SET observed_state = ?,
				last_synced_at = ?,
				updated_at = ?
			WHERE id = ?`,
			observedState, *syncedAt, now, id,
		)
	} else {
		res, err = tx.ExecContext(ctx, `
			UPDATE workloads
			SET observed_state = ?,
				updated_at = ?
			WHERE id = ?`,
			observedState, now, id,
		)
	}
	if err != nil {
		return fmt.Errorf("update workload observed state: %w", err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return fmt.Errorf("check updated workload rows: %w", err)
	}
	if n == 0 {
		return resourceNotFound("workload", id)
	}
	return nil
}

type rowScanner interface {
	Scan(dest ...any) error
}

func (s *Service) scanWorkloadWithServerStatus(scanner rowScanner) (Workload, string, error) {
	var (
		w            Workload
		specStr      string
		envStr       string
		source       string
		lastSyncedAt sql.NullString
		serverStatus string
	)

	err := scanner.Scan(
		&w.ID,
		&w.ServerID,
		&w.Slug,
		&w.Name,
		&w.Description,
		&w.Type,
		&specStr,
		&envStr,
		&source,
		&w.ConfigRevision,
		&w.DeployedRevision,
		&w.DesiredState,
		&w.ObservedState,
		&lastSyncedAt,
		&w.CreatedAt,
		&w.UpdatedAt,
		&serverStatus,
	)
	if err != nil {
		return Workload{}, "", err
	}

	if lastSyncedAt.Valid {
		ts := lastSyncedAt.String
		w.LastSyncedAt = &ts
	}

	trimmedSpec := strings.TrimSpace(specStr)
	if trimmedSpec == "" {
		trimmedSpec = "{}"
	}
	w.Spec = json.RawMessage(trimmedSpec)

	w.Env = make(map[string]string)
	if trimmedEnv := strings.TrimSpace(envStr); trimmedEnv != "" && trimmedEnv != "{}" {
		if err := json.Unmarshal([]byte(trimmedEnv), &w.Env); err != nil {
			return Workload{}, "", fmt.Errorf("unmarshal env_json: %w", err)
		}
		if w.Env == nil {
			w.Env = make(map[string]string)
		}
	}

	if s.projects {
		if err := json.Unmarshal([]byte(source), &w.ProjectStatus); err != nil {
			return Workload{}, "", err
		}
	} else if trimmedDM := strings.TrimSpace(source); trimmedDM != "" && trimmedDM != "{}" {
		if err := json.Unmarshal([]byte(trimmedDM), &w.DataMappings); err != nil {
			return Workload{}, "", fmt.Errorf("unmarshal data_mappings_json: %w", err)
		}
	}

	return w, serverStatus, nil
}

func finalizeWorkloadDTO(w *Workload, serverStatus string) {
	if w == nil {
		return
	}
	w.HasPendingChanges = w.ConfigRevision != w.DeployedRevision
	if w.Env == nil {
		w.Env = make(map[string]string)
	}
	if serverStatus == server.StatusOffline {
		w.ObservedState = ObservedStateServerOffline
	}
}

func resourceNotFound(resource, id string) *apperr.AppError {
	return apperr.New(
		http.StatusNotFound,
		apperr.CodeNotFound,
		resource+" not found",
		map[string]any{
			"resource": resource,
			"id":       id,
		},
	)
}

func slugConflictError() *apperr.AppError {
	return apperr.New(
		http.StatusConflict,
		apperr.CodeConflict,
		"workload slug already exists on this server",
		map[string]any{
			"field": "slug",
		},
	)
}

func isUniqueConstraintError(err error) bool {
	if err == nil {
		return false
	}
	var sqliteErr *sqlite.Error
	if errors.As(err, &sqliteErr) && sqliteErr.Code() == sqliteConstraintUniqueCode {
		return true
	}
	return strings.Contains(strings.ToLower(err.Error()), "unique constraint failed")
}

func isForeignKeyConstraintError(err error) bool {
	if err == nil {
		return false
	}
	var sqliteErr *sqlite.Error
	if errors.As(err, &sqliteErr) && sqliteErr.Code() == sqliteConstraintForeignKeyCode {
		return true
	}
	return strings.Contains(strings.ToLower(err.Error()), "foreign key constraint failed")
}
