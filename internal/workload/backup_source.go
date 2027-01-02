package workload

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"slices"

	"github.com/kongshan4219/stackpier/internal/backup"
	"github.com/kongshan4219/stackpier/internal/config"
	"github.com/kongshan4219/stackpier/internal/workload/driver"
)

func (o *Operations) SetBackupLibrary(lib *backup.Library) {
	o.library = lib
	o.workloads.backupMark = func() error {
		if err := lib.Ready(); err != nil {
			return err
		}
		return o.cfg.MarkBackupUsed(lib.StoreID())
	}
	o.workloads.backupLibrary = lib
}

// recordPublication persists the exact published runtime spec/env/desired state
// used later by backup exports. Never derive these from workload_env_history.
func recordPublication(ctx context.Context, tx *sql.Tx, w Workload, desired string) error {
	env, err := json.Marshal(w.Env)
	if err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, `INSERT INTO backup_publications(workload_id,version,revision,task_id,release_digest,spec_json,env_json,desired_state)
        SELECT ?,?,?,?,?,?,?,?
        WHERE true
        ON CONFLICT(workload_id) DO UPDATE SET version=excluded.version,revision=excluded.revision,task_id=excluded.task_id,release_digest=excluded.release_digest,
        spec_json=excluded.spec_json,env_json=excluded.env_json,desired_state=excluded.desired_state`,
		w.ID, version(w.Deployed), w.DeployedRevision, w.Runtime.ReleaseTask, w.Runtime.ReleaseHash, string(w.Spec), string(env), desired)
	return err
}

type publishedInputs struct {
	work                     Workload
	ref                      driver.WorkloadRef
	release                  *driver.Release
	source                   backup.Source
	backupScriptSHA          string
	legacyApprovalDigest     string
	legacyTemplateDigest     string
	legacyTemplateRootDigest string
	legacyConfig             backup.TemplateBackupConfig
	maxEntries               int
	backfill                 bool
}

func (o *Operations) limits() config.BackupLimits {
	if o.cfg.BackupLimits.MaxEntries == 0 {
		return config.DefaultBackupLimits()
	}
	return o.cfg.BackupLimits
}

func (o *Operations) published(ctx context.Context, w Workload) (publishedInputs, backup.TemplateBackupConfig, backup.TemplateVersionStatus, error) {
	var p publishedInputs
	var cfg backup.TemplateBackupConfig
	var st backup.TemplateVersionStatus
	if w.restoreTarget() != 0 || w.Deployed == nil || w.Synced == nil || *w.Deployed != *w.Synced ||
		w.Runtime.Removed || w.Runtime.Intent != "" || w.Runtime.blockReason() != "" ||
		w.Runtime.ReleaseTask == "" || w.Runtime.PublishTask != "" ||
		w.Runtime.FullRemoval != nil || w.Runtime.KeepRemoval != nil ||
		w.ServerDeleting || w.TemplateIdentity == "migrating" {
		return p, cfg, st, incompatible("source_unverified")
	}
	if err := backup.EnsureActiveV2(ctx, o.workloads.db); err != nil {
		return p, cfg, st, err
	}
	var spec, env string
	err := o.workloads.db.QueryRowContext(ctx, `SELECT spec_json,env_json,desired_state FROM backup_publications
        WHERE workload_id=? AND version=? AND revision=? AND task_id=? AND release_digest=?`,
		w.ID, *w.Deployed, w.DeployedRevision, w.Runtime.ReleaseTask, w.Runtime.ReleaseHash).Scan(&spec, &env, &w.DesiredState)
	if errors.Is(err, sql.ErrNoRows) {
		if w.ConfigRevision != w.DeployedRevision {
			return p, cfg, st, incompatible("source_unverified")
		}
		p.backfill = true
	} else if err != nil {
		return p, cfg, st, err
	} else {
		w.Spec = json.RawMessage(spec)
		w.Env = nil
		if json.Unmarshal([]byte(env), &w.Env) != nil {
			return p, cfg, st, incompatible("source_unverified")
		}
	}
	render := driver.RenderEnvFile
	if w.Type == TypeDockerCompose {
		render = driver.RenderComposeEnvFile
	}
	rendered, err := render(w.Env)
	if err != nil || digest(rendered) != w.Runtime.EnvSHA {
		return p, cfg, st, incompatible("source_unverified")
	}
	if o.library == nil {
		return p, cfg, st, incompatible("source_unverified")
	}
	limits := o.limits()
	cfg, err = backup.LoadTemplateBackupConfig(ctx, o.workloads.db, w.TemplateID, limits)
	if err != nil {
		return p, cfg, st, err
	}
	st, err = o.library.CheckTemplateVersion(ctx, w.TemplateID, *w.Deployed)
	if err != nil {
		return p, cfg, st, err
	}
	p.legacyConfig = cfg
	cfg = backup.EffectiveTemplateExecution(cfg)
	cfg.ContainerAccess = w.Type == TypeDockerCompose
	if st.Status != "available" {
		reason := "script_missing"
		if len(st.Reasons) > 0 {
			reason = st.Reasons[0]
		}
		return p, cfg, st, incompatible(reason)
	}
	srv, err := o.servers.GetByID(ctx, w.ServerID)
	if err != nil {
		return p, cfg, st, err
	}
	ref, _, _, err := o.reference(ctx, w)
	if err != nil {
		return p, cfg, st, err
	}
	if ref.Target.HostKeyFingerprint == "" {
		return p, cfg, st, incompatible("source_unverified")
	}
	p.work, p.ref = w, ref
	p.source = backup.Source{
		WorkloadID:      w.ID,
		ServerID:        w.ServerID,
		TemplateID:      w.TemplateID,
		WorkloadName:    w.Name,
		ServerName:      srv.Name,
		TemplateName:    w.TemplateName,
		Version:         *w.Deployed,
		Revision:        w.DeployedRevision,
		RunAs:           cfg.RunAs,
		RequiresRunning: cfg.RequiresRunning,
		ContainerAccess: cfg.ContainerAccess,
		EnvNames:        slices.Clone(cfg.EnvNames),
		CacheRoot:       srv.BackupCacheRoot,
		LocalStream:     srv.BackupLocalStream,
	}
	return p, cfg, st, nil
}

