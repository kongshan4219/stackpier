package workload

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"path"
	"slices"
	"strings"
	"time"

	"github.com/kongshan4219/stackpier/internal/apperr"
	"github.com/kongshan4219/stackpier/internal/clock"
	"github.com/kongshan4219/stackpier/internal/server"
	"github.com/kongshan4219/stackpier/internal/workload/driver"
)

// MappingTargetReference records a historical or active reference from a workload to a mapping target.
type MappingTargetReference struct {
	WorkloadID   string `json:"workload_id"`
	WorkloadSlug string `json:"workload_slug"`
	WorkloadName string `json:"workload_name"`
	RawMapping   string `json:"raw_mapping"`
	Active       bool   `json:"active"`
	Detached     bool   `json:"detached"`
	UpdatedAt    string `json:"updated_at"`
}

// MappingTarget is the server-scoped independent mapping target DTO returned by §4.2.2 APIs.
type MappingTarget struct {
	ID               string                   `json:"id"`
	ServerID         string                   `json:"server_id"`
	TargetPath       string                   `json:"target_path"`
	Kind             string                   `json:"kind"`
	ReferenceState   string                   `json:"reference_state"`
	SyncState        string                   `json:"sync_state"`
	FirstSeenAt      string                   `json:"first_seen_at"`
	LastSyncedAt     *string                  `json:"last_synced_at,omitempty"`
	LastDeleteResult string                   `json:"last_delete_result,omitempty"`
	LastDeleteAt     *string                  `json:"last_delete_at,omitempty"`
	References       []MappingTargetReference `json:"references"`
}

type mappingTargetDeleteDriver interface {
	DeleteMappingTarget(ctx context.Context, req driver.DeleteMappingTargetRequest) (driver.DeleteMappingTargetResult, error)
}

func (o *Operations) mappingTargetDeleteDriver() (mappingTargetDeleteDriver, error) {
	if o != nil && o.systemd != nil {
		return o.systemd, nil
	}
	if o != nil && o.compose != nil {
		return o.compose, nil
	}
	return nil, apperr.New(http.StatusInternalServerError, apperr.CodeInternalError, "remote workload driver is not configured", nil)
}

// ListMappingTargets reads local server-scoped mapping target history without contacting the remote host.
func (o *Operations) ListMappingTargets(ctx context.Context, serverID string) ([]MappingTarget, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if _, err := o.servers.GetByID(ctx, serverID); err != nil {
		return nil, err
	}
	tx, err := o.workloads.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return nil, fmt.Errorf("begin list mapping targets tx: %w", err)
	}
	defer func() {
		_ = tx.Rollback()
	}()
	return listMappingTargetsTx(ctx, tx, serverID)
}

