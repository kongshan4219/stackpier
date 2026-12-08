package workload

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"

	"github.com/google/uuid"
	"github.com/kongshan4219/stackpier/internal/apperr"
	"github.com/kongshan4219/stackpier/internal/clock"
	"github.com/kongshan4219/stackpier/internal/remote"
	"github.com/kongshan4219/stackpier/internal/task"
	"github.com/kongshan4219/stackpier/internal/workload/driver"
)

type dataMappingDriver interface {
	CheckWorkloadDirAbsent(ctx context.Context, target remote.Target, managedRoot, slug, workloadDir string) error
	SyncDataMappings(ctx context.Context, req driver.SyncDataMappingsRequest) (driver.SyncDataMappingsResult, error)
}

type deploySyncState struct {
	hasMappings   bool
	failureStage  string
	entries       []ParsedMappingEntry
	enteredApply  bool
	syncCompleted bool
}

// syncDeployMappings runs the first-deploy residual check and the two-stage data_mappings
// sync for a deploy task, before any driver-specific release. Non-deploy actions never call it.
func (o *Operations) syncDeployMappings(ctx context.Context, e *task.Execution, w Workload, ref driver.WorkloadRef, st *deploySyncState) error {
	st.hasMappings = !w.DataMappings.IsEmpty()
	fail := func(stage string, err error) error {
		if st.hasMappings {
			st.failureStage = stage
		}
		return err
	}
	_, entries, err := ParseAndValidateDataMappings(w.DataMappings, w.Type, w.Spec, ref.ManagedRoot, w.Slug)
	if err != nil {
		return fail(task.SyncFailureStagePrepare, err)
	}
	st.entries = entries
	// Legacy Compose records missing an Engine identity (remote_touched=1 or deployed_revision>0
	// without Stage 2 mapping draft evidence) must fail in Stage 1 before any remote read/write
	// so data_mappings sync never mutates official targets prior to Compose Engine rejection.
	if w.Type == TypeDockerCompose && (ref.ComposeEngine == nil || (ref.ComposeEngine.ID == "") != (ref.ComposeEngine.Endpoint == "")) {
		return fail(task.SyncFailureStagePrepare, apperr.New(
			http.StatusUnprocessableEntity,
			apperr.CodeDockerUnavailable,
			"missing workload Engine identity",
			map[string]any{"reason": "docker_engine_unconfirmed"},
		))
	}
	touched, err := o.loadWorkloadRemoteTouched(ctx, w.ID)
	if err != nil {
		return fail(task.SyncFailureStagePrepare, err)
	}
	firstDeploy := w.DeployedRevision == 0 && !touched
	if !st.hasMappings && !firstDeploy {
		return nil
	}
	drv, err := o.dataMappingDriverForType(w.Type)
	if err != nil {
		return fail(task.SyncFailureStagePrepare, err)
	}
	workloadDir := WorkloadDir(ref.ManagedRoot, w.Slug)
	if firstDeploy {
		if err := drv.CheckWorkloadDirAbsent(ctx, ref.Target, ref.ManagedRoot, w.Slug, workloadDir); err != nil {
			return fail(task.SyncFailureStagePrepare, err)
		}
	}
	if !st.hasMappings {
		return nil
	}
	runUser, err := extractRunUserForMappingSync(w.Type, w.Spec)
	if err != nil {
		return fail(task.SyncFailureStagePrepare, err)
	}
	items := make([]driver.DataMappingItem, 0, len(entries))
	for _, entry := range entries {
		items = append(items, driver.DataMappingItem{
			Kind: entry.Kind, RawMapping: entry.RawMapping, LocalSource: entry.LocalSource,
			RemoteRelPath: entry.RemoteRelPath, RemoteAbsPath: entry.RemoteAbsPath,
		})
	}
	res, err := drv.SyncDataMappings(ctx, driver.SyncDataMappingsRequest{
		Target:      ref.Target,
		ManagedRoot: ref.ManagedRoot,
		Slug:        w.Slug,
		WorkloadDir: workloadDir,
		TaskID:      e.Task.ID,
		RunUser:     runUser,
		SourceRoot:  o.sourceRoot,
		Mappings:    items,
		Output:      e.Output,
		OnEnteringApply: func(ctx context.Context) error {
			if err := o.recordEnteringMappingApply(ctx, e.Task.ID, w, entries); err != nil {
				return err
			}
			st.enteredApply = true
			return nil
		},
		OnTargetState: func(ctx context.Context, targetPath, state string) error {
			return o.recordMappingTargetState(ctx, e.Task.ID, w.ServerID, targetPath, state)
		},
	})
	if err != nil {
		stage := res.Stage
		if stage == "" {
			stage = task.SyncFailureStagePrepare
			if st.enteredApply {
				stage = task.SyncFailureStageSync
			}
		}
		return fail(stage, err)
	}
	st.syncCompleted = true
	return nil
}