func (o *Operations) resolveBackup(ctx context.Context, workloadID string, checkSite bool) (publishedInputs, error) {
	var empty publishedInputs
	w, err := o.workloads.Get(ctx, workloadID)
	if err != nil {
		return empty, err
	}
	p, cfg, st, err := o.published(ctx, w)
	if err != nil {
		return empty, err
	}
	if cfg.ContainerAccess && w.Type != TypeDockerCompose {
		return empty, incompatible("source_unverified")
	}
	for _, key := range cfg.EnvNames {
		if backup.IsForbiddenEnvName(key) {
			return empty, projectConflict("env_forbidden")
		}
		if _, ok := p.work.Env[key]; !ok {
			return empty, projectConflict("missing_credentials")
		}
	}
	limits := o.limits()
	wlCfg, err := backup.LoadWorkloadBackupConfig(ctx, o.workloads.db, w.ID)
	if err != nil {
		return empty, err
	}
	eff := backup.ResolveEffectiveWorkloadBackupConfig(wlCfg, cfg, limits)
	if eff.CacheEnabled && p.source.CacheRoot == "" {
		return empty, incompatible("cache_root_unconfigured")
	}
	timeoutSec := eff.ExportTimeoutSec
	maxBytes := eff.MaxBytes
	chain, err := o.workloads.templates.Chain(ctx, w.TemplateID, *w.Deployed, *w.Deployed)
	if err != nil || len(chain) == 0 {
		return empty, incompatible("snapshot_missing")
	}
	scriptSHA := ""
	for _, entry := range chain[len(chain)-1].Entries {
		if entry.Path == backup.BackupScriptFile && entry.Type == "file" {
			scriptSHA = entry.SHA
			break
		}
	}
	if scriptSHA == "" {
		return empty, incompatible("script_missing")
	}
	p.backupScriptSHA = scriptSHA
	p.maxEntries = limits.MaxEntries
	p.source.TimeoutSec = timeoutSec
	p.source.MaxBytes = maxBytes
	p.source.Compression = eff.Compression
	p.source.CacheEnabled = eff.CacheEnabled
	p.source.ExportTimeoutSec = eff.ExportTimeoutSec
	p.source.ArchiveTimeoutSec = eff.ArchiveTimeoutSec
	p.source.ApprovalDigest = backupApproval(w, p.ref, st.SecurityConfigDigest, cfg)
	legacyDigest := backup.LegacyTemplateSecurityDigest(w.TemplateID, *w.Deployed, chain[len(chain)-1].Entries, p.legacyConfig)
	if p.legacyConfig.Enabled && legacyDigest != "" {
		p.legacyTemplateDigest = backupApproval(w, p.ref, legacyDigest, p.legacyConfig)
	}
	// An existing sealed attempt may use the old approval scope. Derive it
	// only from the recorded, verified root migration on the identical host
	// and trust fingerprint. This digest is never used for new backup jobs.
	var oldUser string
	var oldSudo bool
	err = o.workloads.db.QueryRowContext(ctx, `SELECT username,use_sudo FROM server_root_migrations WHERE server_id=? AND verified=1 AND host=? AND port=? AND managed_root=? AND fingerprint=? AND fingerprint<>''`, p.ref.Target.ServerID, p.ref.Target.Host, p.ref.Target.Port, p.ref.ManagedRoot, p.ref.Target.HostKeyFingerprint).Scan(&oldUser, &oldSudo)
	if err == nil {
		prior := p.ref
		prior.Target.Username = oldUser
		prior.Target.UseSudo = oldSudo
		p.legacyApprovalDigest = backupApproval(w, prior, st.SecurityConfigDigest, cfg)
		if p.legacyConfig.Enabled && legacyDigest != "" {
			p.legacyTemplateRootDigest = backupApproval(w, prior, legacyDigest, p.legacyConfig)
		}
	} else if !errors.Is(err, sql.ErrNoRows) {
		return empty, err
	}

	if checkSite || p.backfill {
		site, err := o.inspectHistory(ctx, p.work, true)
		if err != nil {
			return empty, err
		}
		if !restoredSiteMatches(p.work, site) ||
			cfg.RequiresRunning && site.Unit != "running" ||
			w.Type == TypeSystemdTimer && (site.ServiceState != "stopped" && site.ServiceState != "failed") {
			return empty, incompatible("source_unverified")
		}
		p.release = site.Release
		actual := entriesByPath(site.Entries)
		if data := actual[backup.BackupScriptFile]; data.Type != "file" || data.SHA != scriptSHA || data.Mode&0o022 != 0 {
			return empty, projectConflict("method_changed")
		}
	}
	return p, nil
}

