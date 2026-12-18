package workload

import (
	"context"
	"database/sql"
	"fmt"
	"slices"

	"github.com/kongshan4219/stackpier/internal/store"
	"github.com/kongshan4219/stackpier/internal/workload/driver"
)

func (r *projectRun) prepareCompose(ctx context.Context, p *syncPlan, site driver.Site, stage, env string) error {
	r.stage = "images"
	r.step = p.Final.Number
	r.compose = p.Compose
	fmt.Fprintln(r.job.Output, "[images] 在目标机隔离副本中核验配置、构建并准备镜像")
	// Pin the reviewed Engine before the first Docker mutation. A failed build
	// on a new draft must not leave an instance or a binding in the database.
	r.newEngine = r.ref.ComposeEngine.ID == ""
	*r.ref.ComposeEngine = site.Compose.Engine
	prepared, err := r.command(ctx, driver.ProjectCommand{Op: "images", Expected: &site, Stage: stage, Env: env, Manifest: &driver.RemoteVersion{Entries: p.Final.Entries}})
	if err != nil {
		return err
	}
	r.prepared = prepared.Compose
	if r.prepared == nil || r.prepared.Engine != site.Compose.Engine || len(r.prepared.Images) != len(p.Compose.Services) {
		return projectConflict("image_mismatch")
	}
	for _, name := range p.Compose.Services {
		if r.prepared.Images[name] == "" {
			return projectConflict("image_mismatch")
		}
		fmt.Fprintf(r.job.Output, "[images] %s · %s\n", name, r.prepared.Images[name])
	}
	return nil
}

func (r *projectRun) bindCompose(ctx context.Context, site driver.Site) error {
	if site.Compose.Engine != r.prepared.Engine {
		return projectConflict("engine_unverified")
	}
	ledger := r.o.volumeLedger(r.w.ID, r.prepared.Engine)
	if r.newEngine {
		if err := ledger.ReserveProjectEngine(ctx); err != nil {
			return err
		}
	}
	return nil
}
func (r *projectRun) prepareVolumeLedger(ctx context.Context) error {
	ledger := r.o.volumeLedger(r.w.ID, r.prepared.Engine)
	var intents []store.ComposeVolumeIntent
	for _, u := range r.prepared.Volumes {
		intents = append(intents, store.ComposeVolumeIntent{LogicalName: u.LogicalName, ActualName: u.ActualName, External: u.External})
	}
	return ledger.Prepare(ctx, r.job.Task.ID, r.input.Revision, intents)
}

func verifiedState(w Workload, s driver.Site) bool {
	if w.Type != TypeDockerCompose {
		return s.Unit == w.Runtime.PendingDesired && s.Enabled == (s.Unit == "running" || s.Unit == "enabled")
	}
	if s.Unit != w.Runtime.PendingDesired || !composeIntact(w, s) {
		return false
	}
	if s.Unit != "running" {
		return s.Unit == "stopped"
	}
	// Recheck the observation even when recovering a lost publish reply.
	live := false
	for _, svc := range s.Compose.Services {
		for _, c := range svc.Containers {
			if c.Completed && c.State == "exited" && c.Exit != nil && *c.Exit == 0 && slices.Contains(w.Runtime.Compose.Completed, svc.Service) {
				continue
			}
			if c.State != "running" || c.Health == nil || (*c.Health != "healthy" && *c.Health != "none") {
				return false
			}
			live = true
		}
	}
	return live
}

func composeIntact(w Workload, s driver.Site) bool {
	if s.Compose == nil || s.Release == nil || len(s.Release.Images) == 0 {
		return false
	}
	if s.Release.Task == w.Runtime.ReleaseTask && !slices.Equal(s.Compose.Proof.IDs, w.Runtime.Compose.IDs) {
		return false
	}
	seen := map[string]bool{}
	for _, svc := range s.Compose.Services {
		for _, c := range svc.Containers {
			if c.Image == "" || s.Release.Images[svc.Service] != c.Image {
				return false
			}
			seen[svc.Service] = true
		}
	}
	return len(seen) == len(s.Release.Images)
}

func composePublicationSample(id string, ref driver.WorkloadRef, s driver.Site) *projectVolumeSample {
	sample := projectVolumeSample{project: projectVolumeScope(id, ref), containerIDs: s.Compose.Proof.IDs, at: volumeTimestamp()}
	for _, m := range s.Compose.Mounts {
		sample.mounts = append(sample.mounts, store.VolumeMount{Name: m.Name, ContainerID: m.ContainerID, Destination: m.Destination, ReadOnly: m.ReadOnly})
	}
	return &sample
}

func (s projectVolumeSample) publishProject(ctx context.Context, tx *sql.Tx, taskID string) error {
	if err := store.ConfirmProjectVolumesTx(ctx, tx, s.project, taskID); err != nil {
		return err
	}
	return s.publish(ctx, tx, taskID)
}

// A failed up/down can still retire containers. A refresh may follow only
// previously enrolled IDs, never enroll the failed candidate's containers.
func (r *projectRun) refreshKnownMounts(ctx context.Context) *projectVolumeSample {
	if r.w.DeployedRevision > 0 {
		s, err := r.o.sampleProjectVolumes(ctx, r.w.ID, r.ref, "")
		if err == nil && s.record(ctx, r.o.workloads.db) == nil {
			return &s
		}
	}
	return nil
}

func (r *projectRun) recheckAfterFailure(ctx context.Context) {
	remaining := r.refreshKnownMounts(ctx)
	_ = r.o.observeReleasedVolumes(ctx, r.w, r.ref, remaining)
}

func (r *projectRun) downCompose(ctx context.Context, site driver.Site) (driver.Site, error) {
	full := r.input.Mode == "full"
	if err := r.o.compose.CheckProjectRemoval(ctx, r.ref, site, full, false); err != nil {
		return site, err
	}
	r.refreshKnownMounts(ctx)
	down, err := r.command(ctx, driver.ProjectCommand{Op: "down", Expected: &site, Mode: r.input.Mode})
	if err != nil {
		r.recheckAfterFailure(ctx)
		return site, err
	}
	if down.Compose == nil || len(down.Compose.Proof.IDs) > 0 || len(down.Compose.Proof.Networks) > 0 {
		r.recheckAfterFailure(ctx)
		return down, projectConflict("remove_unverified")
	}
	// Even if later directory checks fail, down has already removed the
	// project's containers. Other projects may still use the same volumes.
	if r.w.DeployedRevision > 0 {
		empty := composePublicationSample(r.w.ID, r.ref, down)
		if err = empty.record(ctx, r.o.workloads.db); err != nil {
			return down, err
		}
		if err = r.o.observeReleasedVolumes(ctx, r.w, r.ref, nil); err != nil {
			return down, err
		}
	}
	err = r.o.compose.CheckProjectRemoval(ctx, r.ref, down, full, true)
	return down, err
}

func (r *projectRun) clearVolumeSample(ctx context.Context, tx *sql.Tx) error {
	if err := store.RecordVolumeMountsTx(ctx, tx, projectVolumeScope(r.w.ID, r.ref), nil, volumeTimestamp()); err != nil {
		return err
	}
	_, err := tx.ExecContext(ctx, "DELETE FROM compose_deployed_containers WHERE workload_id=?", r.w.ID)
	return err
}
