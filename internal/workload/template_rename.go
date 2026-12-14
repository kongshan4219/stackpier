package workload

import (
	"context"
	"fmt"
	"slices"

	"github.com/kongshan4219/stackpier/internal/apperr"
	"github.com/kongshan4219/stackpier/internal/workload/driver"
)

// PrepareTemplateRename runs with both template names reserved. Hold the
// server gates in a consistent order through the local rename, without
// keeping a SQLite transaction open across SSH.
func (o *Operations) PrepareTemplateRename(ctx context.Context, name, id string) (release func(), err error) {
	list, err := o.workloads.List(ctx, ListFilter{})
	if err != nil {
		return nil, err
	}
	var instances []Workload
	var servers []string
	for _, w := range list {
		if w.TemplateName != name || w.Touched == 0 && w.Runtime.Intent == "" && w.Runtime.Stage == nil && w.Deployed == nil && w.Synced == nil {
			continue
		}
		if w.TemplateID != id || w.ServerDeleting || w.Runtime.blockReason() != "" ||
			w.Runtime.Intent != "" || w.Runtime.Stage != nil || w.Runtime.FullRemoval != nil ||
			w.Runtime.KeepRemoval != nil || w.Runtime.StepTask != "" || w.Runtime.PublishTask != "" {
			return nil, renameBlocked(w, "instance_unverified")
		}
		instances = append(instances, w)
		servers = append(servers, w.ServerID)
	}
	var unlocks []func()
	unlock := func() {
		for _, f := range unlocks {
			f()
		}
	}
	defer func() {
		if err != nil {
			unlock()
		}
	}()
	slices.Sort(servers)
	for _, serverID := range slices.Compact(servers) {
		done, e := o.servers.AcquireOperation(ctx, serverID)
		if e != nil {
			return nil, e
		}
		unlocks = append(unlocks, done)
	}
	// No remote writes until all live and retained instances pass preflight.
	for _, w := range instances {
		if err = o.checkRenameOwner(ctx, w, false); err != nil {
			return nil, err
		}
	}
	for _, w := range instances {
		if w.TemplateIdentity != "uuid" {
			if err = o.checkRenameOwner(ctx, w, true); err != nil {
				return nil, err
			}
		}
	}
	return unlock, nil
}

func renameBlocked(w Workload, reason string) error {
	message := fmt.Sprintf("无法核实工作负载「%s」的身份或部署状态，请检查目标机后重试改名。", w.Name)
	if reason == "server_offline" {
		message = fmt.Sprintf("工作负载「%s」所在服务器离线，请恢复连接后重试改名。", w.Name)
	}
	return apperr.New(409, apperr.CodeConflict, message, map[string]string{"reason": reason, "workload_id": w.ID, "server_id": w.ServerID})
}

func (o *Operations) checkRenameOwner(ctx context.Context, w Workload, migrate bool) error {
	ctx, cancel := o.queryContext(ctx)
	defer cancel()
	ref, _, offline, err := o.reference(ctx, w)
	if err != nil {
		return renameBlocked(w, "instance_unverified")
	}
	if offline {
		return renameBlocked(w, "server_offline")
	}
	run := projectRun{o: o, w: w, ref: ref}
	inspect := driver.ProjectCommand{Op: "inspect"}
	site, err := run.command(ctx, inspect)
	// A lost reply after the atomic replacement is the only situation in
	// which a persisted legacy binding can already have the new identity.
	if w.TemplateIdentity == "migrating" && err != nil && siteError(err).Reason == "identity_mismatch" {
		run.w.TemplateIdentity = "uuid"
		site, err = run.command(ctx, inspect)
	}
	if err != nil || !restoredSiteMatches(run.w, site) {
		return renameBlocked(w, "instance_unverified")
	}
	if !migrate {
		return nil
	}
	if run.w.TemplateIdentity != "uuid" {
		if w.TemplateIdentity == "legacy" {
			if err = o.setTemplateIdentity(ctx, w, "legacy", "migrating"); err != nil {
				return err
			}
		}
		modern := w
		modern.TemplateIdentity = "uuid"
		site, err = run.command(ctx, driver.ProjectCommand{Op: "migrate_identity", NewTemplateID: w.TemplateID, Expected: &site})
		if err != nil || !restoredSiteMatches(modern, site) {
			return renameBlocked(w, "migration_incomplete")
		}
	}
	return o.setTemplateIdentity(ctx, w, "migrating", "uuid")
}

func (o *Operations) setTemplateIdentity(ctx context.Context, w Workload, from, to string) error {
	res, err := o.workloads.db.ExecContext(ctx, `UPDATE workloads SET template_identity=?
 WHERE id=? AND template_name=? AND template_identity=? AND config_revision=?
 AND NOT EXISTS(SELECT 1 FROM tasks WHERE workload_id=? AND status IN ('pending','running'))`, to, w.ID, w.TemplateName, from, w.ConfigRevision, w.ID)
	if err != nil {
		return err
	}
	if n, err := res.RowsAffected(); err != nil || n != 1 {
		return projectConflict("template_changed")
	}
	return nil
}
