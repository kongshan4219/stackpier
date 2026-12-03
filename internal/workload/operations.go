package workload

import (
	"context"
	"crypto/cipher"
	"database/sql"
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/kongshan4219/stackpier/internal/apperr"
	"github.com/kongshan4219/stackpier/internal/artifact"
	"github.com/kongshan4219/stackpier/internal/clock"
	"github.com/kongshan4219/stackpier/internal/config"
	"github.com/kongshan4219/stackpier/internal/server"
	"github.com/kongshan4219/stackpier/internal/store"
	"github.com/kongshan4219/stackpier/internal/task"
	"github.com/kongshan4219/stackpier/internal/workload/driver"
)

// Operations owns task admission, remote execution and observed state updates.
type Operations struct {
	workloads *Service
	tasks     *task.Service
	servers   *server.Repository
	systemd   *driver.SystemdDriver
	compose   *driver.DockerComposeDriver
	cfg       config.Config
	history   cipher.AEAD
}

func NewOperations(w *Service, t *task.Service, s *server.Repository, sd *driver.SystemdDriver, cd *driver.DockerComposeDriver, c config.Config) *Operations {
	return &Operations{workloads: w, tasks: t, servers: s, systemd: sd, compose: cd, cfg: c}
}

func (o *Operations) requireSystemdDriver() (*driver.SystemdDriver, error) {
	if o == nil || o.systemd == nil {
		return nil, apperr.New(http.StatusInternalServerError, apperr.CodeInternalError, "systemd driver is not configured", nil)
	}
	return o.systemd, nil
}

func (o *Operations) requireComposeDriver() (*driver.DockerComposeDriver, error) {
	if o == nil || o.compose == nil {
		return nil, apperr.New(http.StatusInternalServerError, apperr.CodeInternalError, "docker compose driver is not configured", nil)
	}
	return o.compose, nil
}

type snapshotWorkload Workload // Persist only one copy of the configuration, without HTTP aliases.
type executionSnapshot struct {
	Workload     snapshotWorkload
	Artifact     artifact.Artifact
	PurgeVolumes bool
}

func validateActionForWorkload(w Workload, action string, purge *bool) error {
	switch w.Type {
	case TypeBinary, TypeSystemdService:
		switch action {
		case task.ActionDeploy, task.ActionStart, task.ActionStop, task.ActionRestart, task.ActionRemove:
		default:
			return validationError("action", "unsupported", "unsupported workload action")
		}
		if purge != nil && (action != task.ActionRemove || *purge) {
			return validationError("purge_volumes", "unsupported", "volume removal is only supported for compose workloads")
		}
	case TypeDockerCompose:
		switch action {
		case task.ActionDeploy, task.ActionStart, task.ActionStop, task.ActionRestart, task.ActionRemove:
		default:
			return validationError("action", "unsupported", "unsupported workload action")
		}
		if purge != nil && action != task.ActionRemove {
			return validationError("purge_volumes", "unsupported", "purge_volumes is only supported for remove action")
		}
	case TypeSystemdTimer:
		switch action {
		case task.ActionDeploy, task.ActionStart, task.ActionStop, task.ActionTrigger, task.ActionRemove:
		default:
			return validationError("action", "unsupported", "unsupported workload action")
		}
		if purge != nil && (action != task.ActionRemove || *purge) {
			return validationError("purge_volumes", "unsupported", "volume removal is only supported for compose workloads")
		}
	default:
		return validationError("type", "unsupported", "unsupported workload type")
	}

	if w.DeployedRevision == 0 && (action == task.ActionStart || action == task.ActionStop || action == task.ActionRestart || action == task.ActionTrigger) {
		return validationError("action", "not_deployed", "workload has not been deployed")
	}
	return nil
}