func listMappingTargetsTx(ctx context.Context, tx *sql.Tx, serverID string) ([]MappingTarget, error) {
	rows, err := tx.QueryContext(ctx, `
		SELECT id, server_id, target_path, kind, sync_state,
			first_seen_at, last_synced_at, last_delete_result, last_delete_at
		FROM workload_mapping_targets
		WHERE server_id = ?
		ORDER BY target_path ASC, id ASC`,
		serverID,
	)
	if err != nil {
		return nil, fmt.Errorf("query mapping targets for server %s: %w", serverID, err)
	}
	defer func() {
		_ = rows.Close()
	}()

	items := make([]MappingTarget, 0)
	indexByID := make(map[string]int)
	for rows.Next() {
		item, err := scanMappingTargetRow(rows)
		if err != nil {
			return nil, err
		}
		indexByID[item.ID] = len(items)
		items = append(items, item)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate mapping targets: %w", err)
	}
	if len(items) == 0 {
		return items, nil
	}

	refRows, err := tx.QueryContext(ctx, `
		SELECT r.target_id, r.workload_id, r.workload_slug, r.workload_name,
			r.raw_mapping, r.active, r.detached, r.updated_at
		FROM workload_mapping_refs r
		JOIN workload_mapping_targets t ON t.id = r.target_id
		WHERE t.server_id = ?
		ORDER BY r.target_id ASC, r.active DESC, r.updated_at DESC, r.workload_id ASC`,
		serverID,
	)
	if err != nil {
		return nil, fmt.Errorf("query mapping target refs for server %s: %w", serverID, err)
	}
	defer func() {
		_ = refRows.Close()
	}()

	for refRows.Next() {
		var (
			targetID string
			ref      MappingTargetReference
			active   int
			detached int
		)
		if err := refRows.Scan(
			&targetID,
			&ref.WorkloadID,
			&ref.WorkloadSlug,
			&ref.WorkloadName,
			&ref.RawMapping,
			&active,
			&detached,
			&ref.UpdatedAt,
		); err != nil {
			return nil, fmt.Errorf("scan mapping target ref: %w", err)
		}
		ref.Active = active != 0
		ref.Detached = detached != 0
		if idx, ok := indexByID[targetID]; ok {
			items[idx].References = append(items[idx].References, ref)
		}
	}
	if err := refRows.Err(); err != nil {
		return nil, fmt.Errorf("iterate mapping target refs: %w", err)
	}

	for i := range items {
		items[i].ReferenceState = deriveMappingReferenceState(items[i].References)
	}
	return items, nil
}

func getMappingTargetTx(ctx context.Context, tx *sql.Tx, serverID, targetID string) (MappingTarget, string, error) {
	var (
		item             MappingTarget
		workloadSlug     string
		lastSyncedAt     sql.NullString
		lastDeleteResult string
		lastDeleteAt     sql.NullString
	)
	err := tx.QueryRowContext(ctx, `
		SELECT id, server_id, target_path, kind, workload_slug, sync_state,
			first_seen_at, last_synced_at, last_delete_result, last_delete_at
		FROM workload_mapping_targets
		WHERE id = ? AND server_id = ?`,
		targetID, serverID,
	).Scan(
		&item.ID,
		&item.ServerID,
		&item.TargetPath,
		&item.Kind,
		&workloadSlug,
		&item.SyncState,
		&item.FirstSeenAt,
		&lastSyncedAt,
		&lastDeleteResult,
		&lastDeleteAt,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return MappingTarget{}, "", resourceNotFound("mapping_target", targetID)
	}
	if err != nil {
		return MappingTarget{}, "", fmt.Errorf("query mapping target %s: %w", targetID, err)
	}
	if lastSyncedAt.Valid && lastSyncedAt.String != "" {
		v := lastSyncedAt.String
		item.LastSyncedAt = &v
	}
	item.LastDeleteResult = lastDeleteResult
	if lastDeleteAt.Valid && lastDeleteAt.String != "" {
		v := lastDeleteAt.String
		item.LastDeleteAt = &v
	}
	item.References = make([]MappingTargetReference, 0)

	refRows, err := tx.QueryContext(ctx, `
		SELECT workload_id, workload_slug, workload_name, raw_mapping, active, detached, updated_at
		FROM workload_mapping_refs
		WHERE target_id = ?
		ORDER BY active DESC, updated_at DESC, workload_id ASC`,
		targetID,
	)
	if err != nil {
		return MappingTarget{}, "", fmt.Errorf("query refs for mapping target %s: %w", targetID, err)
	}
	defer func() {
		_ = refRows.Close()
	}()
	for refRows.Next() {
		var (
			ref      MappingTargetReference
			active   int
			detached int
		)
		if err := refRows.Scan(
			&ref.WorkloadID,
			&ref.WorkloadSlug,
			&ref.WorkloadName,
			&ref.RawMapping,
			&active,
			&detached,
			&ref.UpdatedAt,
		); err != nil {
			return MappingTarget{}, "", fmt.Errorf("scan mapping target ref: %w", err)
		}
		ref.Active = active != 0
		ref.Detached = detached != 0
		item.References = append(item.References, ref)
	}
	if err := refRows.Err(); err != nil {
		return MappingTarget{}, "", fmt.Errorf("iterate mapping target refs: %w", err)
	}
	item.ReferenceState = deriveMappingReferenceState(item.References)
	return item, workloadSlug, nil
}

