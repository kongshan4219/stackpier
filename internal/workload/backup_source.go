package workload

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"slices"
	"time"

	"github.com/kongshan4219/stackpier/internal/apperr"
	"github.com/kongshan4219/stackpier/internal/backup"
	"github.com/kongshan4219/stackpier/internal/config"
	"github.com/kongshan4219/stackpier/internal/workload/driver"
)

func (o *Operations) SetBackupLibrary(lib *backup.Library) {
	o.library = lib
	o.workloads.disasterInput = o.disasterInput
	o.workloads.backupMark = func() error {
		if err := lib.Ready(); err != nil {
			return err
		}
		return o.cfg.MarkBackupUsed(lib.StoreID())
	}
	o.workloads.backupCheck = func(ctx context.Context, id string) error {
		if err := lib.Ready(); err != nil {
			return err
		}
		r, err := lib.Record(ctx, id)
		if err != nil {
			return err
		}
		if r.Status != "available" || len(r.Objects) == 0 {
			return incompatible("source_unverified")
		}
		return nil
	}
}

// recordPublication is run in the same transaction as confirmation. Never
// derive these inputs from workload_env_history, which holds redaction data.
func recordPublication(ctx context.Context, tx *sql.Tx, w Workload, desired string) error {
	env, err := json.Marshal(w.Env)
	if err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, `INSERT INTO backup_publications(workload_id,version,revision,task_id,release_digest,spec_json,env_json,desired_state)
        SELECT ?,?,?,?,?,?,?,? FROM backup_template_settings WHERE template_id=?
        ON CONFLICT(workload_id) DO UPDATE SET version=excluded.version,revision=excluded.revision,task_id=excluded.task_id,release_digest=excluded.release_digest,
        spec_json=excluded.spec_json,env_json=excluded.env_json,desired_state=excluded.desired_state`,
		w.ID, version(w.Deployed), w.DeployedRevision, w.Runtime.ReleaseTask, w.Runtime.ReleaseHash, string(w.Spec), string(env), desired, w.TemplateID)
	return err
}

func (o *Operations) Definition(ctx context.Context, templateID string, v int64) (backup.Definition, error) {
	return backup.ReadDefinition(ctx, o.workloads.db, o.workloads.templates, templateID, v)
}

type EnableBackup struct {
	Version  int64  `json:"version"`
	Revision int    `json:"revision"`
	Digest   string `json:"digest"`
	Token    string `json:"confirm_token,omitempty"`
}

func (o *Operations) EnableBackupDefinition(ctx context.Context, id string, in EnableBackup, preview bool) (any, error) {
	if in.Version <= 0 || in.Digest == "" || in.Revision < 0 {
		return nil, validationError("version", "invalid_value", "请核对登记版、摘要及修订")
	}
	unlock, err := o.workloads.templates.Reserve(id)
	if err != nil {
		return nil, err
	}
	defer unlock()
	d, e := o.Definition(ctx, id, in.Version)
	reason := ""
	switch {
	case e != nil || !d.Valid:
		reason = "invalid_definition"
	case d.Enabled || d.Revision != in.Revision:
		reason = "revision_changed"
	case d.Digest != in.Digest:
		reason = "method_changed"
	case o.library.Ready() != nil:
		reason = "store_unavailable"
	}
	var blockers []map[string]any
	if reason != "" {
		blockers = append(blockers, map[string]any{"reason": reason})
	}
	if preview {
		return backup.Preview("enable_definition", d, blockers, []map[string]any{{"reason": "trusted_program", "path": backup.DefinitionFile}}), nil
	}
	if reason != "" {
		return nil, projectConflict(reason)
	}
	if err = backup.Confirm("enable_definition", d, in.Token); err != nil {
		return nil, err
	}
	if err = o.cfg.MarkBackupUsed(o.library.StoreID()); err != nil {
		return nil, apperr.New(503, "BACKUP_UNAVAILABLE", "无法核实备份库", map[string]any{"reason": "store_unavailable"})
	}
	tx, err := o.workloads.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	res, err := tx.ExecContext(ctx, `INSERT OR IGNORE INTO backup_template_settings(template_id,revision,version,declaration_digest,enabled_at)
        SELECT template_id,1,version,?,? FROM template_versions WHERE template_id=? AND version=? AND state='complete'`, d.Digest, time.Now().UTC().Format(time.RFC3339Nano), id, in.Version)
	if err != nil {
		return nil, err
	}
	if n, _ := res.RowsAffected(); n != 1 {
		return nil, projectConflict("revision_changed")
	}
	if err = backup.RecordRequestTx(ctx, tx, "template", id); err != nil {
		return nil, err
	}
	d.Enabled, d.Revision, d.Reason = true, 1, ""
	return d, tx.Commit()
}