func (o *Operations) Enqueue(ctx context.Context, id, action string, purge *bool) (task.Task, error) {
	return o.tasks.Enqueue(ctx, task.EnqueueRequest{WorkloadID: id, Action: action, PrepareTx: func(ctx context.Context, tx *sql.Tx) (task.PreparedExecution, error) {
		var p task.PreparedExecution
		w, _, err := o.workloads.GetByIDTx(ctx, tx, id)
		if err != nil {
			return p, err
		}
		if err := validateActionForWorkload(w, action, purge); err != nil {
			return p, err
		}
		snap := executionSnapshot{Workload: snapshotWorkload(w)}
		payload := map[string]any{"workload_name": w.Name, "workload_slug": w.Slug, "config_revision": w.ConfigRevision}
		if action == task.ActionRemove && w.Type == TypeDockerCompose {
			purgeVolumes := purge != nil && *purge
			snap.PurgeVolumes = purgeVolumes
			payload["purge_volumes"] = purgeVolumes
		} else if purge != nil {
			payload["purge_volumes"] = *purge
		}
		if action == task.ActionDeploy && w.Type == TypeBinary {
			spec, err := DecodeBinarySpec(w.Spec)
			if err != nil {
				return p, err
			}
			a := &snap.Artifact
			err = tx.QueryRowContext(ctx, `SELECT id,filename,sha256,storage_path FROM artifacts WHERE id=?`, spec.ArtifactID).Scan(&a.ID, &a.Filename, &a.SHA256, &a.StoragePath)
			if err != nil {
				return p, err
			}
			p.ArtifactID = a.ID
			payload["artifact_id"] = a.ID
		}
		p.ServerID = w.ServerID
		p.InputJSON, err = json.Marshal(snap)
		if err != nil {
			return p, err
		}
		p.Payload, err = json.Marshal(payload)
		if err != nil {
			return p, err
		}
		// Admission, the execution snapshot and its redaction history commit together.
		if err := o.rememberEnv(ctx, tx, id, w.ConfigRevision, w.Env); err != nil {
			return p, err
		}
		switch action {
		case task.ActionDeploy:
			err = o.workloads.UpdateObservedStateTx(ctx, tx, id, ObservedStateDeploying, nil)
		case task.ActionRemove:
			err = o.workloads.UpdateObservedStateTx(ctx, tx, id, ObservedStateRemoving, nil)
		}
		return p, err
	}})
}

func (o *Operations) Recover(ctx context.Context) error {
	_, err := o.tasks.RecoverInterrupted(ctx, func(ctx context.Context, tx *sql.Tx, items []task.Task) error {
		for _, item := range items {
			if item.WorkloadID != nil {
				if _, err := tx.ExecContext(ctx, `UPDATE workloads SET observed_state='unknown' WHERE id=? AND observed_state IN ('deploying','removing')`, *item.WorkloadID); err != nil {
					return err
				}
			}
		}
		return nil
	})
	return err
}

func (o *Operations) reference(ctx context.Context, w Workload) (driver.WorkloadRef, []string, bool, error) {
	secrets, err := o.historicalSecrets(ctx, w)
	if err != nil {
		return driver.WorkloadRef{}, nil, false, err
	}
	secrets = append(secrets, o.cfg.MasterKey)
	for _, v := range w.Env {
		secrets = append(secrets, v)
	}
	s, err := o.servers.GetByID(ctx, w.ServerID)
	if err != nil {
		return driver.WorkloadRef{}, secrets, false, err
	}
	secrets = append(secrets, s.SSHSecret, s.SSHPassphrase)
	ref := driver.WorkloadRef{ManagedRoot: s.ManagedRoot, Slug: w.Slug, Target: o.servers.RemoteTarget(s)}
	if w.Type == TypeDockerCompose {
		var engine driver.ComposeEngine
		var bound bool
		err := o.workloads.db.QueryRowContext(ctx, `SELECT compose_endpoint,compose_engine_id,remote_touched OR deployed_revision>0 FROM workloads WHERE id=?`, w.ID).Scan(&engine.Endpoint, &engine.ID, &bound)
		if err != nil {
			return driver.WorkloadRef{}, secrets, false, err
		}
		// A nil identity prevents remote access to a legacy deployment. Offline
		// sync can still report server_offline without contacting that Engine.
		if !bound || engine.Endpoint != "" && engine.ID != "" {
			ref.ComposeEngine = &engine
		}
	}
	return ref, secrets, s.Status == server.StatusOffline, nil
}