func scanMappingTargetRow(scanner interface{ Scan(dest ...any) error }) (MappingTarget, error) {
	var (
		item             MappingTarget
		lastSyncedAt     sql.NullString
		lastDeleteResult string
		lastDeleteAt     sql.NullString
	)
	if err := scanner.Scan(
		&item.ID,
		&item.ServerID,
		&item.TargetPath,
		&item.Kind,
		&item.SyncState,
		&item.FirstSeenAt,
		&lastSyncedAt,
		&lastDeleteResult,
		&lastDeleteAt,
	); err != nil {
		return MappingTarget{}, fmt.Errorf("scan mapping target: %w", err)
	}
	if lastSyncedAt.Valid && lastSyncedAt.String != "" {
		v := lastSyncedAt.String
		item.LastSyncedAt = &v
	}
	item.LastDeleteResult = lastDeleteResult
	if lastDeleteAt.Valid && lastDeleteAt.String != "" {
		v := lastDeleteAt.String
		item.LastDeleteAt = &v
	}
	item.References = make([]MappingTargetReference, 0)
	return item, nil
}

func deriveMappingReferenceState(refs []MappingTargetReference) string {
	latestTS := ""
	latestDetached := false
	for _, ref := range refs {
		if ref.Active {
			return MappingRefStateReferenced
		}
		if latestTS == "" || ref.UpdatedAt > latestTS {
			latestTS = ref.UpdatedAt
			latestDetached = ref.Detached
		} else if ref.UpdatedAt == latestTS && ref.Detached {
			latestDetached = true
		}
	}
	if latestDetached {
		return MappingRefStateDetached
	}
	return MappingRefStateUnreferenced
}

func (o *Operations) requireNoActiveMappingTasksTx(ctx context.Context, tx *sql.Tx, serverID string) error {
	var active bool
	if err := tx.QueryRowContext(ctx, `
		SELECT EXISTS(
			SELECT 1
			FROM tasks
			WHERE server_id = ?
			  AND status IN ('pending', 'running')
			  AND action IN ('deploy', 'remove')
		)`,
		serverID,
	).Scan(&active); err != nil {
		return fmt.Errorf("check active mapping tasks on server %s: %w", serverID, err)
	}
	if active {
		return apperr.New(
			http.StatusConflict,
			apperr.CodeConflict,
			"a workload deploy or remove task is active on this server; retry after it completes",
			map[string]any{"reason": "workload_busy"},
		)
	}
	return nil
}

// DeleteMappingTargetRecord removes only the local history record for an unreferenced
// mapping target. It never connects to the remote host.
func (o *Operations) DeleteMappingTargetRecord(ctx context.Context, serverID, targetID string) error {
	if ctx == nil {
		ctx = context.Background()
	}
	release, err := o.servers.AcquireOperation(ctx, serverID)
	if err != nil {
		return err
	}
	defer release()

	if _, err := o.servers.GetByID(ctx, serverID); err != nil {
		return err
	}

	tx, err := o.workloads.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin delete mapping target record tx: %w", err)
	}
	defer func() {
		_ = tx.Rollback()
	}()

	if err := o.requireNoActiveMappingTasksTx(ctx, tx, serverID); err != nil {
		return err
	}

	target, _, err := getMappingTargetTx(ctx, tx, serverID, targetID)
	if err != nil {
		return err
	}
	if target.ReferenceState == MappingRefStateReferenced {
		return apperr.New(
			http.StatusConflict,
			apperr.CodeConflict,
			"mapping target is still referenced by an active workload configuration",
			map[string]any{
				"reason": "mapping_target_in_use",
				"paths":  []string{target.TargetPath},
			},
		)
	}

	res, err := tx.ExecContext(ctx, `DELETE FROM workload_mapping_targets WHERE id = ? AND server_id = ?`, targetID, serverID)
	if err != nil {
		return fmt.Errorf("delete mapping target record %s: %w", targetID, err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return err
	}
	if n == 0 {
		return resourceNotFound("mapping_target", targetID)
	}
	return tx.Commit()
}

