package workload

import (
	"context"
	"database/sql"
	"errors"
	"net/http"
	"time"

	"github.com/kongshan4219/stackpier/internal/apperr"
	"github.com/kongshan4219/stackpier/internal/clock"
	"github.com/kongshan4219/stackpier/internal/server"
	"github.com/kongshan4219/stackpier/internal/store"
	"github.com/kongshan4219/stackpier/internal/workload/driver"
)

// Use a fixed precision time so persisted observations sort chronologically.
func volumeTimestamp() string { return clock.Now().Format("2006-01-02T15:04:05.000000000Z07:00") }

type projectVolumeSample struct {
	project      store.VolumeProject
	containerIDs []string // enrollment evidence only on deploy completion
	mounts       []store.VolumeMount
	at           string
}

func projectVolumeScope(workloadID string, ref driver.WorkloadRef) store.VolumeProject {
	return store.VolumeProject{WorkloadID: workloadID, ServerID: ref.Target.ServerID, Endpoint: ref.ComposeEngine.Endpoint, EngineID: ref.ComposeEngine.ID}
}

func (s projectVolumeSample) record(ctx context.Context, db *sql.DB) error {
	return store.RecordVolumeMounts(ctx, db, s.project, s.mounts, s.at)
}

func (s projectVolumeSample) publish(ctx context.Context, tx *sql.Tx, taskID string) error {
	return store.RecordDeployedVolumeSampleTx(ctx, tx, s.project, taskID, s.containerIDs, s.mounts, s.at)
}

func (o *Operations) sampleProjectVolumes(ctx context.Context, workloadID string, ref driver.WorkloadRef, liveDeployID string) (projectVolumeSample, error) {
	var s projectVolumeSample
	cd, err := o.requireComposeDriver()
	if err != nil {
		return s, err
	}
	if ref.ComposeEngine == nil {
		return s, errors.New("missing Compose Engine binding")
	}
	s.project = projectVolumeScope(workloadID, ref)
	s.at = volumeTimestamp()
	var mounts []driver.VolumeMount
	if liveDeployID != "" {
		sources, err := store.VolumeDeploySources(ctx, o.workloads.db, workloadID, s.project.Endpoint, s.project.EngineID)
		if err != nil {
			return s, err
		}
		ref.ComposeDeployTaskIDs = append(sources, liveDeployID)
		ref.ComposeVolumeContainerIDs, err = store.VolumeContainerIDs(ctx, o.workloads.db, workloadID, s.project.Endpoint, s.project.EngineID)
		if err != nil {
			return s, err
		}
		observed, err := cd.DeployedProjectVolumes(ctx, ref, liveDeployID)
		if err != nil {
			return s, err
		}
		s.containerIDs, mounts = observed.ContainerIDs, observed.Mounts
	} else {
		ref.ComposeVolumeContainerIDs, err = store.VolumeContainerIDs(ctx, o.workloads.db, workloadID, s.project.Endpoint, s.project.EngineID)
		if err != nil {
			return s, err
		}
		mounts, err = cd.ProjectVolumeMounts(ctx, ref)
		if err != nil {
			return s, err
		}
	}
	s.mounts = make([]store.VolumeMount, 0, len(mounts))
	for _, m := range mounts {
		s.mounts = append(s.mounts, store.VolumeMount{Name: m.Name, ContainerID: m.ContainerID, Destination: m.Destination, ReadOnly: m.ReadOnly})
	}
	return s, nil
}