func (o *Operations) Run(ctx context.Context, e *task.Execution) (task.ExecutionResult, error) {
	var snap executionSnapshot
	if err := json.Unmarshal(e.InputJSON, &snap); err != nil {
		return task.ExecutionResult{}, err
	}
	w := Workload(snap.Workload)
	ref, secrets, offline, err := o.reference(ctx, w)
	if err := e.AddSecrets(secrets...); err != nil {
		return task.ExecutionResult{}, err
	}
	state := ObservedStateUnknown
	action := e.Task.Action
	if err == nil {
		remoteCtx, cancel := context.WithTimeout(ctx, 5*time.Minute)
		state, err = o.execute(remoteCtx, e, snap, ref)
		cancel()
	}
	// Deploy and control already query remote state after their last remote mutation.
	// Refresh on failure as well, but preserve the original action error and revision.
	hasObservation := err == nil && action != task.ActionRemove
	if err != nil {
		state = ObservedStateUnknown
		if shouldRefreshAfterFailure(w, err) && ref.Target.ServerID != "" && !offline && ctx.Err() == nil {
			refreshCtx, cancel := o.queryContext(ctx)
			observed, refreshErr := o.syncByType(refreshCtx, w.Type, ref)
			cancel()
			if refreshErr == nil {
				state = observed
				hasObservation = true
			}
		}
	}
	if offline {
		state = ObservedStateServerOffline
	}
	success := err == nil
	now := clock.FormatRFC3339(clock.Now())
	return task.ExecutionResult{OnCompleteTx: func(ctx context.Context, tx *sql.Tx) error {
		if success {
			switch action {
			case task.ActionRemove:
				return o.workloads.DeleteTx(ctx, tx, w.ID)
			case task.ActionDeploy:
				return o.workloads.ApplyDeploySuccessTx(ctx, tx, w.ID, w.ConfigRevision, state, now)
			}
		}
		var syncedAt *string
		if hasObservation {
			syncedAt = &now
		}
		return o.workloads.UpdateObservedStateTx(ctx, tx, w.ID, state, syncedAt)
	}}, err
}

func shouldRefreshAfterFailure(w Workload, err error) bool {
	var actionError *apperr.AppError
	if !errors.As(err, &actionError) || actionError.Code != apperr.CodeValidationError {
		return true
	}
	// Rejected remote models and calendars don't describe the running revision.
	// Only query a published project/unit; local validation needs no SSH.
	if w.DeployedRevision == 0 {
		return false
	}
	details, _ := actionError.Details.(map[string]any)
	switch w.Type {
	case TypeDockerCompose:
		// The local spec decoder and remote Compose checks share a field.
		// Refresh only for checks made on the remote model or deployed project.
		if details["reason"] == "volume_auto_remove_unconfirmed" {
			return true
		}
		if details["field"] == "purge_volumes" && (details["reason"] == "volume_ownership_unconfirmed" || details["reason"] == "volume_instance_guard_unavailable") {
			return true
		}
		if details["field"] == "spec.compose_yaml" {
			switch details["reason"] {
			case "invalid_compose_config", "unsupported_candidate_input", "image_required", "unsafe_bind_source", "conflicting_volume_roles", "container_mounts_unconfirmed", "volume_instance_guard_unavailable":
				return true
			}
		}
	case TypeSystemdTimer:
		return details["reason"] == "invalid_on_calendar"
	}
	return false
}