func (o *Operations) BackupSource(ctx context.Context, workloadID string) (backup.Source, error) {
	p, err := o.resolveBackup(ctx, workloadID, true)
	return p.source, err
}

func (o *Operations) PlannedSource(ctx context.Context, workloadID string) (backup.Source, error) {
	p, err := o.resolveBackup(ctx, workloadID, false)
	return p.source, err
}

func backupApproval(w Workload, ref driver.WorkloadRef, securityDigest string, cfg backup.TemplateBackupConfig) string {
	return objectHash([]any{
		identity(w),
		destination(ref),
		ref.Target.HostKeyFingerprint,
		ref.Target.Username,
		ref.Target.UseSudo,
		ref.ComposeEngine,
		securityDigest,
		cfg.RunAs,
		cfg.ContainerAccess,
		cfg.EnvNames,
	})
}

type deploymentBackupImpact struct {
	Affected int                    `json:"affected_plans"`
	Plans    []deploymentBackupPlan `json:"plans"`
}

type deploymentBackupPlan struct {
	ID      string `json:"plan_id"`
	Name    string `json:"name"`
	Enabled bool   `json:"enabled"`
	Reason  string `json:"reason"`
}

func (o *Operations) deploymentImpact(ctx context.Context, w Workload, ref driver.WorkloadRef, target int64) (*deploymentBackupImpact, error) {
	rows, err := o.workloads.db.QueryContext(ctx, `SELECT p.id,p.name,p.enabled,m.member_json FROM backup_members m
		JOIN backup_plans p ON p.id=m.plan_id WHERE m.workload_id=? AND p.deleted_at IS NULL ORDER BY p.id`, w.ID)
	if err != nil {
		return nil, err
	}
	var plans []deploymentBackupPlan
	var sources []backup.Source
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
		plans = append(plans, plan)
		sources = append(sources, member.Source)
	}
	rows.Close()
	if err = rows.Err(); err != nil || len(plans) == 0 {
		return nil, err
	}
	if o.library == nil {
		return nil, nil
	}
	cfg, cfgErr := backup.LoadTemplateBackupConfig(ctx, o.workloads.db, w.TemplateID, o.limits())
	st, stErr := o.library.CheckTemplateVersion(ctx, w.TemplateID, target)
	var impact deploymentBackupImpact
	for i, plan := range plans {
		switch {
		case cfgErr != nil || stErr != nil || !st.HasBackupScript || ref.Target.HostKeyFingerprint == "":
			plan.Reason = "source_unverified"
		case st.Status != "available" || sources[i].ServerID != w.ServerID || sources[i].TemplateID != w.TemplateID:
			plan.Reason = "source_unverified"
		case slices.ContainsFunc(cfg.EnvNames, func(k string) bool { _, ok := w.Env[k]; return !ok }):
			plan.Reason = "missing_credentials"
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

func (o *Operations) BackupOptions(ctx context.Context, id string) (map[string]any, error) {
	w, err := o.workloads.Get(ctx, id)
	if err != nil {
		return nil, err
	}
	data := map[string]any{
		"workload_id":       id,
		"deployed_version":  w.Deployed,
		"deployed_revision": w.DeployedRevision,
		"supported":         false,
		"plans":             []string{},
	}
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
	p, cfg, st, err := o.published(ctx, w)
	if err != nil {
		data["config"] = cfg
		data["script_status"] = st
		data["reason"] = "source_unverified"
		if len(st.Reasons) > 0 {
			data["reason"] = st.Reasons[0]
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
	data["supported"] = true
	data["config"] = cfg
	data["script_status"] = st
	wlCfg, err := backup.LoadWorkloadBackupConfig(ctx, o.workloads.db, id)
	if err != nil {
		return nil, err
	}
	data["effective_config"] = backup.ResolveEffectiveWorkloadBackupConfig(wlCfg, cfg, o.limits())
	data["source"] = p.source
	return data, nil
}
