package workload

import (
	"context"
	"time"

	"github.com/kongshan4219/stackpier/internal/workload/driver"
)

// VerifyRestoredInstance checks one member of a separately proven complete
// set. Inspection sends the server, workload, slug, type and template identity.
func (o *Operations) VerifyRestoredInstance(ctx context.Context, name, id string) bool {
	w, err := o.workloads.Get(ctx, id)
	if err != nil || w.TemplateID != name || w.ServerDeleting || w.Runtime.blockReason() != "" ||
		w.Runtime.Intent != "" || w.Runtime.FullRemoval != nil || w.Runtime.KeepRemoval != nil || w.Runtime.PublishTask != "" || w.Runtime.StepTask != "" {
		return false
	}
	if w.Touched == 0 {
		// A pristine draft has no remote identity or release to inspect.
		return w.Deployed == nil && w.Synced == nil && w.DeployedRevision == 0 &&
			w.Runtime.ReleaseTask == "" && w.Runtime.SyncTask == "" && !w.Runtime.Removed
	}
	site, err := o.inspectHistory(ctx, w, true)
	return err == nil && restoredSiteMatches(w, site)
}

func restoredSiteMatches(w Workload, site driver.Site) bool {
	if !site.Exists || site.Error != "" || site.Plan != nil {
		return false
	}
	if w.Runtime.Removed {
		return w.Deployed == nil && w.Synced == nil && w.DeployedRevision == 0 &&
			site.Manifest == nil && site.Release == nil && site.Unit == "absent" && site.EnvSHA == "" &&
			site.UnitSHA == "" && site.TimerSHA == "" && (site.Compose == nil || len(site.Compose.Proof.IDs) == 0)
	}
	if w.Deployed == nil || w.Synced == nil || *w.Synced != *w.Deployed ||
		site.Unit == "" || site.Unit == "unknown" || site.Unit == "absent" ||
		!publishedIntact(w, site) || site.Manifest.ID != w.ID {
		return false
	}
	return w.Type != TypeDockerCompose || site.Compose != nil && len(site.Compose.Proof.IDs) > 0 &&
		w.Runtime.Compose.MountSHA != "" && site.Compose.Proof.MountSHA == w.Runtime.Compose.MountSHA
}

// During an upgrade the last published version can be older than the
// synchronized files. Do not advance the boundary on a pending release.
func (o *Operations) HistoryBoundary(ctx context.Context, name string) (int64, string) {
	list, err := o.workloads.List(ctx, ListFilter{})
	if err != nil {
		return 0, "relations_unverified"
	}
	var earliest int64
	for _, w := range list {
		if w.TemplateID != name || w.Runtime.Removed || w.Touched == 0 && w.Runtime.Intent == "" && w.Deployed == nil {
			continue
		}
		if w.Deployed == nil || w.Synced == nil {
			return 0, "version_unverified"
		}
		site, err := o.inspectHistory(ctx, w, false)
		if err != nil || !site.Exists || site.Manifest == nil || site.Release == nil || !w.Runtime.knownManifest(site) || !w.Runtime.knownRelease(site) || !w.Runtime.knownUnit(site) ||
			!w.ownsManifest(site) || site.Release.ID != w.ID || site.Manifest.Version < *w.Deployed || site.Release.Version < *w.Deployed ||
			!w.Runtime.knownPlan(site) || site.Unit == "" || site.Unit == "unknown" || site.Unit == "absent" ||
			w.Type == TypeDockerCompose && (site.Compose == nil || len(site.Compose.Proof.IDs) == 0) ||
			w.Type != TypeDockerCompose && (site.UnitSHA == "" || w.Type == TypeSystemdTimer && site.TimerSHA == "") {
			return 0, "version_unverified"
		}
		if earliest == 0 || *w.Deployed < earliest {
			earliest = *w.Deployed
		}
	}
	if earliest == 0 {
		return 0, "no_deployment"
	}
	return earliest, ""
}

func (o *Operations) inspectHistory(ctx context.Context, w Workload, restoring bool) (driver.Site, error) {
	release, err := o.servers.Observe(ctx, w.ServerID)
	if err != nil {
		return driver.Site{}, err
	}
	defer release()
	ctx, cancel := o.queryContext(ctx)
	defer cancel()
	ref, _, offline, err := o.reference(ctx, w)
	// An offline observation from a backup can predate the current connection.
	if err != nil || offline && !restoring {
		return driver.Site{}, projectConflict("server_offline")
	}
	r := projectRun{o: o, w: w, ref: ref}
	return r.command(ctx, driver.ProjectCommand{Op: "inspect"})
}