type boundComposeEngineScope struct {
	engine          driver.ComposeEngine
	observedVolumes []string
}

// DeleteMappingTargetRemote validates confirmation and eligibility, performs remote safety
// and Compose occupancy checks, deletes the single remote target, records the outcome locally,
// and returns the updated MappingTarget record.
func (o *Operations) DeleteMappingTargetRemote(ctx context.Context, serverID, targetID, confirmTargetPath string) (MappingTarget, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if confirmTargetPath == "" {
		return MappingTarget{}, validationError("confirm_target_path", "required", "confirm_target_path is required")
	}

	probe, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()

	release, err := o.servers.AcquireOperation(probe, serverID)
	if err != nil {
		return MappingTarget{}, err
	}
	defer release()

	s, err := o.servers.GetByID(probe, serverID)
	if err != nil {
		return MappingTarget{}, err
	}

	// Perform all local admission checks inside one read transaction before touching the remote host.
	tx, err := o.workloads.db.BeginTx(probe, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return MappingTarget{}, fmt.Errorf("begin mapping target delete admission tx: %w", err)
	}
	target, workloadSlug, err := getMappingTargetTx(probe, tx, serverID, targetID)
	if err != nil {
		_ = tx.Rollback()
		return MappingTarget{}, err
	}
	if confirmTargetPath != target.TargetPath {
		_ = tx.Rollback()
		return MappingTarget{}, validationError(
			"confirm_target_path",
			"confirm_target_path_mismatch",
			"confirm_target_path must exactly match the target_path of the selected mapping target",
		)
	}
	if err := o.requireNoActiveMappingTasksTx(probe, tx, serverID); err != nil {
		_ = tx.Rollback()
		return MappingTarget{}, err
	}
	if target.ReferenceState == MappingRefStateReferenced {
		_ = tx.Rollback()
		return MappingTarget{}, apperr.New(
			http.StatusConflict,
			apperr.CodeConflict,
			"mapping target is still referenced by an active workload configuration",
			map[string]any{
				"reason": "mapping_target_in_use",
				"paths":  []string{target.TargetPath},
			},
		)
	}
	if target.SyncState != MappingSyncStateSynced ||
		target.LastDeleteResult == MappingDeleteResultDeleted ||
		target.LastDeleteResult == MappingDeleteResultAbsent {
		_ = tx.Rollback()
		return MappingTarget{}, apperr.New(
			http.StatusConflict,
			apperr.CodeConflict,
			fmt.Sprintf("mapping target is not eligible for remote deletion (sync_state=%q, last_delete_result=%q)", target.SyncState, target.LastDeleteResult),
			map[string]any{
				"reason": "mapping_target_not_deletable",
				"paths":  []string{target.TargetPath},
			},
		)
	}

	conflictPaths, err := findActiveOverlappingMappingPathsTx(probe, tx, serverID, target.TargetPath)
	if err != nil {
		_ = tx.Rollback()
		return MappingTarget{}, err
	}
	if len(conflictPaths) > 0 {
		_ = tx.Rollback()
		return MappingTarget{}, apperr.New(
			http.StatusConflict,
			apperr.CodeConflict,
			"mapping target overlaps with an active workload mapping on the same server",
			map[string]any{
				"reason": "mapping_target_path_conflict",
				"paths":  conflictPaths,
			},
		)
	}

	artifactConflicts, err := findActiveManagedArtifactConflictsTx(probe, tx, serverID, s.ManagedRoot, target.TargetPath)
	if err != nil {
		_ = tx.Rollback()
		return MappingTarget{}, err
	}
	if len(artifactConflicts) > 0 {
		_ = tx.Rollback()
		return MappingTarget{}, apperr.New(
			http.StatusConflict,
			apperr.CodeConflict,
			"mapping target overlaps with active workload deployment artifacts on the same server",
			map[string]any{
				"reason": "mapping_target_path_conflict",
				"paths":  artifactConflicts,
			},
		)
	}

	if s.Status == server.StatusOffline {
		_ = tx.Rollback()
		return MappingTarget{}, apperr.New(
			http.StatusConflict,
			apperr.CodeConflict,
			"cannot delete remote mapping target while the server is offline",
			map[string]any{"reason": "server_offline"},
		)
	}
	expectedPrefix := strings.TrimRight(WorkloadDir(s.ManagedRoot, workloadSlug), "/") + "/"
	if !strings.HasPrefix(target.TargetPath, expectedPrefix) || target.TargetPath == WorkloadDir(s.ManagedRoot, workloadSlug) {
		_ = tx.Rollback()
		return MappingTarget{}, apperr.New(
			http.StatusConflict,
			apperr.CodeConflict,
			"mapping target path is outside the server's current managed_root namespace",
			map[string]any{
				"reason": "mapping_target_not_deletable",
				"paths":  []string{target.TargetPath},
			},
		)
	}

	boundEngines, err := loadBoundComposeEnginesForServerTx(probe, tx, serverID)
	_ = tx.Rollback()
	if err != nil {
		return MappingTarget{}, err
	}

	delDrv, err := o.mappingTargetDeleteDriver()
	if err != nil {
		return MappingTarget{}, err
	}

	remoteTarget := o.servers.RemoteTarget(s)
	var checkOccupied func(ctx context.Context) error
	if len(boundEngines) > 0 {
		cd, err := o.requireComposeDriver()
		if err != nil {
			return MappingTarget{}, err
		}
		checkOccupied = func(ctx context.Context) error {
			for _, scope := range boundEngines {
				if err := cd.CheckPathsNotOccupiedByEngine(
					ctx,
					remoteTarget,
					s.ManagedRoot,
					scope.engine,
					scope.observedVolumes,
					[]string{target.TargetPath},
				); err != nil {
					return err
				}
			}
			return nil
		}
	}

	delRes, delErr := delDrv.DeleteMappingTarget(probe, driver.DeleteMappingTargetRequest{
		Target:        remoteTarget,
		ManagedRoot:   s.ManagedRoot,
		WorkloadSlug:  workloadSlug,
		TargetPath:    target.TargetPath,
		Kind:          target.Kind,
		CheckOccupied: checkOccupied,
	})

	resultValue := delRes.Result
	if resultValue == "" {
		if delErr == nil {
			resultValue = MappingDeleteResultDeleted
		} else {
			resultValue = MappingDeleteResultUnknown
		}
	}

	// Persist local receipt under a short independent timeout so HTTP client cancellation
	// does not lose the recorded remote delete outcome.
	at := clock.FormatRFC3339(clock.Now())
	writeCtx, done := context.WithTimeout(context.WithoutCancel(ctx), 3*time.Second)
	defer done()
	if _, saveErr := o.workloads.db.ExecContext(writeCtx, `
		UPDATE workload_mapping_targets
		SET last_delete_result = ?,
			last_delete_at = ?
		WHERE id = ? AND server_id = ?`,
		resultValue, at, targetID, serverID,
	); saveErr != nil {
		return MappingTarget{}, fmt.Errorf("record mapping target delete result: %w", saveErr)
	}

	if delErr != nil {
		return MappingTarget{}, redactOperationError(delErr, []string{o.cfg.MasterKey, s.SSHSecret, s.SSHPassphrase})
	}

	readTx, err := o.workloads.db.BeginTx(writeCtx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return MappingTarget{}, fmt.Errorf("begin reload mapping target tx: %w", err)
	}
	defer func() {
		_ = readTx.Rollback()
	}()
	updated, _, err := getMappingTargetTx(writeCtx, readTx, serverID, targetID)
	if err != nil {
		return MappingTarget{}, err
	}
	return updated, nil
}

