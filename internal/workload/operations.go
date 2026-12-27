package workload

import (
	"context"
	"crypto/cipher"
	"crypto/rand"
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
	"github.com/kongshan4219/stackpier/internal/backup"
	"github.com/kongshan4219/stackpier/internal/clock"
	"github.com/kongshan4219/stackpier/internal/config"
	"github.com/kongshan4219/stackpier/internal/remote"
	"github.com/kongshan4219/stackpier/internal/server"
	"github.com/kongshan4219/stackpier/internal/store"
	"github.com/kongshan4219/stackpier/internal/task"
	"github.com/kongshan4219/stackpier/internal/workload/driver"
)

// Operations owns task admission, remote execution and observed state updates.
type Operations struct {
	library        *backup.Library
	restoreActions sync.Map
	deploymentKey  [32]byte
	workloads      *Service
	tasks          *task.Service
	servers        *server.Repository
	systemd        *driver.SystemdDriver
	compose        *driver.DockerComposeDriver
	cfg            config.Config
	history        cipher.AEAD
	// sourceRoot resolves relative data_mappings local sources; empty means the executable directory.
	sourceRoot string
}

func NewOperations(w *Service, t *task.Service, s *server.Repository, sd *driver.SystemdDriver, cd *driver.DockerComposeDriver, c config.Config) *Operations {
	o := &Operations{workloads: w, tasks: t, servers: s, systemd: sd, compose: cd, cfg: c}
	rand.Read(o.deploymentKey[:])
	return o
}