func (w Workload) removalOwnership(site driver.Site) error {
	if !w.Runtime.knownUnit(site) || !w.Runtime.knownManifest(site) || !w.Runtime.knownRelease(site) ||
		site.EnvSHA != "" && site.EnvSHA != w.Runtime.EnvSHA && site.EnvSHA != w.Runtime.PendingEnvSHA ||
		!w.Runtime.knownPlan(site) || site.Manifest == nil && w.Synced != nil {
		return projectConflict("unverified_ownership")
	}
	return nil
}

// Only a full removal that reached its last destructive command may explain
// an absent instance. Bind that attempt to the original target and workload.
type removalIntent struct{ Task, Scope string }

func (r *projectRun) removalScope() string {
	return objectHash([]any{identity(r.w), destination(r.ref), r.ref.Target.HostKeyFingerprint, r.ref.ComposeEngine})
}

func (r *projectRun) inspectRemoval(ctx context.Context, allowAbsent bool) (driver.Site, error) {
	var site driver.Site
	if a := r.w.Runtime.FullRemoval; !allowAbsent && a != nil {
		if a.Scope != r.removalScope() {
			return site, projectConflict("destination_changed")
		}
		err := r.o.workloads.db.QueryRowContext(ctx, `SELECT EXISTS(
 SELECT 1 FROM tasks WHERE id=? AND workload_id=? AND server_id=? AND action='remove'
 AND status='failed' AND json_extract(payload_json,'$.remove_mode')='full')`,
			a.Task, r.w.ID, r.w.ServerID).Scan(&allowAbsent)
		if err != nil {
			return site, err
		}
	}
	inspect := driver.ProjectCommand{Op: "inspect"}
	if allowAbsent {
		inspect.Mode = "reconcile_removal"
	}
	site, err := r.command(ctx, inspect)
	if err != nil || site.Exists {
		return site, err
	}
	if !allowAbsent || site.Unit != "absent" || site.ServiceState != "absent" || site.Enabled ||
		site.UnitSHA != "" || site.TimerSHA != "" || site.EnvSHA != "" || site.Manifest != nil || site.Plan != nil || site.Release != nil {
		return site, projectConflict("identity_mismatch")
	}
	if r.w.Type == TypeDockerCompose {
		if site.Compose == nil || len(site.Compose.Proof.IDs) != 0 || len(site.Compose.Proof.Networks) != 0 {
			return site, projectConflict("remove_unverified")
		}
		return site, r.o.compose.CheckProjectRemoval(ctx, r.ref, site, true, true)
	}
	return site, nil
}

// The server gate is held by the caller for both passes. No task is submitted
// while deleting a server. Each destructive pass repeats the ownership proof.
func (o *Operations) RemoveForServer(ctx context.Context, id string, precheck bool, previousScope string) error {
	if err := checkBackupClaim(ctx, o.workloads.db, id); err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Minute)
	defer cancel()
	w, err := o.workloads.Get(ctx, id)
	if err != nil {
		return err
	}
	if w.TemplateIdentity == "migrating" {
		return projectConflict("template_busy")
	}
	ref, _, _, err := o.reference(ctx, w)
	if err != nil {
		return err
	}
	r := projectRun{o: o, w: w, ref: ref, input: projectInput{Mode: "full"}}
	// A new deployment, even of the same version on the same server,
	// supersedes all earlier server removal attempts.
	scope := objectHash([]any{r.removalScope(), w.Runtime.Intent, w.Runtime.ManifestHash,
		w.Runtime.PlanHash, w.Runtime.ReleaseHash, w.Runtime.PublishTask, w.Runtime.Removed})
	site, err := r.inspectRemoval(ctx, previousScope == scope)
	if err != nil || !site.Exists {
		return err
	}
	if _, err = r.verifyRemoval(ctx, site); err != nil {
		return err
	}
	if err = r.interruptedStage(ctx, precheck); err != nil {
		return err
	}
	if _, err = r.command(ctx, driver.ProjectCommand{Op: "precheck", Expected: &site, Mode: "full"}); err != nil {
		return err
	}
	if w.Type == TypeDockerCompose {
		if err = o.compose.PrecheckProjectRemoval(ctx, ref, site); err != nil {
			return err
		}
		if !precheck {
			site, err = r.downCompose(ctx, site)
			if err != nil {
				return err
			}
		}
	}
	if precheck {
		return nil
	}
	if err = o.servers.RecordRemovalScope(ctx, w.ServerID, w.ID, scope); err != nil {
		return err
	}
	out, err := r.command(ctx, driver.ProjectCommand{Op: "remove", Mode: "full", Expected: &site})
	if err != nil {
		return err
	}
	if out.Exists || out.UnitSHA != "" || out.TimerSHA != "" {
		return projectConflict("remove_unverified")
	}
	return nil
}
