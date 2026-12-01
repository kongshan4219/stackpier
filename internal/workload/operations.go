package workload

import (
	"context"
	"crypto/cipher"
	"database/sql"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"time"

	"github.com/kongshan4219/stackpier/internal/apperr"
	"github.com/kongshan4219/stackpier/internal/artifact"
	"github.com/kongshan4219/stackpier/internal/clock"
	"github.com/kongshan4219/stackpier/internal/config"
	"github.com/kongshan4219/stackpier/internal/server"
	"github.com/kongshan4219/stackpier/internal/task"
	"github.com/kongshan4219/stackpier/internal/workload/driver"
)

// Operations owns task admission, remote execution and observed state updates.
type Operations struct {
	workloads *Service
	tasks     *task.Service
	servers   *server.Repository
	driver    *driver.SystemdDriver
	cfg       config.Config
	history   cipher.AEAD
}

func NewOperations(w *Service, t *task.Service, s *server.Repository, d *driver.SystemdDriver, c config.Config) *Operations {
	return &Operations{workloads: w, tasks: t, servers: s, driver: d, cfg: c}
}

type snapshotWorkload Workload // Persist only one copy of the configuration, without HTTP aliases.
type executionSnapshot struct {
	Workload snapshotWorkload
	Artifact artifact.Artifact
}

func (o *Operations) Enqueue(ctx context.Context, id, action string, purge *bool) (task.Task, error) {
	return o.tasks.Enqueue(ctx, task.EnqueueRequest{WorkloadID: id, Action: action, PrepareTx: func(ctx context.Context, tx *sql.Tx) (task.PreparedExecution, error) {
		var p task.PreparedExecution
		w, _, err := o.workloads.GetByIDTx(ctx, tx, id)
		if err != nil {
			return p, err
		}
		if w.Type != TypeBinary && w.Type != TypeSystemdService || action == task.ActionTrigger {
			return p, validationError("action", "unsupported", "unsupported workload action")
		}
		if purge != nil && (action != task.ActionRemove || *purge) {
			return p, validationError("purge_volumes", "unsupported", "volume removal is only supported for compose workloads")
		}
		if w.DeployedRevision == 0 && (action == task.ActionStart || action == task.ActionStop || action == task.ActionRestart) {
			return p, validationError("action", "not_deployed", "workload has not been deployed")
		}
		snap := executionSnapshot{Workload: snapshotWorkload(w)}
		payload := map[string]any{"workload_name": w.Name, "workload_slug": w.Slug, "config_revision": w.ConfigRevision}
		if purge != nil {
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
	return driver.WorkloadRef{ManagedRoot: s.ManagedRoot, Slug: w.Slug, Target: o.servers.RemoteTarget(s)}, secrets, s.Status == server.StatusOffline, nil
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
	// Deploy and control already read systemctl show after their last remote mutation.
	// Refresh on failure as well, but preserve the original action error and revision.
	var actionError *apperr.AppError
	invalidInput := errors.As(err, &actionError) && actionError.Code == apperr.CodeValidationError
	if err != nil {
		state = ObservedStateUnknown
	}
	if err != nil && !invalidInput && ref.Target.ServerID != "" && !offline && ctx.Err() == nil {
		refreshCtx, cancel := o.queryContext(ctx)
		observed, refreshErr := o.driver.SyncStatus(refreshCtx, driver.SyncStatusRequest{WorkloadRef: ref})
		cancel()
		if refreshErr == nil {
			state = observed
		} else {
			state = ObservedStateUnknown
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
		return o.workloads.UpdateObservedStateTx(ctx, tx, w.ID, state, &now)
	}}, err
}

func (o *Operations) execute(ctx context.Context, e *task.Execution, s executionSnapshot, ref driver.WorkloadRef) (string, error) {
	control := driver.ControlRequest{WorkloadRef: ref, Output: e.Output}
	switch e.Task.Action {
	case task.ActionStart:
		return o.driver.Start(ctx, control)
	case task.ActionStop:
		return o.driver.Stop(ctx, control)
	case task.ActionRestart:
		return o.driver.Restart(ctx, control)
	case task.ActionRemove:
		return "", o.driver.Remove(ctx, control)
	case task.ActionDeploy:
		return o.deploy(ctx, e, s, ref)
	default:
		return "", errors.New("unsupported task action")
	}
}

func (o *Operations) deploy(ctx context.Context, e *task.Execution, s executionSnapshot, ref driver.WorkloadRef) (string, error) {
	w := s.Workload
	beforeMutation := func() error {
		_, err := o.workloads.db.ExecContext(ctx, `UPDATE workloads SET remote_touched=1 WHERE id=?`, w.ID)
		return err
	}
	if w.Type == TypeSystemdService {
		spec, err := DecodeSystemdServiceSpec(w.Spec)
		if err != nil {
			return "", err
		}
		r, err := o.driver.DeploySystemdService(ctx, driver.DeploySystemdServiceRequest{
			BeforeMutation: beforeMutation,
			WorkloadRef:    ref, TaskID: e.Task.ID, Description: w.Name, DesiredState: w.DesiredState,
			ExecStart: spec.ExecStart, WorkingDir: spec.WorkingDir, RunUser: spec.RunUser,
			RestartPolicy: spec.RestartPolicy, ExtraUnitOptions: spec.ExtraUnitOptions, Env: w.Env, Output: e.Output,
		})
		return r.ObservedState, err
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
	r, err := o.driver.DeployBinary(ctx, driver.DeployBinaryRequest{
		BeforeMutation: beforeMutation,
		WorkloadRef:    ref, TaskID: e.Task.ID, Description: w.Name, DesiredState: w.DesiredState,
		ArtifactID: a.ID, ArtifactFilename: a.Filename, ArtifactSHA256: a.SHA256, ArtifactContent: f,
		Args: spec.Args, WorkingDir: spec.WorkingDir, RunUser: spec.RunUser, RestartPolicy: spec.RestartPolicy,
		ConfigFiles: files, Env: w.Env, Output: e.Output,
	})
	return r.ObservedState, err
}

func (o *Operations) queryContext(ctx context.Context) (context.Context, context.CancelFunc) {
	return context.WithTimeout(ctx, time.Duration(o.cfg.ProbeTimeoutSec)*time.Second)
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
		state, err = o.driver.SyncStatus(probe, driver.SyncStatusRequest{WorkloadRef: ref})
		if err != nil {
			return w, redactOperationError(err, secrets)
		}
	}
	now := clock.FormatRFC3339(clock.Now())
	_, err = o.workloads.db.ExecContext(ctx, `UPDATE workloads SET observed_state=?,last_synced_at=?,updated_at=? WHERE id=? AND sync_generation=? AND ?=(SELECT COALESCE(MAX(rowid),0) FROM tasks WHERE workload_id=?) AND NOT EXISTS(SELECT 1 FROM tasks WHERE workload_id=? AND status IN ('pending','running'))`, state, now, now, id, syncGeneration, generation, id, id)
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
	logs, err := o.driver.ReadLogs(probe, driver.ReadLogsRequest{WorkloadRef: ref, Lines: lines})
	// A deploy can be admitted while journalctl is reading. Include its snapshot too.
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
	ws, err := o.workloads.List(ctx, ListFilter{})
	if err != nil {
		return
	}
	for _, w := range ws {
		if ctx.Err() != nil {
			return
		}
		_, _ = o.Sync(ctx, w.ID)
	}
}