// SetSourceRoot overrides the base directory for resolving relative data_mappings local sources.
// Production leaves this empty to default to the executable directory; tests inject t.TempDir().
func (o *Operations) SetSourceRoot(dir string) {
	if o == nil {
		return
	}
	o.sourceRoot = dir
}

func (o *Operations) dataMappingDriverForType(workloadType string) (dataMappingDriver, error) {
	if workloadType == TypeDockerCompose {
		return o.requireComposeDriver()
	}
	return o.requireSystemdDriver()
}

func (o *Operations) loadWorkloadRemoteTouched(ctx context.Context, workloadID string) (bool, error) {
	var touched bool
	if err := o.workloads.db.QueryRowContext(ctx, `SELECT remote_touched != 0 FROM workloads WHERE id = ?`, workloadID).Scan(&touched); err != nil {
		return false, err
	}
	return touched, nil
}

func (o *Operations) hasSyncedMappingEvidence(ctx context.Context, workloadID string) (bool, error) {
	var has bool
	err := o.workloads.db.QueryRowContext(ctx, `
		SELECT EXISTS(
			SELECT 1
			FROM workload_mapping_refs r
			JOIN workload_mapping_targets t ON t.id = r.target_id
			WHERE r.workload_id = ?
			  AND t.sync_state IN ('synced', 'unknown')
		) OR EXISTS(
			SELECT 1
			FROM tasks tk
			JOIN task_mapping_results mr ON mr.task_id = tk.id
			WHERE tk.workload_id = ?
			  AND tk.action = 'deploy'
			  AND (
				mr.result IN ('confirmed', 'unknown')
				OR tk.sync_failure_stage IN ('sync', 'deploy_workload')
			  )
		)`,
		workloadID, workloadID,
	).Scan(&has)
	return has, err
}

func (o *Operations) loadProtectedMappingTargets(ctx context.Context, serverID, workloadDir string) ([]driver.ProtectedMappingTarget, error) {
	prefix := strings.TrimRight(workloadDir, "/") + "/"
	rows, err := o.workloads.db.QueryContext(ctx, `
		SELECT target_path, kind
		FROM workload_mapping_targets
		WHERE server_id = ?
		  AND target_path LIKE ? ESCAPE '\'
		  AND sync_state IN ('synced', 'unknown')
		  AND last_delete_result NOT IN ('deleted', 'absent')
		ORDER BY target_path ASC`,
		serverID, escapeSQLLikePrefix(prefix)+"%",
	)
	if err != nil {
		return nil, fmt.Errorf("query protected mapping targets: %w", err)
	}
	defer func() {
		_ = rows.Close()
	}()

	var targets []driver.ProtectedMappingTarget
	for rows.Next() {
		var item driver.ProtectedMappingTarget
		if err := rows.Scan(&item.TargetPath, &item.Kind); err != nil {
			return nil, fmt.Errorf("scan protected mapping target: %w", err)
		}
		if strings.HasPrefix(item.TargetPath, prefix) {
			targets = append(targets, item)
		}
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate protected mapping targets: %w", err)
	}
	return targets, nil
}