// NewDraftDirectoryCheck uses the same target-specific drivers and probe deadline as live operations.
func NewDraftDirectoryCheck(sd *driver.SystemdDriver, cd *driver.DockerComposeDriver, cfg config.Config) DraftDirectoryCheck {
	return func(ctx context.Context, workloadType string, ref driver.WorkloadRef) error {
		probe, cancel := queryContext(ctx, cfg.ProbeTimeoutSec)
		defer cancel()
		var err error
		switch workloadType {
		case TypeBinary, TypeSystemdService, TypeSystemdTimer:
			if sd == nil {
				return errors.New("systemd driver is not configured")
			}
			err = sd.CheckWorkloadDirAbsent(probe, ref.Target, ref.ManagedRoot, ref.Slug, ref.WorkloadDir)
		case TypeDockerCompose:
			if cd == nil {
				return errors.New("docker compose driver is not configured")
			}
			err = cd.CheckWorkloadDirAbsent(probe, ref.Target, ref.ManagedRoot, ref.Slug, ref.WorkloadDir)
		default:
			return validationError("type", "unsupported", "unsupported workload type")
		}
		if err != nil {
			return redactOperationError(err, []string{cfg.MasterKey, ref.Target.Secret, ref.Target.Passphrase})
		}
		return nil
	}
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

func unsupportedPurge() error {
	return validationError("purge_volumes", "unsupported", "uninstall preserves volumes; use the server's docker-volumes resource")
}

func validateActionForWorkload(w Workload, action string, purge *bool) error {
	if purge != nil {
		if *purge {
			return unsupportedPurge()
		}
		if action != task.ActionRemove {
			return validationError("purge_volumes", "unsupported", "purge_volumes is only accepted for remove")
		}
	}
	switch w.Type {
	case TypeBinary, TypeSystemdService, TypeDockerCompose:
		switch action {
		case task.ActionDeploy, task.ActionStart, task.ActionStop, task.ActionRestart, task.ActionRemove:
		default:
			return validationError("action", "unsupported", "unsupported workload action")
		}
	case TypeSystemdTimer:
		switch action {
		case task.ActionDeploy, task.ActionStart, task.ActionStop, task.ActionTrigger, task.ActionRemove:
		default:
			return validationError("action", "unsupported", "unsupported workload action")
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
			if o.workloads.projects && item.Action == "deploy" {
				if err := flagRestoreReview(ctx, tx, item.ID); err != nil {
					return err
				}
			}
			if item.Action == task.ActionBackup {
				var id, stage string
				if err := tx.QueryRowContext(ctx, "SELECT id,stage FROM backup_attempts WHERE task_id=?", item.ID).Scan(&id, &stage); err != nil {
					return err
				}
				if err := completeAttempt(ctx, tx, id, stage, "interrupted"); err != nil {
					return err
				}
			}
			if item.WorkloadID != nil {
				if _, err := tx.ExecContext(ctx, `UPDATE workloads SET observed_state='unknown' WHERE id=? AND observed_state IN ('deploying','removing')`, *item.WorkloadID); err != nil {
					return err
				}
			}
		}
		if o.workloads.projects {
			return nil
		}
		return recoverInterruptedMappingTasksTx(ctx, tx, items)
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
	if err := remote.RequireRootSSH(o.servers.RemoteTarget(s)); err != nil {
		return driver.WorkloadRef{}, secrets, false, err
	}
	secrets = append(secrets, s.SSHSecret, s.SSHPassphrase)
	ref := driver.WorkloadRef{ManagedRoot: s.ManagedRoot, Slug: w.Slug, Target: o.servers.RemoteTarget(s)}
	if w.Type == TypeDockerCompose {
		var engine driver.ComposeEngine
		var bound, touchedDraft bool
		err := o.workloads.db.QueryRowContext(ctx, `SELECT compose_endpoint,compose_engine_id,remote_touched OR deployed_revision>0,remote_touched=1 AND deployed_revision=0 FROM workloads WHERE id=?`, w.ID).Scan(&engine.Endpoint, &engine.ID, &bound, &touchedDraft)
		if err != nil {
			return driver.WorkloadRef{}, secrets, false, err
		}
		mappingDraft := false
		if !o.workloads.projects && touchedDraft && engine.Endpoint == "" && engine.ID == "" {
			mappingDraft, err = o.hasSyncedMappingEvidence(ctx, w.ID)
			if err != nil {
				return driver.WorkloadRef{}, secrets, false, err
			}
		}
		// A nil identity prevents remote access to a legacy deployment. Offline
		// sync can still report server_offline without contacting that Engine.
		// A draft touched only by data_mappings sync stays unbound: the driver
		// still proves the project and control files absent before binding.
		if !bound || engine.Endpoint != "" && engine.ID != "" || mappingDraft && engine.Endpoint == "" && engine.ID == "" {
			ref.ComposeEngine = &engine
		}
	}
	return ref, secrets, s.Status == server.StatusOffline, nil
}

func (o *Operations) Run(ctx context.Context, e *task.Execution) (task.ExecutionResult, error) {
	if o.workloads.projects {
		if e.Task.Action == task.ActionBackup {
			return o.runBackup(ctx, e)
		}
		return o.runProject(ctx, e)
	}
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
	var postMounts *projectVolumeSample
	var publication composeDeployCompletion
	syncState := &deploySyncState{hasMappings: action == task.ActionDeploy && !w.DataMappings.IsEmpty()}
	if err == nil {
		remoteCtx, cancel := context.WithTimeout(ctx, 5*time.Minute)
		composeChange := w.Type == TypeDockerCompose && (action == task.ActionDeploy || action == task.ActionRemove && !snap.PurgeVolumes)
		if action == task.ActionDeploy || action == task.ActionRemove {
			// Wait for any manual scan/delete (Docker volumes or mapping targets)
			// admitted before this task became visible. Later manual operations
			// see this active task until its terminal commit.
			var unlock func()
			unlock, err = o.servers.AcquireOperation(remoteCtx, w.ServerID)
			if err == nil {
				unlock()
			}
		}
		if err == nil && composeChange && action == task.ActionRemove && w.DeployedRevision > 0 && !offline {
			// Capture the attachments that down could retire. A failed scan is
			// never recorded as empty; it cannot confer deletion authority.
			if prior, scanErr := o.sampleProjectVolumes(remoteCtx, w.ID, ref, ""); scanErr == nil {
				err = prior.record(remoteCtx, o.workloads.db)
			}
		}
		if err == nil {
			if action == task.ActionDeploy {
				state, err = o.deploy(remoteCtx, e, snap, ref, &publication, syncState)
			} else {
				state, err = o.execute(remoteCtx, e, snap, ref)
			}
		}
		if err == nil && composeChange {
			if action == task.ActionDeploy {
				sample, scanErr := o.sampleProjectVolumes(remoteCtx, w.ID, ref, e.Task.ID)
				if scanErr != nil {
					err = scanErr // never publish a revision without its complete container sample
				} else {
					postMounts = &sample
				}
			}
			if err == nil {
				err = o.observeReleasedVolumes(remoteCtx, w, ref, postMounts)
			}
		}
		if err != nil && composeChange && !offline && (publication.prepared || action == task.ActionRemove && shouldRefreshAfterFailure(w, err)) {
			// Retiring containers or down may succeed before a later step fails.
			// Refresh only already enrolled IDs, never publish the failed revision.
			var remaining *projectVolumeSample
			if w.DeployedRevision > 0 {
				if sample, scanErr := o.sampleProjectVolumes(remoteCtx, w.ID, ref, ""); scanErr == nil && sample.record(remoteCtx, o.workloads.db) == nil {
					remaining = &sample
				}
			}
			_ = o.observeReleasedVolumes(remoteCtx, w, ref, remaining)
		}
		cancel()
	}
	if err != nil && action == task.ActionDeploy && syncState.hasMappings && syncState.failureStage == "" {
		switch {
		case syncState.syncCompleted:
			syncState.failureStage = task.SyncFailureStageDeployWorkload
		case syncState.enteredApply:
			syncState.failureStage = task.SyncFailureStageSync
		default:
			syncState.failureStage = task.SyncFailureStagePrepare
		}
	}
	// Keep failure evidence separate: a successful Compose ps describes the
	// candidate's required services, not those of the last committed revision.
	success := err == nil
	composeDeploy := w.Type == TypeDockerCompose && action == task.ActionDeploy
	failureState := ObservedStateUnknown
	var failureSyncedAt *string
	observeFailure := func(ctx context.Context) {
		if ref.Target.ServerID == "" || ctx.Err() != nil {
			return
		}
		probe, cancel := o.queryContext(ctx)
		defer cancel()
		// A probe may change server status during the action or restoration.
		var status string
		if err := o.workloads.db.QueryRowContext(probe, `SELECT status FROM servers WHERE id=?`, w.ServerID).Scan(&status); err != nil {
			return
		}
		if status == server.StatusOffline {
			failureState = ObservedStateServerOffline
			return
		}
		req := driver.SyncStatusRequest{WorkloadRef: ref, RequireComposeFiles: composeDeploy}
		if observed, probeErr := o.syncByType(probe, w.Type, req); probeErr == nil {
			at := clock.FormatRFC3339(clock.Now())
			failureState, failureSyncedAt = observed, &at
		}
	}
	observedAt := clock.FormatRFC3339(clock.Now())
	switch {
	case !success:
		// With a pending publication, only the external finalizer knows when
		// it is safe to read the previous model. A draft has no such model.
		if publication.finish == nil && (!composeDeploy || w.DeployedRevision > 0) && shouldRefreshAfterFailure(w, err) {
			observeFailure(ctx)
		}
	case !composeDeploy && action != task.ActionRemove:
		// The action observed the unit/project itself. Rolling back its SQL
		// receipt does not roll back that observation.
		failureState, failureSyncedAt = state, &observedAt
	}
	result := task.ExecutionResult{OnCompleteTx: func(ctx context.Context, tx *sql.Tx) error {
		if action == task.ActionDeploy {
			// A prepare failure leaves every target not_started; Stage 2 rows already exist.
			if err := recordPrepareFailureResultsTx(ctx, tx, e.Task.ID, syncState.entries); err != nil {
				return err
			}
		}
		if success {
			switch action {
			case task.ActionRemove:
				if w.Type == TypeDockerCompose && ref.ComposeEngine != nil && ref.ComposeEngine.ID != "" && w.DeployedRevision > 0 {
					// down was verified. End this project's current references before
					// removing the workload, retaining the server-scoped history.
					if err := store.RecordVolumeMountsTx(ctx, tx, projectVolumeScope(w.ID, ref), nil, volumeTimestamp()); err != nil {
						return err
					}
				}
				return o.workloads.DeleteTx(ctx, tx, w.ID)
			case task.ActionDeploy:
				if err := o.workloads.ApplyDeploySuccessTx(ctx, tx, w.ID, w.ConfigRevision, state, observedAt); err != nil {
					return err
				}
				if w.Type == TypeBinary {
					if err := setBinaryDeployedConfigPathsTx(ctx, tx, w.ID, w.Spec); err != nil {
						return err
					}
				}
				if w.Type == TypeDockerCompose {
					if err := replacePublishedVolumeBindings(ctx, tx, w.ID, *ref.ComposeEngine, w.ConfigRevision, publication.bindings); err != nil {
						return err
					}
					return postMounts.publish(ctx, tx, e.Task.ID)
				}
				return nil
			default: // successful control action
				return o.workloads.UpdateObservedStateTx(ctx, tx, w.ID, state, &observedAt)
			}
		}
		return o.workloads.UpdateObservedStateTx(ctx, tx, w.ID, failureState, failureSyncedAt)
	}}
	if publication.finish != nil {
		result.FinalizeExternal = func(ctx context.Context, committed bool) error {
			if err := publication.finish(ctx, committed); err != nil || committed {
				return err
			}
			// Restore and probe once, while the task still owns the claim. SQL
			// retries below only consume this result; they never repeat SSH.
			observeFailure(ctx)
			return nil
		}
	}
	var transition string
	switch action {
	case task.ActionDeploy:
		transition = ObservedStateDeploying
	case task.ActionRemove:
		transition = ObservedStateRemoving
	default:
		return result, err
	}
	if action == task.ActionDeploy {
		result.SyncFailureStage = syncState.failureStage
		if syncState.hasMappings {
			result.FallbackSyncFailureStage = task.SyncFailureStageDeployWorkload
		}
	}
	result.OnCompletionFailureTx = func(ctx context.Context, tx *sql.Tx) error {
		if action == task.ActionDeploy {
			if err := recordPrepareFailureResultsTx(ctx, tx, e.Task.ID, syncState.entries); err != nil {
				return err
			}
		}
		// Release only this transition. Advance the sync time only with its
		// observation, never with a rejected Compose candidate's timestamp.
		_, err := tx.ExecContext(ctx, `UPDATE workloads SET observed_state=?,last_synced_at=COALESCE(?,last_synced_at),updated_at=? WHERE id=? AND observed_state=?`, failureState, failureSyncedAt, clock.FormatRFC3339(clock.Now()), w.ID, transition)
		return err
	}
	return result, err
}

func shouldRefreshAfterFailure(w Workload, err error) bool {
	var publicationErr *driver.UnconfirmedPublicationError
	if errors.As(err, &publicationErr) {
		return false // Lost acknowledgement: the files may already be v2.
	}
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
		if details["field"] == "workload_dir" && (details["reason"] == "directory_referenced" || details["reason"] == "directory_references_unconfirmed") {
			return true
		}
		if details["field"] == "spec.compose_yaml" {
			switch details["reason"] {
			case "invalid_compose_config", "unsupported_candidate_input", "image_required", "unsafe_bind_source", "conflicting_volume_roles", "container_mounts_unconfirmed":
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
	if w.Type == TypeDockerCompose && (e.Task.Action == task.ActionStart || e.Task.Action == task.ActionRestart) {
		mounts, err := o.controlVolumeMounts(ctx, Workload(w), ref)
		if err != nil {
			return "", err
		}
		control.DeployedAnonymousMounts = mounts
	}
	switch e.Task.Action {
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
		// Tasks admitted by an older server can still carry a purge request.
		if s.PurgeVolumes {
			return "", unsupportedPurge()
		}
		if w.Type != TypeDockerCompose && w.DeployedRevision == 0 {
			touched, err := o.loadWorkloadRemoteTouched(ctx, w.ID)
			if err != nil {
				return "", err
			}
			if !touched {
				// Validate the stored namespace locally. A pristine draft owns no remote resources.
				_, err := driver.ValidateNamespace(ref.ManagedRoot, w.Slug, "", ref.WorkloadDir)
				return "", err
			}
		}
		protected, err := o.loadProtectedMappingTargets(ctx, w.ServerID, WorkloadDir(ref.ManagedRoot, w.Slug))
		if err != nil {
			return "", err
		}
		control.ProtectedTargets = protected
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
			req := driver.RemoveComposeRequest{ControlRequest: control}
			if w.DeployedRevision == 0 && ref.ComposeEngine != nil && ref.ComposeEngine.ID == "" {
				touched, err := o.loadWorkloadRemoteTouched(ctx, w.ID)
				if err != nil {
					return "", err
				}
				if touched {
					if req.MappingDraft, err = o.hasSyncedMappingEvidence(ctx, w.ID); err != nil {
						return "", err
					}
				}
			}
			if engine := ref.ComposeEngine; engine != nil && engine.ID != "" {
				// Only observed names, never deployment declarations or names from another Engine.
				rows, err := o.workloads.db.QueryContext(ctx, `SELECT name FROM docker_volumes WHERE server_id=? AND endpoint=? AND engine_id=?`, w.ServerID, engine.Endpoint, engine.ID)
				if err != nil {
					return "", err
				}
				defer rows.Close()
				for rows.Next() {
					var name string
					if err := rows.Scan(&name); err != nil {
						return "", err
					}
					req.ObservedVolumes = append(req.ObservedVolumes, name)
				}
				if err := rows.Err(); err != nil {
					return "", err
				}
			}
			return "", cd.Remove(ctx, req)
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

func setBinaryDeployedConfigPathsTx(ctx context.Context, tx *sql.Tx, workloadID string, specJSON json.RawMessage) error {
	spec, err := DecodeBinarySpec(specJSON)
	if err != nil {
		return err
	}
	paths := make([]string, 0, len(spec.ConfigFiles))
	for _, cf := range spec.ConfigFiles {
		paths = append(paths, cf.Path)
	}
	raw, err := json.Marshal(paths)
	if err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, `UPDATE workloads SET deployed_config_paths_json=? WHERE id=?`, string(raw), workloadID)
	return err
}

func (o *Operations) recordBinaryMutationConfigPaths(ctx context.Context, workloadID string, configFiles []ConfigFile) error {
	tx, err := o.workloads.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() {
		_ = tx.Rollback()
	}()
	var (
		deployedRev   int
		remoteTouched int
		existingRaw   sql.NullString
	)
	if err := tx.QueryRowContext(ctx, `SELECT deployed_revision, remote_touched, deployed_config_paths_json FROM workloads WHERE id=?`, workloadID).Scan(&deployedRev, &remoteTouched, &existingRaw); err != nil {
		return err
	}
	// Preserve unknown deployed config state (NULL on already-deployed or remotely-touched
	// workloads) until a deploy completes cleanly; otherwise union previously recorded and
	// attempted paths.
	if (deployedRev > 0 || remoteTouched != 0) && !existingRaw.Valid {
		if _, err := tx.ExecContext(ctx, `UPDATE workloads SET remote_touched=1 WHERE id=?`, workloadID); err != nil {
			return err
		}
		return tx.Commit()
	}
	merged := make([]string, 0, len(configFiles))
	seen := make(map[string]struct{}, len(configFiles))
	if existingRaw.Valid {
		var prev []string
		if err := json.Unmarshal([]byte(existingRaw.String), &prev); err != nil || prev == nil {
			if _, err := tx.ExecContext(ctx, `UPDATE workloads SET remote_touched=1 WHERE id=?`, workloadID); err != nil {
				return err
			}
			return tx.Commit()
		}
		for _, p := range prev {
			if _, ok := seen[p]; !ok {
				seen[p] = struct{}{}
				merged = append(merged, p)
			}
		}
	}
	for _, cf := range configFiles {
		if _, ok := seen[cf.Path]; !ok {
			seen[cf.Path] = struct{}{}
			merged = append(merged, cf.Path)
		}
	}
	raw, err := json.Marshal(merged)
	if err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `UPDATE workloads SET remote_touched=1, deployed_config_paths_json=? WHERE id=?`, string(raw), workloadID); err != nil {
		return err
	}
	return tx.Commit()
}

func (o *Operations) volumeLedger(id string, engine driver.ComposeEngine) *store.ComposeVolumeLedger {
	return store.NewComposeVolumeLedger(o.workloads.db, id, engine.Endpoint, engine.ID)
}

type composeDeployCompletion struct {
	prepared bool // set after validation and journaling, before the first project mutation
	bindings []driver.ComposeVolumeBinding
	finish   func(context.Context, bool) error
}

func (o *Operations) deploy(ctx context.Context, e *task.Execution, s executionSnapshot, ref driver.WorkloadRef, publication *composeDeployCompletion, syncState *deploySyncState) (string, error) {
	w := s.Workload
	if err := o.syncDeployMappings(ctx, e, Workload(w), ref, syncState); err != nil {
		return "", err
	}
	mappingDraft := false
	if w.Type == TypeDockerCompose && w.DeployedRevision == 0 {
		touched, err := o.loadWorkloadRemoteTouched(ctx, w.ID)
		if err != nil {
			return "", err
		}
		if touched {
			if mappingDraft, err = o.hasSyncedMappingEvidence(ctx, w.ID); err != nil {
				return "", err
			}
		}
	}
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
		binaryBeforeMutation := func() error {
			return o.recordBinaryMutationConfigPaths(ctx, w.ID, spec.ConfigFiles)
		}
		r, err := sd.DeployBinary(ctx, driver.DeployBinaryRequest{
			BeforeMutation: binaryBeforeMutation,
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
		if w.DeployedRevision > 0 && ref.ComposeEngine != nil {
			ref.ComposeDeployTaskIDs, err = store.VolumeDeploySources(ctx, o.workloads.db, w.ID, ref.ComposeEngine.Endpoint, ref.ComposeEngine.ID)
			if err != nil {
				return "", err
			}
			ref.ComposeVolumeContainerIDs, err = store.VolumeContainerIDs(ctx, o.workloads.db, w.ID, ref.ComposeEngine.Endpoint, ref.ComposeEngine.ID)
			if err != nil {
				return "", err
			}
		}
		r, err := cd.Deploy(ctx, driver.DeployComposeRequest{
			DeployedRevision:        w.DeployedRevision,
			DataMappingsSynced:      mappingDraft,
			PublishedVolumeBindings: func(b []driver.ComposeVolumeBinding) { publication.bindings = b },
			OnPublication:           func(f func(context.Context, bool) error) { publication.finish = f },
			PreviousVolumeBindings: func(ctx context.Context, engine driver.ComposeEngine, revision int) ([]driver.ComposeVolumeBinding, error) {
				return o.publishedVolumeBindings(ctx, w.ID, engine, revision)
			},
			BindEngine: func(engine driver.ComposeEngine) error {
				ledger := o.volumeLedger(w.ID, engine)
				bind := ledger.BindFresh
				if mappingDraft {
					bind = ledger.BindAfterMappingSync
				}
				err := bind(ctx)
				if errors.Is(err, store.ErrComposeBindConflict) {
					return apperr.New(http.StatusConflict, apperr.CodeConflict, "deployment ownership changed", nil)
				}
				return err
			},
			PrepareVolumes: func(ctx context.Context, engine driver.ComposeEngine, uses []driver.ComposeVolumeUse) (func(context.Context) error, error) {
				unlock, err := o.servers.AcquireOperation(ctx, w.ServerID)
				if err != nil {
					return nil, err
				}
				defer unlock()
				// The driver invokes Prepare only after validating the candidate.
				// Never make an SSH inventory request for locally invalid input.
				if w.DeployedRevision > 0 {
					if prior, scanErr := o.sampleProjectVolumes(ctx, w.ID, ref, ""); scanErr == nil {
						if err := prior.record(ctx, o.workloads.db); err != nil {
							return nil, err
						}
					}
				}
				ledger := o.volumeLedger(w.ID, engine)
				intents := make([]store.ComposeVolumeIntent, 0, len(uses))
				for _, use := range uses {
					intents = append(intents, store.ComposeVolumeIntent{LogicalName: use.LogicalName, ActualName: use.ActualName, External: use.External})
				}
				if err := ledger.Prepare(ctx, e.Task.ID, w.ConfigRevision, intents); err != nil {
					return nil, err
				}
				publication.prepared = true
				return func(ctx context.Context) error {
					return ledger.ConfirmByName(ctx, e.Task.ID)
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

func (o *Operations) syncByType(ctx context.Context, workloadType string, req driver.SyncStatusRequest) (string, error) {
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
	return queryContext(ctx, o.cfg.ProbeTimeoutSec)
}

func queryContext(ctx context.Context, timeoutSec int) (context.Context, context.CancelFunc) {
	if timeoutSec <= 0 {
		timeoutSec = config.DefaultProbeTimeoutSec
	}
	return context.WithTimeout(ctx, time.Duration(timeoutSec)*time.Second)
}

func (o *Operations) Sync(ctx context.Context, id string) (Workload, error) {
	if o.workloads.projects {
		current, err := o.workloads.Get(ctx, id)
		if err != nil {
			return Workload{}, err
		}
		release, err := o.servers.Observe(ctx, current.ServerID)
		if err != nil {
			return Workload{}, err
		}
		defer release()
	}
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
	if o.workloads.projects && (w.Touched == 0 || w.Runtime.Removed) {
		return w, nil
	}
	ref, secrets, offline, err := o.reference(ctx, w)
	if err != nil {
		return w, err
	}
	state := ObservedStateServerOffline
	var services any
	if !offline {
		probe, cancel := o.queryContext(ctx)
		defer cancel()
		if o.workloads.projects {
			var site driver.Site
			site, err = o.projectDriver(w.Type).Project(probe, ref, driver.ProjectCommand{Op: "inspect", Identity: identity(w), Compose: composeCommand(w)})
			if err == nil && site.Compose != nil {
				w.Runtime.Services = site.Compose.Services
				b, _ := json.Marshal(site.Compose.Services)
				services = string(b)
			}
			state = site.Unit
			if err == nil && confirmPublication(&w, site) {
				return o.acceptReceipt(ctx, w, ref, site, syncGeneration)
			}
		} else {
			state, err = o.syncByType(probe, w.Type, driver.SyncStatusRequest{WorkloadRef: ref})
		}
		if err != nil {
			return w, redactOperationError(err, secrets)
		}
	}
	now := clock.FormatRFC3339(clock.Now())
	var syncedAt *string
	if !offline {
		syncedAt = &now
	}
	updates := "observed_state=?,last_synced_at=COALESCE(?,last_synced_at),updated_at=?"
	args := []any{state, syncedAt, now}
	if o.workloads.projects && w.Type == TypeDockerCompose {
		updates += ",runtime_json=json_set(runtime_json,'$.Services',json(?))"
		args = append(args, services)
	}
	_, err = o.workloads.db.ExecContext(ctx, `UPDATE workloads SET `+updates+` WHERE id=? AND sync_generation=? AND ?=(SELECT COALESCE(MAX(rowid),0) FROM tasks WHERE workload_id=?) AND NOT EXISTS(SELECT 1 FROM tasks WHERE workload_id=? AND status IN ('pending','running'))`, append(args, id, syncGeneration, generation, id, id)...)
	if err != nil {
		return w, err
	}
	return o.workloads.Get(ctx, id)
}

func (o *Operations) Logs(ctx context.Context, id string, lines int) (string, error) {
	return o.ProjectLogs(ctx, id, lines, "")
}
func (o *Operations) ProjectLogs(ctx context.Context, id string, lines int, service string) (string, error) {
	w, err := o.workloads.Get(ctx, id)
	if err != nil {
		return "", err
	}
	if o.workloads.projects {
		release, err := o.servers.Observe(ctx, w.ServerID)
		if err != nil {
			return "", err
		}
		defer release()
	}
	ref, secrets, _, err := o.reference(ctx, w)
	if err != nil {
		return "", err
	}
	probe, cancel := o.queryContext(ctx)
	defer cancel()
	var logs string
	if service != "" && (!o.workloads.projects || w.Type != TypeDockerCompose || !driver.ProjectServiceName.MatchString(service)) {
		return "", validationError("service", "invalid_service", "请选择本项目内的服务")
	}
	if o.workloads.projects {
		c := composeCommand(w)
		if c != nil {
			c.Filter = service
		}
		site, e := o.projectDriver(w.Type).Project(probe, ref, driver.ProjectCommand{Op: "logs", Identity: identity(w), Lines: lines, Compose: c})
		logs, err = site.Logs, e
		if e == nil && w.Type != TypeDockerCompose && (!w.Runtime.knownUnit(site) || site.UnitSHA == "") {
			return "", projectConflict("unit_identity")
		}
	} else {
		logs, err = o.readLogsByType(probe, w.Type, driver.ReadLogsRequest{WorkloadRef: ref, Lines: lines})
	}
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
	copy.Details = redactOperationDetails(app.Details, secrets)
	return &copy
}

func redactOperationDetails(value any, secrets []string) any {
	switch v := value.(type) {
	case string:
		return task.RedactString(v, secrets...)
	case []string:
		safe := make([]string, len(v))
		for i, s := range v {
			safe[i] = task.RedactString(s, secrets...)
		}
		return safe
	case []any:
		safe := make([]any, len(v))
		for i, item := range v {
			safe[i] = redactOperationDetails(item, secrets)
		}
		return safe
	case map[string]any:
		safe := make(map[string]any, len(v))
		for k, item := range v {
			safe[k] = redactOperationDetails(item, secrets)
		}
		return safe
	default:
		return value
	}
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