func (o *Operations) execute(ctx context.Context, e *task.Execution, s executionSnapshot, ref driver.WorkloadRef) (string, error) {
	control := driver.ControlRequest{WorkloadRef: ref, Output: e.Output}
	w := s.Workload
	switch e.Task.Action {
	case task.ActionDeploy:
		return o.deploy(ctx, e, s, ref)
	case task.ActionStart:
		switch w.Type {
		case TypeBinary, TypeSystemdService:
			sd, err := o.requireSystemdDriver()
			if err != nil {
				return "", err
			}
			return sd.Start(ctx, control)
		case TypeDockerCompose:
			cd, err := o.requireComposeDriver()
			if err != nil {
				return "", err
			}
			return cd.Start(ctx, control)
		case TypeSystemdTimer:
			sd, err := o.requireSystemdDriver()
			if err != nil {
				return "", err
			}
			return sd.StartTimer(ctx, control)
		default:
			return "", validationError("type", "unsupported", "unsupported workload type")
		}
	case task.ActionStop:
		switch w.Type {
		case TypeBinary, TypeSystemdService:
			sd, err := o.requireSystemdDriver()
			if err != nil {
				return "", err
			}
			return sd.Stop(ctx, control)
		case TypeDockerCompose:
			cd, err := o.requireComposeDriver()
			if err != nil {
				return "", err
			}
			return cd.Stop(ctx, control)
		case TypeSystemdTimer:
			sd, err := o.requireSystemdDriver()
			if err != nil {
				return "", err
			}
			return sd.StopTimer(ctx, control)
		default:
			return "", validationError("type", "unsupported", "unsupported workload type")
		}
	case task.ActionRestart:
		switch w.Type {
		case TypeBinary, TypeSystemdService:
			sd, err := o.requireSystemdDriver()
			if err != nil {
				return "", err
			}
			return sd.Restart(ctx, control)
		case TypeDockerCompose:
			cd, err := o.requireComposeDriver()
			if err != nil {
				return "", err
			}
			return cd.Restart(ctx, control)
		default:
			return "", validationError("action", "unsupported", "unsupported workload action")
		}
	case task.ActionTrigger:
		if w.Type != TypeSystemdTimer {
			return "", validationError("action", "unsupported", "unsupported workload action")
		}
		sd, err := o.requireSystemdDriver()
		if err != nil {
			return "", err
		}
		return sd.TriggerTimer(ctx, control)
	case task.ActionRemove:
		switch w.Type {
		case TypeBinary, TypeSystemdService:
			sd, err := o.requireSystemdDriver()
			if err != nil {
				return "", err
			}
			return "", sd.Remove(ctx, control)
		case TypeDockerCompose:
			cd, err := o.requireComposeDriver()
			if err != nil {
				return "", err
			}
			return "", cd.Remove(ctx, driver.RemoveComposeRequest{
				ControlRequest: control,
				PurgeVolumes:   s.PurgeVolumes,
				VolumeHistory: func(ctx context.Context, engine driver.ComposeEngine) (driver.ComposeVolumeHistory, error) {
					snapshot, err := o.volumeLedger(w.ID, engine).Snapshot(ctx)
					if err != nil {
						return driver.ComposeVolumeHistory{}, err
					}
					history := driver.ComposeVolumeHistory{Complete: snapshot.Complete, HasManaged: len(snapshot.Managed) != 0 || len(snapshot.Pending) != 0, External: make(map[string]bool)}
					for _, excluded := range snapshot.External {
						// Only a name-wide exclusion applies without a live instance check.
						if excluded.Instance == "" {
							history.External[excluded.ActualName] = true
						}
					}
					return history, nil
				},
			})
		case TypeSystemdTimer:
			sd, err := o.requireSystemdDriver()
			if err != nil {
				return "", err
			}
			return "", sd.RemoveTimer(ctx, control)
		default:
			return "", validationError("type", "unsupported", "unsupported workload type")
		}
	default:
		return "", validationError("action", "unsupported", "unsupported workload action")
	}
}

func (o *Operations) volumeLedger(id string, engine driver.ComposeEngine) *store.ComposeVolumeLedger {
	return store.NewComposeVolumeLedger(o.workloads.db, id, engine.Endpoint, engine.ID)
}

