package workload

import (
	"context"
	"database/sql"
	"errors"
	"time"

	"github.com/kongshan4219/stackpier/internal/clock"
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