func findActiveOverlappingMappingPathsTx(ctx context.Context, tx *sql.Tx, serverID, targetPath string) ([]string, error) {
	rows, err := tx.QueryContext(ctx, `
		SELECT DISTINCT t.target_path
		FROM workload_mapping_targets t
		JOIN workload_mapping_refs r ON r.target_id = t.id
		WHERE t.server_id = ?
		  AND r.active = 1
		ORDER BY t.target_path ASC`,
		serverID,
	)
	if err != nil {
		return nil, fmt.Errorf("query active mapping paths on server %s: %w", serverID, err)
	}
	defer func() {
		_ = rows.Close()
	}()

	var conflicts []string
	for rows.Next() {
		var p string
		if err := rows.Scan(&p); err != nil {
			return nil, fmt.Errorf("scan active mapping path: %w", err)
		}
		if PathsOverlap(p, targetPath) {
			conflicts = append(conflicts, p)
		}
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate active mapping paths: %w", err)
	}
	return conflicts, nil
}

func findActiveManagedArtifactConflictsTx(
	ctx context.Context,
	tx *sql.Tx,
	serverID string,
	managedRoot string,
	targetPath string,
) ([]string, error) {
	rows, err := tx.QueryContext(ctx, `
		SELECT slug, type, spec_json, deployed_revision, remote_touched, deployed_config_paths_json
		FROM workloads
		WHERE server_id = ?
		ORDER BY slug ASC`,
		serverID,
	)
	if err != nil {
		return nil, fmt.Errorf("query active workloads for managed artifact check on server %s: %w", serverID, err)
	}
	defer func() {
		_ = rows.Close()
	}()

	seen := make(map[string]struct{})
	var conflicts []string
	addConflict := func(p string) {
		if _, ok := seen[p]; !ok {
			seen[p] = struct{}{}
			conflicts = append(conflicts, p)
		}
	}

	for rows.Next() {
		var (
			slug                string
			workloadType        string
			specJSON            string
			deployedRevision    int
			remoteTouched       int
			deployedConfigPaths sql.NullString
		)
		if err := rows.Scan(&slug, &workloadType, &specJSON, &deployedRevision, &remoteTouched, &deployedConfigPaths); err != nil {
			return nil, fmt.Errorf("scan active workload for managed artifact check: %w", err)
		}

		workloadDir := WorkloadDir(managedRoot, slug)
		if !PathsOverlap(targetPath, workloadDir) {
			continue
		}

		prefix := strings.TrimRight(workloadDir, "/") + "/"
		if rel, ok := strings.CutPrefix(targetPath, prefix); ok {
			firstSeg, _, _ := strings.Cut(rel, "/")
			if strings.HasPrefix(firstSeg, ".stackpier.") {
				addConflict(path.Join(workloadDir, firstSeg))
			}
		}

		managedRelPaths, err := managedArtifactRelPaths(workloadType, json.RawMessage(specJSON))
		if err != nil {
			addConflict(workloadDir)
			continue
		}
		for _, rel := range managedRelPaths {
			managedAbs := path.Join(workloadDir, rel)
			if PathsOverlap(targetPath, managedAbs) {
				addConflict(managedAbs)
			}
		}

		if workloadType == TypeBinary {
			if deployedConfigPaths.Valid {
				var deployedPaths []string
				if err := json.Unmarshal([]byte(deployedConfigPaths.String), &deployedPaths); err != nil || deployedPaths == nil {
					addConflict(workloadDir)
					continue
				}
				for _, rel := range deployedPaths {
					if rel == "" || strings.HasPrefix(rel, "/") || path.Clean(rel) != rel || rel == "." || rel == ".." || strings.HasPrefix(rel, "../") {
						addConflict(workloadDir)
						continue
					}
					managedAbs := path.Join(workloadDir, rel)
					if PathsOverlap(targetPath, managedAbs) {
						addConflict(managedAbs)
					}
				}
			} else if deployedRevision > 0 || remoteTouched != 0 {
				addConflict(workloadDir)
			}
		}
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate active workloads for managed artifact check: %w", err)
	}
	slices.Sort(conflicts)
	return conflicts, nil
}

