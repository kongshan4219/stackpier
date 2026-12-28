package workload

import (
	"context"
	"crypto/cipher"
	"crypto/rand"
	"database/sql"
	"encoding/json"
	"errors"
	"net/http"
	"sync"
	"time"

	"github.com/kongshan4219/stackpier/internal/apperr"
	"github.com/kongshan4219/stackpier/internal/backup"
	"github.com/kongshan4219/stackpier/internal/clock"
	"github.com/kongshan4219/stackpier/internal/config"
	"github.com/kongshan4219/stackpier/internal/remote"
	"github.com/kongshan4219/stackpier/internal/server"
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
	// Historical behavior is opt-in only, wired by NewM5FixtureOperations or EnableM5Fixture.
	m5Sync            func(context.Context, string, driver.SyncStatusRequest) (string, error)
	m5Logs            func(context.Context, string, driver.ReadLogsRequest) (string, error)
	m5MappingEvidence func(context.Context, string) (bool, error)
	m5Recover         func(context.Context, *sql.Tx, []task.Task) error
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
		if o.m5Recover != nil {
			return o.m5Recover(ctx, tx, items)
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
		if o.m5MappingEvidence != nil && touchedDraft && engine.Endpoint == "" && engine.ID == "" {
			mappingDraft, err = o.m5MappingEvidence(ctx, w.ID)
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
	if e.Task.Action == task.ActionBackup {
		return o.runBackup(ctx, e)
	}
	return o.runProject(ctx, e)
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
			if o.m5Sync == nil {
				return w, errors.New("historical fixture not configured")
			}
			state, err = o.m5Sync(probe, w.Type, driver.SyncStatusRequest{WorkloadRef: ref})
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
		if o.m5Logs == nil {
			return "", errors.New("historical fixture not configured")
		}
		logs, err = o.m5Logs(probe, w.Type, driver.ReadLogsRequest{WorkloadRef: ref, Lines: lines})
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