func (o *Operations) deploy(ctx context.Context, e *task.Execution, s executionSnapshot, ref driver.WorkloadRef) (string, error) {
	w := s.Workload
	beforeMutation := func() error {
		_, err := o.workloads.db.ExecContext(ctx, `UPDATE workloads SET remote_touched=1 WHERE id=?`, w.ID)
		return err
	}
	switch w.Type {
	case TypeSystemdService:
		sd, err := o.requireSystemdDriver()
		if err != nil {
			return "", err
		}
		spec, err := DecodeSystemdServiceSpec(w.Spec)
		if err != nil {
			return "", err
		}
		r, err := sd.DeploySystemdService(ctx, driver.DeploySystemdServiceRequest{
			BeforeMutation: beforeMutation,
			WorkloadRef:    ref, TaskID: e.Task.ID, Description: w.Name, DesiredState: w.DesiredState,
			ExecStart: spec.ExecStart, WorkingDir: spec.WorkingDir, RunUser: spec.RunUser,
			RestartPolicy: spec.RestartPolicy, ExtraUnitOptions: spec.ExtraUnitOptions, Env: w.Env, Output: e.Output,
		})
		return r.ObservedState, err
	case TypeBinary:
		sd, err := o.requireSystemdDriver()
		if err != nil {
			return "", err
		}
		spec, err := DecodeBinarySpec(w.Spec)
		if err != nil {
			return "", err
		}
		a := s.Artifact
		f, err := os.Open(filepath.Join(o.cfg.DataDir, a.StoragePath))
		if err != nil {
			return "", err
		}
		defer f.Close()
		files := make([]driver.ConfigFile, 0, len(spec.ConfigFiles))
		for _, cf := range spec.ConfigFiles {
			files = append(files, driver.ConfigFile{Path: cf.Path, Content: cf.Content, Mode: cf.Mode})
		}
		r, err := sd.DeployBinary(ctx, driver.DeployBinaryRequest{
			BeforeMutation: beforeMutation,
			WorkloadRef:    ref, TaskID: e.Task.ID, Description: w.Name, DesiredState: w.DesiredState,
			ArtifactID: a.ID, ArtifactFilename: a.Filename, ArtifactSHA256: a.SHA256, ArtifactContent: f,
			Args: spec.Args, WorkingDir: spec.WorkingDir, RunUser: spec.RunUser, RestartPolicy: spec.RestartPolicy,
			ConfigFiles: files, Env: w.Env, Output: e.Output,
		})
		return r.ObservedState, err
	case TypeDockerCompose:
		cd, err := o.requireComposeDriver()
		if err != nil {
			return "", err
		}
		spec, err := DecodeDockerComposeSpec(w.Spec)
		if err != nil {
			return "", err
		}
		r, err := cd.Deploy(ctx, driver.DeployComposeRequest{
			DeployedRevision: w.DeployedRevision,
			BindEngine: func(engine driver.ComposeEngine) error {
				err := o.volumeLedger(w.ID, engine).BindFresh(ctx)
				if errors.Is(err, store.ErrComposeBindConflict) {
					return apperr.New(http.StatusConflict, apperr.CodeConflict, "deployment ownership changed", nil)
				}
				return err
			},
			PrepareVolumes: func(ctx context.Context, engine driver.ComposeEngine, uses []driver.ComposeVolumeUse) (func(context.Context) error, error) {
				ledger := o.volumeLedger(w.ID, engine)
				intents := make([]store.ComposeVolumeIntent, 0, len(uses))
				for _, use := range uses {
					intents = append(intents, store.ComposeVolumeIntent{LogicalName: use.LogicalName, ActualName: use.ActualName, External: use.External})
				}
				if err := ledger.Prepare(ctx, e.Task.ID, w.ConfigRevision, intents); err != nil {
					return nil, err
				}
				return func(ctx context.Context) error {
					// The name-only client cannot produce managed-instance receipts.
					return ledger.Confirm(ctx, e.Task.ID, nil)
				}, nil
			},
			WorkloadRef:  ref,
			TaskID:       e.Task.ID,
			DesiredState: w.DesiredState,
			ComposeYAML:  spec.ComposeYAML,
			PullBeforeUp: spec.PullBeforeUp,
			Env:          w.Env,
			Output:       e.Output,
		})
		return r.ObservedState, err
	case TypeSystemdTimer:
		sd, err := o.requireSystemdDriver()
		if err != nil {
			return "", err
		}
		spec, err := DecodeSystemdTimerSpec(w.Spec)
		if err != nil {
			return "", err
		}
		onCalendars, err := ResolveTimerSchedules(spec.ScheduleType, spec.Schedule)
		if err != nil {
			return "", err
		}
		r, err := sd.DeploySystemdTimer(ctx, driver.DeploySystemdTimerRequest{
			BeforeMutation: beforeMutation,
			WorkloadRef:    ref,
			TaskID:         e.Task.ID,
			Description:    w.Name,
			DesiredState:   w.DesiredState,
			ExecStart:      spec.ExecStart,
			ScriptContent:  spec.ScriptContent,
			OnCalendars:    onCalendars,
			Persistent:     spec.Persistent,
			WorkingDir:     spec.WorkingDir,
			RunUser:        spec.RunUser,
			Env:            w.Env,
			Output:         e.Output,
		})
		return r.ObservedState, err
	default:
		return "", validationError("type", "unsupported", "unsupported workload type")
	}
}

