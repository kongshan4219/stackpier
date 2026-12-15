package workload

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"maps"
	"slices"
	"strings"

	"github.com/google/uuid"

	"github.com/kongshan4219/stackpier/internal/apperr"
	"github.com/kongshan4219/stackpier/internal/artifact"
	"github.com/kongshan4219/stackpier/internal/backup"
	"github.com/kongshan4219/stackpier/internal/workload/driver"
)

type InitialBackup struct {
	ID        string `json:"id,omitempty"`
	BackupID  string `json:"backup_id"`
	Target    int64  `json:"target_version"`
	ProfileID string `json:"restore_profile_id"`
	Phase     string `json:"phase,omitempty"`
}

func (w Workload) restoreTarget() int64 {
	if w.InitialBackup != nil && w.InitialBackup.Phase != "consumed" {
		return w.InitialBackup.Target
	}
	return 0
}

func (w Workload) restoreAbandoned() bool {
	return w.InitialBackup != nil && w.InitialBackup.Phase == "abandoned"
}

func incompatible(reason string) error {
	return apperr.New(422, "BACKUP_INCOMPATIBLE", "无法核实备份与所选版本的兼容性", map[string]any{"reason": reason})
}

type restoreQuery interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
}

func checkBackupClaim(ctx context.Context, db restoreQuery, id string) error {
	var op string
	err := db.QueryRowContext(ctx, "SELECT operation_id FROM backup_claims WHERE workload_id=?", id).Scan(&op)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	return busy(op)
}

func (s *Service) applyDisasterConfig(ctx context.Context, fields *map[string]json.RawMessage) error {
	in := *fields
	var source string
	var selection InitialBackup
	if raw, ok := in["initial_backup"]; ok {
		var obj map[string]json.RawMessage
		if json.Unmarshal(raw, &obj) != nil || len(obj) != 3 || json.Unmarshal(raw, &selection) != nil || selection.BackupID == "" || selection.Target < 1 || selection.ProfileID == "" {
			return validationError("initial_backup", "invalid_value", "请指定备份、兼容版本和恢复方式")
		}
	}
	if raw, ok := in["config_source"]; !ok {
		return nil
	} else if json.Unmarshal(raw, &source) != nil || source != "disaster" || selection.BackupID == "" || in["env_json"] != nil || in["spec_json"] != nil {
		return validationError("config_source", "invalid_value", "请先核实灾备配置来源")
	}
	if s.disasterInput == nil {
		return incompatible("source_unverified")
	}
	spec, env, err := s.disasterInput(ctx, selection.BackupID)
	if err != nil {
		return err
	}
	out := maps.Clone(in)
	delete(out, "config_source")
	out["spec_json"] = spec
	out["env_json"], _ = json.Marshal(env)
	*fields = out
	return nil
}

type draftBinding struct {
	changed  bool
	versions []artifact.Version
	digest   string
	profile  backup.RestoreProfile
}