type publishedInputs struct {
	work     Workload
	method   backup.VerifiedMethod
	ref      driver.WorkloadRef
	release  *driver.Release
	source   backup.Source
	backfill bool
}

func (o *Operations) limits() config.BackupLimits {
	if o.cfg.BackupLimits.MaxEntries == 0 {
		return config.DefaultBackupLimits()
	}
	return o.cfg.BackupLimits
}

func (o *Operations) published(ctx context.Context, w Workload) (publishedInputs, backup.Definition, error) {
	var p publishedInputs
	var d backup.Definition
	if w.restoreTarget() != 0 || w.Deployed == nil || w.Synced == nil || *w.Deployed != *w.Synced || w.Runtime.Removed || w.Runtime.Intent != "" || w.Runtime.blockReason() != "" || w.Runtime.ReleaseTask == "" || w.Runtime.PublishTask != "" || w.Runtime.FullRemoval != nil || w.Runtime.KeepRemoval != nil || w.ServerDeleting || w.TemplateIdentity == "migrating" {
		return p, d, incompatible("source_unverified")
	}
	var spec, env string
	err := o.workloads.db.QueryRowContext(ctx, `SELECT spec_json,env_json,desired_state FROM backup_publications
        WHERE workload_id=? AND version=? AND revision=? AND task_id=? AND release_digest=?`, w.ID, *w.Deployed, w.DeployedRevision, w.Runtime.ReleaseTask, w.Runtime.ReleaseHash).Scan(&spec, &env, &w.DesiredState)
	if errors.Is(err, sql.ErrNoRows) {
		if w.ConfigRevision != w.DeployedRevision {
			return p, d, incompatible("source_unverified")
		}
		p.backfill = true
	} else if err != nil {
		return p, d, err
	} else {
		w.Spec = json.RawMessage(spec)
		w.Env = nil
		if json.Unmarshal([]byte(env), &w.Env) != nil {
			return p, d, incompatible("source_unverified")
		}
	}
	render := driver.RenderEnvFile
	if w.Type == TypeDockerCompose {
		render = driver.RenderComposeEnvFile
	}
	rendered, err := render(w.Env)
	if err != nil || digest(rendered) != w.Runtime.EnvSHA {
		return p, d, incompatible("source_unverified")
	}
	d, err = o.Definition(ctx, w.TemplateID, *w.Deployed)
	if err != nil {
		return p, d, err
	}
	if !d.Valid || !d.Enabled {
		return p, d, incompatible("source_unverified")
	}
	applyExecutableMode(d.Methods, w.Runtime.ReleasedExecutable)
	srv, err := o.servers.GetByID(ctx, w.ServerID)
	if err != nil {
		return p, d, err
	}
	ref, _, _, err := o.reference(ctx, w)
	if err != nil {
		return p, d, err
	}
	if ref.Target.HostKeyFingerprint == "" {
		return p, d, incompatible("source_unverified")
	}
	p.work, p.ref = w, ref
	p.source = backup.Source{WorkloadID: w.ID, ServerID: w.ServerID, TemplateID: w.TemplateID, WorkloadName: w.Name, ServerName: srv.Name, TemplateName: w.TemplateName, Version: *w.Deployed, Revision: w.DeployedRevision}
	return p, d, nil
}