// Removing a project's last container ends that project's use, not necessarily
// use on the Engine. Recheck its previously observed names, never infer unused
// from an empty project snapshot. Keep remote failures as explicit unknowns.
func (o *Operations) observeReleasedVolumes(ctx context.Context, w Workload, ref driver.WorkloadRef, current *projectVolumeSample) error {
	engine := ref.ComposeEngine
	if engine == nil || engine.ID == "" || w.DeployedRevision == 0 {
		return nil
	}
	probe, cancel := o.queryContext(ctx)
	defer cancel()
	// Cancelling SSH cannot undo an earlier container removal. Keep a bounded
	// local window to record unknown even if the mutation used its full budget.
	until, _ := probe.Deadline()
	if now := time.Now(); until.Before(now) {
		until = now
	}
	local, done := context.WithDeadline(context.WithoutCancel(ctx), until.Add(3*time.Second))
	defer done()
	rows, err := o.workloads.db.QueryContext(local, `SELECT DISTINCT v.id,v.name FROM docker_volumes v JOIN docker_volume_mounts m ON m.volume_id=v.id WHERE m.workload_id=? AND v.server_id=? AND v.endpoint=? AND v.engine_id=? AND v.state IN ('in_use','unknown')`, w.ID, w.ServerID, engine.Endpoint, engine.ID)
	if err != nil {
		return err
	}
	type prior struct{ id, name string }
	var previous []prior
	for rows.Next() {
		var p prior
		if err := rows.Scan(&p.id, &p.name); err != nil {
			rows.Close()
			return err
		}
		previous = append(previous, p)
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return err
	}
	present := map[string]bool{}
	if current != nil {
		for _, m := range current.mounts {
			present[m.Name] = true
		}
	}
	for _, p := range previous {
		if present[p.name] {
			continue
		}
		at := volumeTimestamp()
		state := store.VolumeStateUnknown
		if probe.Err() == nil {
			if checked, probeErr := o.compose.VolumeState(probe, ref, p.name); probeErr == nil {
				state = checked
			}
		}
		if err := store.SetVolumeState(local, o.workloads.db, w.ServerID, p.id, state, at); err != nil {
			return err
		}
	}
	return nil
}

func (o *Operations) ListDockerVolumes(ctx context.Context, serverID string) ([]store.DockerVolume, error) {
	s, err := o.servers.GetByID(ctx, serverID)
	if err != nil {
		return nil, err
	}
	v, err := store.ListDockerVolumes(ctx, o.workloads.db, serverID)
	if err != nil {
		return nil, err
	}
	if v == nil {
		v = []store.DockerVolume{}
	}
	if s.Status == server.StatusOffline {
		for i := range v {
			v[i].State = "unknown"
		}
	}
	return v, nil
}

