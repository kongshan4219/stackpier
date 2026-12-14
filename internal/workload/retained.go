package workload

import (
	"context"
	"maps"
	"slices"

	"github.com/kongshan4219/stackpier/internal/workload/driver"
)

// A retained instance must still exist. Its identity and the independent
// top-level paths survive, but no service, release or managed path may remain.
type keepRemovalIntent struct {
	removalIntent
	RetainedHash string
	Managed      []string
}

func retainedPaths(site driver.Site) (string, []string) {
	managed := make(map[string]bool)
	if site.Manifest != nil {
		for _, e := range site.Manifest.Entries {
			managed[top(e.Path)] = true
		}
	}
	if site.Plan != nil {
		for _, op := range site.Plan.Ops {
			managed[top(op.Path)] = true
		}
	}
	paths := map[string]string{}
	for _, e := range site.Entries {
		if !managed[top(e.Path)] {
			paths[e.Path] = e.Type
		}
	}
	return objectHash(paths), slices.Sorted(maps.Keys(managed))
}

// Return true only when an earlier keep_data command has demonstrably
// finished. Otherwise require the normal ownership proof before removal.
func (r *projectRun) verifyRemoval(ctx context.Context, site driver.Site) (bool, error) {
	a := r.w.Runtime.KeepRemoval
	if a == nil || site.Manifest != nil || site.Plan != nil || site.Release != nil {
		return false, r.w.removalOwnership(site)
	}
	if a.Scope != r.removalScope() {
		return false, projectConflict("destination_changed")
	}
	hash, _ := retainedPaths(site)
	if !site.Exists || hash != a.RetainedHash || site.Unit != "absent" || site.ServiceState != "absent" ||
		site.Enabled || site.EnvSHA != "" || site.UnitSHA != "" || site.TimerSHA != "" {
		return false, projectConflict("remove_unverified")
	}
	var attempted bool
	err := r.o.workloads.db.QueryRowContext(ctx, `SELECT EXISTS(
 SELECT 1 FROM tasks WHERE id=? AND workload_id=? AND server_id=? AND action='remove'
 AND status='failed' AND json_extract(payload_json,'$.remove_mode')='keep_data')`,
		a.Task, r.w.ID, r.w.ServerID).Scan(&attempted)
	if err != nil {
		return false, err
	}
	if !attempted {
		return false, projectConflict("remove_unverified")
	}
	// Recheck the private directory for unexpected contents without
	// traversing independent application data.
	checked, err := r.command(ctx, driver.ProjectCommand{Op: "precheck", Mode: "keep_data", Expected: &site})
	if err != nil {
		return false, err
	}
	if !slices.Equal(checked.Entries, site.Entries) || checked.Unit != "absent" || checked.ServiceState != "absent" || checked.Enabled {
		return false, projectConflict("remove_unverified")
	}
	if r.w.Type == TypeDockerCompose {
		if checked.Compose == nil || len(checked.Compose.Proof.IDs) != 0 || len(checked.Compose.Proof.Networks) != 0 {
			return false, projectConflict("remove_unverified")
		}
		if err = r.o.compose.CheckRetainedRemoval(ctx, r.ref, a.Managed); err != nil {
			return false, err
		}
	}
	return true, nil
}

func (r *projectRun) markUninstalled() {
	r.w.Runtime = runtimeState{Removed: true}
	r.w.Deployed, r.w.Synced, r.w.DeployedRevision = nil, nil, 0
	r.recovering = false
	r.observe(driver.Site{})
}

// Preview changes only its local copy. Deployment repeats the verification
// and commits the recovered state before preparing a fresh version chain.
func (r *projectRun) recoverRetained(ctx context.Context) error {
	if r.w.Runtime.KeepRemoval == nil {
		return nil
	}
	site, err := r.command(ctx, driver.ProjectCommand{Op: "inspect"})
	if err != nil {
		return err
	}
	kept, err := r.verifyRemoval(ctx, site)
	if err != nil || !kept {
		return err
	}
	if r.job == nil {
		r.markUninstalled()
		return nil
	}
	tx, err := r.o.workloads.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err = r.releaseReferences(ctx, tx, r.w.DeployedRevision > 0); err != nil {
		return err
	}
	recovered := *r
	recovered.markUninstalled()
	if err = recovered.persist(ctx, tx); err != nil {
		return err
	}
	if err = tx.Commit(); err != nil {
		return err
	}
	r.w, r.recovering = recovered.w, false
	return nil
}