func (o *Operations) resolveBackup(ctx context.Context, workloadID, methodID string, checkSite bool) (publishedInputs, error) {
	var empty publishedInputs
	w, err := o.workloads.Get(ctx, workloadID)
	if err != nil {
		return empty, err
	}
	p, d, err := o.published(ctx, w)
	if err != nil {
		return empty, err
	}
	idx := slices.IndexFunc(d.Methods, func(m backup.VerifiedMethod) bool { return m.ID == methodID })
	if idx < 0 {
		return empty, projectConflict("method_changed")
	}
	m := d.Methods[idx]
	if m.ContainerAccess && w.Type != TypeDockerCompose {
		return empty, incompatible("source_unverified")
	}
	for _, key := range m.EnvNames {
		if _, ok := p.work.Env[key]; !ok {
			return empty, projectConflict("missing_credentials")
		}
	}
	limits := o.limits()
	m.MaxBytes = min(m.MaxBytes, limits.MaxItemBytes)
	m.MaxEntries = min(m.MaxEntries, limits.MaxEntries)
	m.TimeoutSec = min(m.TimeoutSec, limits.ExportTimeoutSec)
	p.method = m
	p.source.MethodID, p.source.MaxBytes = methodID, m.MaxBytes
	p.source.RunAs, p.source.ContainerAccess, p.source.RequiresRunning = m.RunAs, m.ContainerAccess, m.RequiresRunning
	p.source.EnvNames, p.source.Outputs = m.EnvNames, m.Outputs
	p.source.ApprovalDigest = backupApproval(w, p.ref, m)
	if checkSite || p.backfill {
		site, err := o.inspectHistory(ctx, p.work, true)
		if err != nil {
			return empty, err
		}
		if !restoredSiteMatches(p.work, site) || m.RequiresRunning && site.Unit != "running" || w.Type == TypeSystemdTimer && (site.ServiceState != "stopped" && site.ServiceState != "failed" || m.Kind == "paths" && site.Enabled) {
			return empty, incompatible("source_unverified")
		}
		p.release = site.Release
		actual := entriesByPath(site.Entries)
		for _, file := range m.Files {
			if data := actual[file.Path]; data.Mode != file.Mode || data.SHA != file.SHA {
				return empty, projectConflict("method_changed")
			}
		}
	}
	return p, nil
}

func (o *Operations) BackupSource(ctx context.Context, workloadID, methodID string) (backup.Source, error) {
	p, err := o.resolveBackup(ctx, workloadID, methodID, true)
	return p.source, err
}

func applyExecutableMode(methods []backup.VerifiedMethod, executable string) {
	// The last sync adds execute bits only to the application's selected
	// executable. A backup may explicitly reference this same file.
	for i := range methods {
		for j := range methods[i].Files {
			file := &methods[i].Files[j]
			if file.Path == executable {
				file.Mode |= 0111
			}
		}
	}
}

func backupApproval(w Workload, ref driver.WorkloadRef, m backup.VerifiedMethod) string {
	return objectHash([]any{identity(w), destination(ref), ref.Target.HostKeyFingerprint, ref.Target.Username, ref.Target.UseSudo, ref.ComposeEngine, m.Digest, m.Files})
}

type deploymentBackupImpact struct {
	Affected int                    `json:"affected_plans"`
	Plans    []deploymentBackupPlan `json:"plans"`
}

type deploymentBackupPlan struct {
	ID      string `json:"plan_id"`
	Name    string `json:"name"`
	Enabled bool   `json:"enabled"`
	Method  string `json:"method_id"`
	Reason  string `json:"reason"`
}