func escapeSQLLikePrefix(s string) string {
	r := strings.NewReplacer(`\`, `\\`, `%`, `\%`, `_`, `\_`)
	return r.Replace(s)
}

func (o *Operations) recordEnteringMappingApply(ctx context.Context, taskID string, w Workload, entries []ParsedMappingEntry) error {
	tx, err := o.workloads.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin entering mapping apply tx: %w", err)
	}
	defer func() {
		_ = tx.Rollback()
	}()

	if _, err := tx.ExecContext(ctx, `UPDATE workloads SET remote_touched = 1 WHERE id = ?`, w.ID); err != nil {
		return fmt.Errorf("mark workload remote_touched before mapping apply: %w", err)
	}

	now := clock.FormatRFC3339(clock.Now())
	for _, entry := range entries {
		if err := ensureMappingTargetAndRefForSyncTx(ctx, tx, w, entry, now); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO task_mapping_results (task_id, seq, target_path, kind, raw_mapping, result, updated_at)
			VALUES (?, ?, ?, ?, ?, ?, ?)
			ON CONFLICT(task_id, target_path) DO UPDATE SET
				seq = excluded.seq,
				kind = excluded.kind,
				raw_mapping = excluded.raw_mapping,
				result = excluded.result,
				updated_at = excluded.updated_at`,
			taskID, entry.Seq, entry.RemoteAbsPath, entry.Kind, entry.RawMapping, task.MappingResultNotStarted, now,
		); err != nil {
			return fmt.Errorf("insert initial task_mapping_results row for %s: %w", entry.RemoteAbsPath, err)
		}
	}

	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit entering mapping apply tx: %w", err)
	}
	return nil
}

// ensureMappingTargetAndRefForSyncTx guarantees that every target present in the accepted
// task snapshot has a durable workload_mapping_targets row and historical ref row even if
// the workload's live config was edited or its unreferenced record was deleted after enqueue.
func ensureMappingTargetAndRefForSyncTx(ctx context.Context, tx *sql.Tx, w Workload, entry ParsedMappingEntry, now string) error {
	var targetID string
	err := tx.QueryRowContext(ctx, `
		SELECT id FROM workload_mapping_targets
		WHERE server_id = ? AND target_path = ?`,
		w.ServerID, entry.RemoteAbsPath,
	).Scan(&targetID)
	if err == sql.ErrNoRows {
		targetID = uuid.NewString()
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO workload_mapping_targets (
				id, server_id, target_path, kind, workload_slug,
				sync_state, first_seen_at, last_synced_at, last_delete_result, last_delete_at
			) VALUES (?, ?, ?, ?, ?, ?, ?, NULL, '', NULL)`,
			targetID, w.ServerID, entry.RemoteAbsPath, entry.Kind, w.Slug,
			MappingSyncStateConfiguredOnly, now,
		); err != nil {
			return fmt.Errorf("ensure mapping target %s: %w", entry.RemoteAbsPath, err)
		}
	} else if err != nil {
		return fmt.Errorf("lookup mapping target %s: %w", entry.RemoteAbsPath, err)
	} else {
		// Preserve existing target kind until Stage 2 actually mutates this target in
		// recordMappingTargetState so not_started targets never clobber a newer PATCH's kind.
		if _, err := tx.ExecContext(ctx, `
			UPDATE workload_mapping_targets
			SET workload_slug = ?
			WHERE id = ?`,
			w.Slug, targetID,
		); err != nil {
			return fmt.Errorf("refresh mapping target %s: %w", entry.RemoteAbsPath, err)
		}
	}

	// Ensure a ref exists for this workload without reactivating a mapping already removed by a newer PATCH.
	if _, err := tx.ExecContext(ctx, `
		INSERT INTO workload_mapping_refs (
			target_id, workload_id, workload_slug, workload_name, raw_mapping, active, detached, updated_at
		) VALUES (?, ?, ?, ?, ?, 0, 0, ?)
		ON CONFLICT(target_id, workload_id) DO NOTHING`,
		targetID, w.ID, w.Slug, w.Name, entry.RawMapping, now,
	); err != nil {
		return fmt.Errorf("ensure mapping ref for %s: %w", entry.RemoteAbsPath, err)
	}
	return nil
}

func (o *Operations) recordMappingTargetState(ctx context.Context, taskID, serverID, targetPath, state string) error {
	tx, err := o.workloads.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin mapping target state tx: %w", err)
	}
	defer func() {
		_ = tx.Rollback()
	}()

	var snapshotKind string
	if err := tx.QueryRowContext(ctx, `
		SELECT kind FROM task_mapping_results
		WHERE task_id = ? AND target_path = ?`,
		taskID, targetPath,
	).Scan(&snapshotKind); err != nil && !errors.Is(err, sql.ErrNoRows) {
		return fmt.Errorf("query task_mapping_results kind (%s): %w", targetPath, err)
	}

	now := clock.FormatRFC3339(clock.Now())
	if _, err := tx.ExecContext(ctx, `
		UPDATE task_mapping_results
		SET result = ?, updated_at = ?
		WHERE task_id = ? AND target_path = ?`,
		state, now, taskID, targetPath,
	); err != nil {
		return fmt.Errorf("update task_mapping_results (%s -> %s): %w", targetPath, state, err)
	}

	switch state {
	case task.MappingResultConfirmed:
		if _, err := tx.ExecContext(ctx, `
			UPDATE workload_mapping_targets
			SET kind = COALESCE(NULLIF(?, ''), kind),
				sync_state = ?,
				last_synced_at = ?,
				last_delete_result = '',
				last_delete_at = NULL
			WHERE server_id = ? AND target_path = ?`,
			snapshotKind, MappingSyncStateSynced, now, serverID, targetPath,
		); err != nil {
			return fmt.Errorf("mark mapping target synced (%s): %w", targetPath, err)
		}
	case task.MappingResultUnknown:
		if _, err := tx.ExecContext(ctx, `
			UPDATE workload_mapping_targets
			SET kind = COALESCE(NULLIF(?, ''), kind),
				sync_state = ?,
				last_synced_at = CASE WHEN ? <> '' AND kind <> ? THEN NULL ELSE last_synced_at END,
				last_delete_result = '',
				last_delete_at = NULL
			WHERE server_id = ? AND target_path = ?`,
			snapshotKind, MappingSyncStateUnknown, snapshotKind, snapshotKind, serverID, targetPath,
		); err != nil {
			return fmt.Errorf("mark mapping target unknown (%s): %w", targetPath, err)
		}
	}

	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit mapping target state tx: %w", err)
	}
	return nil
}

// recordPrepareFailureResultsTx persists all-not_started task_mapping_results rows when
// Stage 1 (prepare) fails before entering Stage 2, without touching remote_touched or
// workload_mapping_targets.sync_state.
func recordPrepareFailureResultsTx(ctx context.Context, tx *sql.Tx, taskID string, entries []ParsedMappingEntry) error {
	if len(entries) == 0 {
		return nil
	}
	now := clock.FormatRFC3339(clock.Now())
	for _, entry := range entries {
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO task_mapping_results (task_id, seq, target_path, kind, raw_mapping, result, updated_at)
			VALUES (?, ?, ?, ?, ?, ?, ?)
			ON CONFLICT(task_id, target_path) DO NOTHING`,
			taskID, entry.Seq, entry.RemoteAbsPath, entry.Kind, entry.RawMapping, task.MappingResultNotStarted, now,
		); err != nil {
			return fmt.Errorf("record prepare-stage not_started result for %s: %w", entry.RemoteAbsPath, err)
		}
	}
	return nil
}