func (o *Operations) syncByType(ctx context.Context, workloadType string, ref driver.WorkloadRef) (string, error) {
	req := driver.SyncStatusRequest{WorkloadRef: ref}
	switch workloadType {
	case TypeBinary, TypeSystemdService:
		sd, err := o.requireSystemdDriver()
		if err != nil {
			return "", err
		}
		return sd.SyncStatus(ctx, req)
	case TypeDockerCompose:
		cd, err := o.requireComposeDriver()
		if err != nil {
			return "", err
		}
		return cd.SyncStatus(ctx, req)
	case TypeSystemdTimer:
		sd, err := o.requireSystemdDriver()
		if err != nil {
			return "", err
		}
		return sd.SyncTimerStatus(ctx, req)
	default:
		return "", validationError("type", "unsupported", "unsupported workload type")
	}
}

func (o *Operations) readLogsByType(ctx context.Context, workloadType string, req driver.ReadLogsRequest) (string, error) {
	switch workloadType {
	case TypeBinary, TypeSystemdService, TypeSystemdTimer:
		sd, err := o.requireSystemdDriver()
		if err != nil {
			return "", err
		}
		return sd.ReadLogs(ctx, req)
	case TypeDockerCompose:
		cd, err := o.requireComposeDriver()
		if err != nil {
			return "", err
		}
		return cd.ReadLogs(ctx, req)
	default:
		return "", validationError("type", "unsupported", "unsupported workload type")
	}
}

func (o *Operations) queryContext(ctx context.Context) (context.Context, context.CancelFunc) {
	timeoutSec := o.cfg.ProbeTimeoutSec
	if timeoutSec <= 0 {
		timeoutSec = config.DefaultProbeTimeoutSec
	}
	return context.WithTimeout(ctx, time.Duration(timeoutSec)*time.Second)
}