func (o *Operations) deploymentImpact(ctx context.Context, w Workload, ref driver.WorkloadRef, target int64) (*deploymentBackupImpact, error) {
	rows, err := o.workloads.db.QueryContext(ctx, `SELECT p.id,p.name,p.enabled,m.member_json FROM backup_members m
		JOIN backup_plans p ON p.id=m.plan_id WHERE m.workload_id=? AND p.deleted_at IS NULL ORDER BY p.id`, w.ID)
	if err != nil {
		return nil, err
	}
	var plans []deploymentBackupPlan
	var approvals []string
	for rows.Next() {
		var plan deploymentBackupPlan
		var raw string
		if err = rows.Scan(&plan.ID, &plan.Name, &plan.Enabled, &raw); err != nil {
			rows.Close()
			return nil, err
		}
		var member backup.Member
		if json.Unmarshal([]byte(raw), &member) != nil {
			plan.Reason = "source_unverified"
		}
		plan.Method = member.MethodID
		plans = append(plans, plan)
		approvals = append(approvals, member.Source.ApprovalDigest)
	}
	rows.Close()
	if err = rows.Err(); err != nil || len(plans) == 0 {
		return nil, err
	}
	d, err := o.Definition(ctx, w.TemplateID, target)
	var program driver.ProjectProgram
	if json.Unmarshal(w.Spec, &program) == nil {
		applyExecutableMode(d.Methods, program.Executable)
	}
	var impact deploymentBackupImpact
	for i, plan := range plans {
		idx := slices.IndexFunc(d.Methods, func(m backup.VerifiedMethod) bool { return m.ID == plan.Method })
		switch {
		case err != nil || !d.Enabled || !d.Valid || ref.Target.HostKeyFingerprint == "" || plan.Method == "":
			plan.Reason = "source_unverified"
		case idx < 0 || d.Methods[idx].ContainerAccess && w.Type != TypeDockerCompose:
			plan.Reason = "method_changed"
		case slices.ContainsFunc(d.Methods[idx].EnvNames, func(k string) bool { _, ok := w.Env[k]; return !ok }):
			plan.Reason = "missing_credentials"
		case approvals[i] != backupApproval(w, ref, d.Methods[idx]):
			plan.Reason = "approval_required"
		default:
			continue
		}
		impact.Plans = append(impact.Plans, plan)
	}
	if len(impact.Plans) == 0 {
		return nil, nil
	}
	impact.Affected = len(impact.Plans)
	return &impact, nil
}

func (o *Operations) PlannedSource(ctx context.Context, workloadID, methodID string) (backup.Source, error) {
	p, err := o.resolveBackup(ctx, workloadID, methodID, false)
	return p.source, err
}

func (o *Operations) BackupOptions(ctx context.Context, id string) (map[string]any, error) {
	w, err := o.workloads.Get(ctx, id)
	if err != nil {
		return nil, err
	}
	data := map[string]any{"workload_id": id, "deployed_version": w.Deployed, "deployed_revision": w.DeployedRevision, "methods": []backup.VerifiedMethod{}, "plans": []string{}}
	var plans string
	var saved, verified sql.NullString
	err = o.workloads.db.QueryRowContext(ctx, `SELECT
        (SELECT json_group_array(plan_id ORDER BY plan_id) FROM backup_members WHERE workload_id=?1),
        (SELECT max(saved_at) FROM workload_backups WHERE workload_id=?1 AND status='available'),
        (SELECT max(verified_at) FROM backup_restores WHERE verification='passed' AND backup_id IN (SELECT id FROM workload_backups WHERE workload_id=?1))`, id).Scan(&plans, &saved, &verified)
	if err != nil {
		return nil, err
	}
	data["plans"] = json.RawMessage(plans)
	data["last_saved_at"], data["last_verified_at"] = saved.String, verified.String
	p, d, err := o.published(ctx, w)
	if err != nil {
		data["reason"] = d.Reason
		if d.Reason == "" {
			data["reason"] = "source_unverified"
		}
		return data, nil
	}
	if p.backfill {
		site, e := o.inspectHistory(ctx, p.work, true)
		if e != nil || !restoredSiteMatches(p.work, site) {
			data["reason"] = "source_unverified"
			return data, nil
		}
	}
	data["methods"] = d.Methods
	return data, nil
}