func (s *Service) planDraftBinding(ctx context.Context, w Workload, chain []artifact.Version, changed bool) (draftBinding, error) {
	b := draftBinding{changed: changed, versions: chain}
	if w.restoreTarget() > 0 && w.InitialBackup.Phase != "" && w.InitialBackup.Phase != "bound" {
		return b, projectConflict("result_unknown")
	}
	if !changed || w.InitialBackup == nil {
		return b, nil
	}
	in := w.InitialBackup
	var id, format string
	var version int
	err := s.db.QueryRowContext(ctx, `SELECT template_id,format,format_version,manifest_digest FROM workload_backups WHERE id=? AND status='available'`, in.BackupID).Scan(&id, &format, &version, &b.digest)
	if err != nil {
		return b, incompatible("source_unverified")
	}
	if id != w.TemplateID {
		var ok bool
		if err = s.db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM backup_recovered_templates WHERE backup_id=? AND template_id=? AND manifest_digest=?)`, in.BackupID, w.TemplateID, b.digest).Scan(&ok); err != nil || !ok {
			return b, incompatible("format_mismatch")
		}
	}
	def, err := backup.ReadDefinition(ctx, s.db, s.templates, w.TemplateID, in.Target)
	if err != nil || !def.Valid || !def.Enabled {
		return b, incompatible("snapshot_missing")
	}
	for _, profile := range def.RestoreProfiles {
		if profile.ID == in.ProfileID && slices.Contains(profile.WorkloadTypes, w.Type) && profile.FormatID == format && profile.FormatVersion == version {
			b.profile = profile
			if s.backupCheck != nil {
				err = s.backupCheck(ctx, in.BackupID)
			}
			return b, err
		}
	}
	return b, incompatible("format_mismatch")
}

func (b draftBinding) save(ctx context.Context, tx *sql.Tx, w Workload, now string) error {
	if !b.changed {
		return nil
	}
	var safe bool
	err := tx.QueryRowContext(ctx, `SELECT remote_touched=0 AND deployed_revision=0 AND coalesce(json_extract(runtime_json,'$.Intent'),'')=''
        AND NOT EXISTS(SELECT 1 FROM backup_restores WHERE workload_id=? AND phase<>'bound') FROM workloads WHERE id=?`, w.ID, w.ID).Scan(&safe)
	if err != nil {
		return err
	}
	if !safe {
		return projectConflict("restore_consumed")
	}
	if _, err = tx.ExecContext(ctx, `DELETE FROM backup_refs WHERE holder_kind='restore' AND holder_id IN(SELECT id FROM backup_restores WHERE workload_id=?)`, w.ID); err != nil {
		return err
	}
	if _, err = tx.ExecContext(ctx, "DELETE FROM backup_restores WHERE workload_id=?", w.ID); err != nil {
		return err
	}
	in := w.InitialBackup
	if in == nil {
		return nil
	}
	id := uuid.NewString()
	profile, _ := json.Marshal(b.profile)
	binding := objectHash([]any{id, w.ID, w.ServerID, in, w.TemplateID, b.profile, b.digest})
	res, err := tx.ExecContext(ctx, `INSERT INTO backup_restores(id,workload_id,backup_id,template_id,target_version,restore_profile_id,phase,profile_json,manifest_digest,binding_digest,created_at)
    SELECT ?,?,?,?,?,?,'bound',?,?,?,? FROM workload_backups WHERE id=? AND manifest_digest=? AND status='available'`, id, w.ID, in.BackupID, w.TemplateID, in.Target, in.ProfileID, string(profile), b.digest, binding, now, in.BackupID, b.digest)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n != 1 {
		return stalePreview()
	}
	for _, v := range b.versions {
		res, err = tx.ExecContext(ctx, `INSERT INTO backup_refs(holder_kind,holder_id,backup_id,template_id,version)
           SELECT 'restore',?,?,template_id,version FROM template_versions WHERE template_id=? AND version=? AND state='complete'`, id, in.BackupID, w.TemplateID, v.Number)
		if err != nil {
			return err
		}
		if n, _ := res.RowsAffected(); n != 1 {
			return incompatible("snapshot_missing")
		}
	}
	return nil
}

type restorePreview struct {
	InitialBackup
	TargetPath      string                `json:"target"`
	Profile         backup.RestoreProfile `json:"profile"`
	Format          string                `json:"format_id"`
	ManifestDigest  string                `json:"manifest_digest"`
	Bytes           int64                 `json:"size_bytes"`
	Source          string                `json:"source_kind"`
	EnvironmentRisk bool                  `json:"cross_environment"`
	Credentials     []string              `json:"missing_credentials"`
	Checks          []string              `json:"checks"`
	BindingDigest   string                `json:"binding_digest"`
}

func (s *Service) restorePreview(ctx context.Context, w Workload, p *syncPlan, site driver.Site) error {
	if w.restoreTarget() == 0 {
		return nil
	}
	in := w.InitialBackup
	v := &restorePreview{InitialBackup: *in, Credentials: []string{}, Checks: []string{}}
	var profile, server string
	err := s.db.QueryRowContext(ctx, `SELECT r.profile_json,r.binding_digest,r.manifest_digest,b.size_bytes,b.source_kind,coalesce(b.server_id,''),b.format
        FROM backup_restores r JOIN workload_backups b ON b.id=r.backup_id AND r.manifest_digest=b.manifest_digest
        WHERE r.id=? AND r.workload_id=? AND r.template_id=? AND r.phase=? AND b.status='available'`, in.ID, w.ID, w.TemplateID, in.Phase).Scan(&profile, &v.BindingDigest, &v.ManifestDigest, &v.Bytes, &v.Source, &server, &v.Format)
	if err != nil || json.Unmarshal([]byte(profile), &v.Profile) != nil {
		return projectConflict("source_unverified")
	}
	v.EnvironmentRisk = server != w.ServerID
	v.TargetPath = v.Profile.Target
	v.Checks = v.Profile.RequiredChecks()
	p.Preview.Restore = v
	p.Scope["0/restore/binding"] = v.BindingDigest
	switch in.Phase {
	case "bound", "preparing", "write_intent", "written":
	default:
		return projectConflict("result_unknown")
	}
	if p.Preview.Target != in.Target {
		return stalePreview()
	}
	if s.backupCheck != nil {
		if err = s.backupCheck(ctx, in.BackupID); err != nil {
			return err
		}
	}
	if in.Phase == "bound" {
		for _, entry := range site.Entries {
			if top(entry.Path) == v.Profile.Target || v.Format == "mysql-full-sql" && top(entry.Path) == "data" {
				return projectConflict("unsafe_target")
			}
		}
	}
	if v.Format == "mysql-full-sql" {
		if p.Compose == nil {
			return projectConflict("unsafe_target")
		}
		var sqlService, dataService string
		for _, b := range p.Compose.Binds {
			if b.Source == "sql" && b.ReadOnly && b.Target == "/docker-entrypoint-initdb.d" {
				sqlService = b.Service
			}
			if b.Source == "data" && !b.ReadOnly && b.Target == "/var/lib/mysql" {
				dataService = b.Service
			}
			if strings.HasPrefix(b.Source, "sql/") || b.Source == "sql" && !b.ReadOnly {
				return projectConflict("unsafe_target")
			}
		}
		if sqlService == "" || sqlService != dataService {
			return projectConflict("unsafe_target")
		}
	}
	return nil
}

type restoreCandidate struct {
	backup.RestoreProfile
	TemplateID    string `json:"template_id"`
	TargetVersion int64  `json:"target_version"`
	ProfileID     string `json:"restore_profile_id"`
}

func (o *Operations) RestoreOptions(ctx context.Context, id string) (map[string]any, error) {
	if err := o.library.Ready(); err != nil {
		return nil, err
	}
	record, err := o.library.Record(ctx, id)
	if err != nil {
		return nil, err
	}
	candidates := []restoreCandidate{}
	options := map[string]any{"template_id": record.TemplateID, "version": record.Version, "format_id": record.FormatID, "format_version": record.FormatVersion, "snapshot_available": false, "candidates": candidates, "config_source": record.ContentMode, "missing_dependencies": []string{}}
	if record.Status != "available" || len(record.Objects) == 0 {
		options["reason"] = "source_unverified"
		return options, nil
	}
	rows, err := o.workloads.db.QueryContext(ctx, `SELECT t.template_id,t.latest_version FROM project_templates t WHERE
        t.directory_missing=0 AND t.latest_version IS NOT NULL AND (t.template_id=? OR t.template_id IN(SELECT template_id FROM backup_recovered_templates WHERE backup_id=? AND manifest_digest=?)) ORDER BY t.template_id`, record.TemplateID, record.ID, record.ManifestDigest)
	if err != nil {
		return nil, err
	}
	var templates []string
	for rows.Next() {
		var key string
		var version int64
		if err = rows.Scan(&key, &version); err != nil {
			rows.Close()
			return nil, err
		}
		templates = append(templates, key)
	}
	rows.Close()
	if err = rows.Err(); err != nil {
		return nil, err
	}
	for _, templateID := range templates {
		list, err := o.workloads.templates.Versions(ctx, templateID, 0)
		if err != nil {
			continue
		}
		for _, v := range list.([]artifact.VersionInfo) {
			if v.State != "complete" {
				break
			}
			d, err := o.Definition(ctx, templateID, v.Number)
			if templateID == record.TemplateID && v.Number == record.Version {
				options["snapshot_available"] = true
			}
			if err != nil || !d.Enabled {
				continue
			}
			for _, p := range d.RestoreProfiles {
				if p.FormatID != record.FormatID || p.FormatVersion != record.FormatVersion {
					continue
				}
				candidates = append(candidates, restoreCandidate{p, templateID, v.Number, p.ID})
				if templateID == record.TemplateID && v.Number == record.Version {
					options["recommended_version"] = v.Number
					options["recommendation"] = "original_version"
				}
			}
		}
	}
	options["candidates"] = candidates
	if len(candidates) == 0 {
		options["reason"] = "format_mismatch"
	}
	if options["snapshot_available"] == false {
		options["reason"] = "snapshot_missing"
	}
	return options, nil
}

func (o *Operations) RemovePreview(ctx context.Context, id string) (map[string]any, error) {
	w, err := o.workloads.Get(ctx, id)
	if err != nil {
		return nil, err
	}
	return removePreview(ctx, o.workloads.db, w)
}

func removePreview(ctx context.Context, db restoreQuery, w Workload) (map[string]any, error) {
	id := w.ID
	var records, plans, active, unretrieved, dependencies int
	var recordsScope string
	err := db.QueryRowContext(ctx, `SELECT
        (SELECT count(*) FROM workload_backups WHERE workload_id=?1 AND status<>'deleted'),
        (SELECT count(*) FROM backup_members WHERE workload_id=?1),
        (SELECT count(*) FROM backup_claims WHERE workload_id=?1),
        (SELECT count(*) FROM backup_claims WHERE workload_id=?1 AND exporting=1),
        (SELECT count(*) FROM workload_backups WHERE workload_id=?1 AND status<>'deleted' AND content_mode='data'),
        (SELECT json_group_array(id ORDER BY id) FROM workload_backups WHERE workload_id=?1 AND status<>'deleted')||
        (SELECT json_group_array(plan_id ORDER BY plan_id) FROM backup_members WHERE workload_id=?1)`, id).Scan(&records, &plans, &active, &unretrieved, &dependencies, &recordsScope)
	if err != nil {
		return nil, err
	}
	impact := map[string]any{"retained_records": records, "affected_plans": plans, "active_claims": active, "unretrieved": unretrieved, "original_version_dependencies": dependencies, "scope_digest": digest(recordsScope)}
	if w.InitialBackup != nil {
		impact["initial_backup"] = w.InitialBackup
	}
	scope := map[string]any{"workload_id": id, "remove_mode": "full", "revision": w.ConfigRevision, "backup_impact": impact}
	var blockers []map[string]any
	if active > 0 {
		blockers = append(blockers, map[string]any{"reason": "backup_in_use"})
	}
	result := backup.Preview("remove", scope, blockers, nil)
	result["backup_impact"] = impact
	result["requires_confirmation"] = records > 0 || plans > 0 || w.InitialBackup != nil
	return result, nil
}