// recoverInterruptedMappingTasksTx transitions any unconfirmed targets of interrupted deploy
// tasks that had already entered Stage 2 to "unknown" and updates workload_mapping_targets.
func recoverInterruptedMappingTasksTx(ctx context.Context, tx *sql.Tx, items []task.Task) error {
	now := clock.FormatRFC3339(clock.Now())
	for _, item := range items {
		if item.Action != task.ActionDeploy {
			continue
		}
		rows, err := tx.QueryContext(ctx, `
			SELECT target_path, result
			FROM task_mapping_results
			WHERE task_id = ?`,
			item.ID,
		)
		if err != nil {
			return fmt.Errorf("query interrupted task_mapping_results for %s: %w", item.ID, err)
		}
		var (
			total         int
			inFlightPaths []string
			notStartedCnt int
		)
		for rows.Next() {
			var tp, res string
			if err := rows.Scan(&tp, &res); err != nil {
				_ = rows.Close()
				return fmt.Errorf("scan interrupted task_mapping_results: %w", err)
			}
			total++
			switch res {
			case task.MappingResultUnknown:
				inFlightPaths = append(inFlightPaths, tp)
			case task.MappingResultNotStarted:
				notStartedCnt++
			}
		}
		if err := rows.Err(); err != nil {
			_ = rows.Close()
			return fmt.Errorf("iterate interrupted task_mapping_results: %w", err)
		}
		if err := rows.Close(); err != nil {
			return fmt.Errorf("close interrupted task_mapping_results: %w", err)
		}
		if total == 0 {
			// Task was interrupted before entering Stage 2 (pending or prepare).
			// Recover prepare-stage mapping results from the accepted execution snapshot
			// without touching remote_touched or workload_mapping_targets.sync_state.
			if err := recoverInterruptedPrepareTaskTx(ctx, tx, item); err != nil {
				return err
			}
			continue
		}

		if len(inFlightPaths) > 0 || notStartedCnt > 0 {
			if len(inFlightPaths) > 0 {
				if _, err := tx.ExecContext(ctx, `
					UPDATE task_mapping_results
					SET result = ?, updated_at = ?
					WHERE task_id = ? AND result = ?`,
					task.MappingResultUnknown, now, item.ID, task.MappingResultUnknown,
				); err != nil {
					return fmt.Errorf("refresh interrupted unknown task_mapping_results for %s: %w", item.ID, err)
				}
				for _, tp := range inFlightPaths {
					if _, err := tx.ExecContext(ctx, `
						UPDATE workload_mapping_targets
						SET sync_state = ?,
							last_delete_result = '',
							last_delete_at = NULL
						WHERE server_id = ? AND target_path = ?`,
						MappingSyncStateUnknown, item.ServerID, tp,
					); err != nil {
						return fmt.Errorf("mark interrupted mapping target unknown (%s): %w", tp, err)
					}
				}
			}
			if _, err := tx.ExecContext(ctx, `
				UPDATE tasks
				SET sync_failure_stage = ?
				WHERE id = ? AND sync_failure_stage = ''`,
				task.SyncFailureStageSync, item.ID,
			); err != nil {
				return fmt.Errorf("set interrupted sync_failure_stage=sync for %s: %w", item.ID, err)
			}
		} else {
			if _, err := tx.ExecContext(ctx, `
				UPDATE tasks
				SET sync_failure_stage = ?
				WHERE id = ? AND sync_failure_stage = ''`,
				task.SyncFailureStageDeployWorkload, item.ID,
			); err != nil {
				return fmt.Errorf("set interrupted sync_failure_stage=deploy_workload for %s: %w", item.ID, err)
			}
		}
	}
	return nil
}