func loadBoundComposeEnginesForServerTx(ctx context.Context, tx *sql.Tx, serverID string) ([]boundComposeEngineScope, error) {
	rows, err := tx.QueryContext(ctx, `
		SELECT DISTINCT endpoint, engine_id FROM (
			SELECT compose_endpoint AS endpoint, compose_engine_id AS engine_id
			FROM workloads
			WHERE server_id = ? AND type = 'docker_compose'
			  AND compose_endpoint <> '' AND compose_engine_id <> ''
			UNION
			SELECT endpoint, engine_id
			FROM docker_volumes
			WHERE server_id = ? AND endpoint <> '' AND engine_id <> ''
			UNION
			SELECT endpoint, engine_id
			FROM docker_volume_roles
			WHERE server_id = ? AND endpoint <> '' AND engine_id <> ''
			UNION
			SELECT endpoint, engine_id
			FROM compose_engine_history
			WHERE server_id = ? AND endpoint <> '' AND engine_id <> ''
		)
		ORDER BY endpoint ASC, engine_id ASC`,
		serverID, serverID, serverID, serverID,
	)
	if err != nil {
		return nil, fmt.Errorf("query bound Compose engines for server %s: %w", serverID, err)
	}
	var engines []driver.ComposeEngine
	for rows.Next() {
		var eng driver.ComposeEngine
		if err := rows.Scan(&eng.Endpoint, &eng.ID); err != nil {
			_ = rows.Close()
			return nil, fmt.Errorf("scan bound Compose engine: %w", err)
		}
		if strings.TrimSpace(eng.Endpoint) != "" && strings.TrimSpace(eng.ID) != "" {
			engines = append(engines, eng)
		}
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return nil, fmt.Errorf("iterate bound Compose engines: %w", err)
	}
	if err := rows.Close(); err != nil {
		return nil, fmt.Errorf("close bound Compose engines rows: %w", err)
	}

	scopes := make([]boundComposeEngineScope, 0, len(engines))
	for _, eng := range engines {
		vRows, err := tx.QueryContext(ctx, `
			SELECT name
			FROM docker_volumes
			WHERE server_id = ? AND endpoint = ? AND engine_id = ?
			ORDER BY name ASC`,
			serverID, eng.Endpoint, eng.ID,
		)
		if err != nil {
			return nil, fmt.Errorf("query observed docker volumes for engine %s: %w", eng.ID, err)
		}
		var vols []string
		for vRows.Next() {
			var name string
			if err := vRows.Scan(&name); err != nil {
				_ = vRows.Close()
				return nil, fmt.Errorf("scan observed docker volume: %w", err)
			}
			vols = append(vols, name)
		}
		if err := vRows.Err(); err != nil {
			_ = vRows.Close()
			return nil, fmt.Errorf("iterate observed docker volumes: %w", err)
		}
		if err := vRows.Close(); err != nil {
			return nil, fmt.Errorf("close observed docker volumes rows: %w", err)
		}
		scopes = append(scopes, boundComposeEngineScope{
			engine:          eng,
			observedVolumes: vols,
		})
	}
	return scopes, nil
}