func (o *Operations) Sync(ctx context.Context, id string) (Workload, error) {
	// Capture the task generation before the probe. An older observation must never
	// overwrite a newly admitted action or its terminal state.
	var syncGeneration int64
	err := o.workloads.db.QueryRowContext(ctx, `UPDATE workloads SET sync_generation=sync_generation+1 WHERE id=? RETURNING sync_generation`, id).Scan(&syncGeneration)
	if errors.Is(err, sql.ErrNoRows) {
		return Workload{}, resourceNotFound("workload", id)
	}
	if err != nil {
		return Workload{}, err
	}
	var generation int64
	var active bool
	if err := o.workloads.db.QueryRowContext(ctx, `SELECT COALESCE(MAX(rowid),0),COUNT(*) FILTER (WHERE status IN ('pending','running'))>0 FROM tasks WHERE workload_id=?`, id).Scan(&generation, &active); err != nil {
		return Workload{}, err
	}
	w, err := o.workloads.Get(ctx, id)
	if err != nil || active {
		return w, err
	}
	ref, secrets, offline, err := o.reference(ctx, w)
	if err != nil {
		return w, err
	}
	state := ObservedStateServerOffline
	if !offline {
		probe, cancel := o.queryContext(ctx)
		defer cancel()
		state, err = o.syncByType(probe, w.Type, ref)
		if err != nil {
			return w, redactOperationError(err, secrets)
		}
	}
	now := clock.FormatRFC3339(clock.Now())
	var syncedAt *string
	if !offline {
		syncedAt = &now
	}
	_, err = o.workloads.db.ExecContext(ctx, `UPDATE workloads SET observed_state=?,last_synced_at=COALESCE(?,last_synced_at),updated_at=? WHERE id=? AND sync_generation=? AND ?=(SELECT COALESCE(MAX(rowid),0) FROM tasks WHERE workload_id=?) AND NOT EXISTS(SELECT 1 FROM tasks WHERE workload_id=? AND status IN ('pending','running'))`, state, syncedAt, now, id, syncGeneration, generation, id, id)
	if err != nil {
		return w, err
	}
	return o.workloads.Get(ctx, id)
}

func (o *Operations) Logs(ctx context.Context, id string, lines int) (string, error) {
	w, err := o.workloads.Get(ctx, id)
	if err != nil {
		return "", err
	}
	ref, secrets, _, err := o.reference(ctx, w)
	if err != nil {
		return "", err
	}
	probe, cancel := o.queryContext(ctx)
	defer cancel()
	logs, err := o.readLogsByType(probe, w.Type, driver.ReadLogsRequest{WorkloadRef: ref, Lines: lines})
	// A deploy can be admitted while logs are being read. Include its snapshot too.
	latest, historyErr := o.historicalSecrets(ctx, w)
	if historyErr != nil {
		return "", historyErr
	}
	secrets = append(secrets, latest...)
	if err != nil {
		return "", redactOperationError(err, secrets)
	}
	return task.RedactString(logs, secrets...), nil
}

func redactOperationError(err error, secrets []string) error {
	var app *apperr.AppError
	if !errors.As(err, &app) {
		return errors.New(task.RedactString(err.Error(), secrets...))
	}
	copy := *app
	copy.Message = task.RedactString(app.Message, secrets...)
	if details, ok := app.Details.(map[string]any); ok {
		safe := make(map[string]any, len(details))
		for k, v := range details {
			if text, ok := v.(string); ok {
				v = task.RedactString(text, secrets...)
			}
			safe[k] = v
		}
		copy.Details = safe
	}
	return &copy
}

func (o *Operations) Refresh(ctx context.Context) {
	if ctx == nil {
		ctx = context.Background()
	}
	ws, err := o.workloads.List(ctx, ListFilter{})
	if err != nil || len(ws) == 0 {
		return
	}
	groups := make([][]string, 0)
	groupIndex := make(map[string]int)
	for _, w := range ws {
		idx, ok := groupIndex[w.ServerID]
		if !ok {
			idx = len(groups)
			groupIndex[w.ServerID] = idx
			groups = append(groups, nil)
		}
		groups[idx] = append(groups[idx], w.ID)
	}
	limit := o.cfg.TaskMaxConcurrency
	if limit < 1 {
		limit = 1
	}
	if limit > len(groups) {
		limit = len(groups)
	}
	sem := make(chan struct{}, limit)
	var wg sync.WaitGroup
	for _, ids := range groups {
		select {
		case <-ctx.Done():
			wg.Wait()
			return
		case sem <- struct{}{}:
		}
		if ctx.Err() != nil {
			<-sem
			wg.Wait()
			return
		}
		wg.Add(1)
		serverWorkloads := ids
		go func() {
			defer wg.Done()
			defer func() { <-sem }()
			for _, id := range serverWorkloads {
				if ctx.Err() != nil {
					return
				}
				_, _ = o.Sync(ctx, id)
			}
		}()
	}
	wg.Wait()
}