func recoverInterruptedPrepareTaskTx(ctx context.Context, tx *sql.Tx, item task.Task) error {
	var inputJSON string
	err := tx.QueryRowContext(ctx, `SELECT input_json FROM task_executions WHERE task_id = ?`, item.ID).Scan(&inputJSON)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("query interrupted task_execution %s: %w", item.ID, err)
	}
	if strings.TrimSpace(inputJSON) == "" {
		return nil
	}

	var snap executionSnapshot
	if err := json.Unmarshal([]byte(inputJSON), &snap); err != nil {
		return fmt.Errorf("unmarshal interrupted execution snapshot for %s: %w", item.ID, err)
	}
	w := Workload(snap.Workload)
	if w.DataMappings.IsEmpty() {
		return nil
	}

	serverID := w.ServerID
	if serverID == "" {
		serverID = item.ServerID
	}
	var managedRoot string
	err = tx.QueryRowContext(ctx, `SELECT managed_root FROM servers WHERE id = ?`, serverID).Scan(&managedRoot)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("query managed_root for interrupted task %s: %w", item.ID, err)
	}

	if _, entries, parseErr := ParseAndValidateDataMappings(w.DataMappings, w.Type, w.Spec, managedRoot, w.Slug); parseErr == nil && len(entries) > 0 {
		if err := recordPrepareFailureResultsTx(ctx, tx, item.ID, entries); err != nil {
			return err
		}
	}
	if _, err := tx.ExecContext(ctx, `
		UPDATE tasks
		SET sync_failure_stage = ?
		WHERE id = ? AND sync_failure_stage = ''`,
		task.SyncFailureStagePrepare, item.ID,
	); err != nil {
		return fmt.Errorf("set interrupted sync_failure_stage=prepare for %s: %w", item.ID, err)
	}
	return nil
}

func extractRunUserForMappingSync(workloadType string, specJSON []byte) (string, error) {
	switch workloadType {
	case TypeBinary:
		spec, err := DecodeBinarySpec(specJSON)
		if err != nil {
			return "", err
		}
		return spec.RunUser, nil
	case TypeSystemdService:
		spec, err := DecodeSystemdServiceSpec(specJSON)
		if err != nil {
			return "", err
		}
		return spec.RunUser, nil
	case TypeSystemdTimer:
		spec, err := DecodeSystemdTimerSpec(specJSON)
		if err != nil {
			return "", err
		}
		return spec.RunUser, nil
	case TypeDockerCompose:
		if _, err := DecodeDockerComposeSpec(specJSON); err != nil {
			return "", err
		}
		return "", nil
	default:
		return "", validationError("type", "unsupported", "unsupported workload type")
	}
}