func (o *Operations) projectVolumeRefs(ctx context.Context, s server.Server) (map[string]driver.WorkloadRef, error) {
	rows, err := o.workloads.db.QueryContext(ctx, `SELECT id,slug,compose_endpoint,compose_engine_id FROM workloads WHERE server_id=? AND type='docker_compose' AND deployed_revision>0 AND compose_endpoint<>'' AND compose_engine_id<>''`, s.ID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	refs := map[string]driver.WorkloadRef{}
	for rows.Next() {
		var id, slug string
		var engine driver.ComposeEngine
		if err := rows.Scan(&id, &slug, &engine.Endpoint, &engine.ID); err != nil {
			return nil, err
		}
		refs[id] = driver.WorkloadRef{Target: o.servers.RemoteTarget(s), ManagedRoot: s.ManagedRoot, Slug: slug, ComposeEngine: &engine}
	}
	return refs, rows.Err()
}

// A running task covers the interval between its remote mutation and its
// terminal SQLite transaction, when its new sources are not yet visible.
func (o *Operations) requireIdleVolumeWriters(ctx context.Context, serverID string) error {
	var active bool
	if err := o.workloads.db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM tasks t JOIN workloads w ON w.id=t.workload_id WHERE w.server_id=? AND w.type='docker_compose' AND t.status IN ('pending','running') AND t.action IN ('deploy','remove'))`, serverID).Scan(&active); err != nil {
		return err
	}
	if active {
		return apperr.New(http.StatusConflict, apperr.CodeConflict, "a Docker workload is changing; refresh after it completes", map[string]any{"reason": "workload_busy"})
	}
	return nil
}

func volumeOffline() error {
	return apperr.New(http.StatusConflict, apperr.CodeConflict, "cannot verify Docker volume references while the server is offline", map[string]any{"reason": "server_offline"})
}
func (o *Operations) volumeRef(s server.Server, v store.DockerVolume) driver.WorkloadRef {
	return driver.WorkloadRef{Target: o.servers.RemoteTarget(s), ManagedRoot: s.ManagedRoot, ComposeEngine: &driver.ComposeEngine{Endpoint: v.Endpoint, ID: v.EngineID}}
}

// Only registered and successfully deployed projects are discovery seeds. A
// global reference check can veto deletion but cannot add names or owners.
func (o *Operations) RefreshDockerVolumes(ctx context.Context, serverID string) ([]store.DockerVolume, error) {
	probe, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	// This gate also covers target changes and deployment journal preparation.
	release, err := o.servers.AcquireOperation(probe, serverID)
	if err != nil {
		return nil, err
	}
	defer release()
	s, err := o.servers.GetByID(probe, serverID)
	if err != nil {
		return nil, err
	}
	if err := o.requireIdleVolumeWriters(ctx, serverID); err != nil {
		return nil, err
	}
	refs, err := o.projectVolumeRefs(ctx, s)
	if err != nil {
		return nil, err
	}
	cd, err := o.requireComposeDriver()
	if err != nil {
		return nil, err
	}
	var firstErr error
	if s.Status != server.StatusOffline {
		for id, ref := range refs {
			sample, err := o.sampleProjectVolumes(probe, id, ref, "")
			if err == nil {
				err = sample.record(ctx, o.workloads.db)
			}
			if err != nil && firstErr == nil {
				firstErr = err
			}
		}
	} else if len(refs) > 0 {
		firstErr = volumeOffline()
	}
	vs, err := store.ListDockerVolumes(ctx, o.workloads.db, serverID)
	if err != nil {
		return nil, err
	}
	for _, v := range vs {
		at := volumeTimestamp()
		state := "unknown"
		var inspectErr error
		if s.Status == server.StatusOffline {
			inspectErr = volumeOffline()
		} else {
			state, inspectErr = cd.VolumeState(probe, o.volumeRef(s, v), v.Name)
		}
		if inspectErr != nil {
			state = "unknown"
			if firstErr == nil {
				firstErr = inspectErr
			}
		}
		if err := store.SetVolumeState(ctx, o.workloads.db, serverID, v.ID, state, at); err != nil {
			return nil, err
		}
	}
	if firstErr != nil {
		return nil, redactOperationError(firstErr, []string{o.cfg.MasterKey, s.SSHSecret, s.SSHPassphrase})
	}
	return o.ListDockerVolumes(ctx, serverID)
}

// Lookup is by opaque, server-scoped inventory ID, never a caller-supplied
// Docker name/socket. Perform the final eligibility check inside this gate.
func (o *Operations) DeleteDockerVolume(ctx context.Context, serverID, volumeID string) (store.DockerVolume, error) {
	var empty store.DockerVolume
	probe, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	release, err := o.servers.AcquireOperation(probe, serverID)
	if err != nil {
		return empty, err
	}
	defer release() // includes the local receipt, even after probe cancellation
	s, err := o.servers.GetByID(probe, serverID)
	if err != nil {
		return empty, err
	}
	db := o.workloads.db
	v, err := store.GetDockerVolume(ctx, db, serverID, volumeID)
	if errors.Is(err, sql.ErrNoRows) {
		return empty, resourceNotFound("docker_volume", volumeID)
	}
	if err != nil {
		return empty, err
	}
	if err := o.requireIdleVolumeWriters(ctx, serverID); err != nil {
		return empty, err
	}
	if !v.Managed || v.External {
		return empty, apperr.New(http.StatusConflict, apperr.CodeConflict, "volume is not eligible for deletion", map[string]any{"reason": "volume_protected"})
	}
	cd, err := o.requireComposeDriver()
	if err != nil {
		return empty, err
	}
	at := volumeTimestamp()
	result := "unknown"
	if s.Status == server.StatusOffline {
		err = volumeOffline()
	} else {
		result, err = cd.DeleteVolume(probe, o.volumeRef(s, v), v.Name)
	}
	state := "unknown"
	switch result {
	case "deleted", "absent":
		state = "absent"
	case "in_use":
		state = "in_use"
	}
	if result == "" {
		result = "unknown"
	}
	// An HTTP cancellation doesn't retract rm. Give only its local receipt a
	// short independent budget; never replay the remote command automatically.
	writeCtx, done := context.WithTimeout(context.WithoutCancel(ctx), 3*time.Second)
	defer done()
	if saveErr := store.RecordVolumeDeleteResult(writeCtx, db, serverID, v.ID, state, result, at); saveErr != nil {
		return empty, saveErr
	}
	if err != nil {
		return empty, redactOperationError(err, []string{o.cfg.MasterKey, s.SSHSecret, s.SSHPassphrase})
	}
	return store.GetDockerVolume(ctx, db, serverID, v.ID)
}
