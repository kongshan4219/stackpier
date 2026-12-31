package workload

import (
	"context"
	"database/sql"
	"errors"
	"path"
	"strings"

	"github.com/google/uuid"

	"github.com/kongshan4219/stackpier/internal/apperr"
	"github.com/kongshan4219/stackpier/internal/artifact"
	"github.com/kongshan4219/stackpier/internal/backup"
	"github.com/kongshan4219/stackpier/internal/workload/driver"
)

type InitialBackup struct {
	ID             string `json:"id,omitempty"`
	BackupID       string `json:"backup_id"`
	Target         int64  `json:"target_version"`
	RestoreMode    string `json:"restore_mode,omitempty"`   // script | extract
	ExtractSubdir  string `json:"extract_subdir,omitempty"` // required when restore_mode == "extract"
	ApprovalDigest string `json:"approval_digest,omitempty"`
	Phase          string `json:"phase,omitempty"`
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

func validExtractSubdir(sub string) bool {
	if sub == "" || strings.HasPrefix(sub, "/") || strings.Contains(sub, "\\") {
		return false
	}
	for _, seg := range strings.Split(sub, "/") {
		if seg == "" || seg == "." || seg == ".." {
			return false
		}
		for _, r := range seg {
			if r < 0x20 || r == 0x7f {
				return false
			}
		}
	}
	return path.Clean(sub) == sub
}

type draftBinding struct {
	changed        bool
	versions       []artifact.Version
	digest         string
	restoreMode    string
	extractSubdir  string
	approvalDigest string
}

func (s *Service) backupCheck(ctx context.Context, id string) error {
	if s.backupLibrary == nil {
		return incompatible("source_unverified")
	}
	if err := s.backupLibrary.Ready(); err != nil {
		return err
	}
	r, err := s.backupLibrary.Record(ctx, id)
	if err != nil {
		return err
	}
	if r.Status != "available" || len(r.Objects) == 0 {
		return incompatible("source_unverified")
	}
	return nil
}

func (s *Service) restoreScriptBinding(ctx context.Context, templateID string, version int64, boundDigest *string) (string, error) {
	st, err := s.backupLibrary.CheckTemplateVersion(ctx, templateID, version)
	if err != nil {
		return "", err
	}
	if !st.HasRestoreScript {
		return "", incompatible("restore_script_missing")
	}
	if st.Status != "available" {
		reason := "source_unverified"
		if len(st.Reasons) > 0 {
			reason = st.Reasons[0]
		}
		return "", projectConflict(reason)
	}
	if boundDigest != nil && st.SecurityConfigDigest != *boundDigest {
		return "", projectConflict("preview_stale")
	}
	return st.SecurityConfigDigest, nil
}

func (s *Service) planDraftBinding(ctx context.Context, w Workload, chain []artifact.Version, changed bool) (draftBinding, error) {
	b := draftBinding{changed: changed, versions: chain}
	if w.restoreTarget() > 0 && w.InitialBackup.Phase != "" && w.InitialBackup.Phase != "bound" {
		return b, projectConflict("result_unknown")
	}
	if !changed || w.InitialBackup == nil {
		return b, nil
	}
	if err := backup.EnsureActiveV2(ctx, s.db); err != nil {
		return b, err
	}
	in := w.InitialBackup
	var tmplID string
	err := s.db.QueryRowContext(ctx, `SELECT template_id,manifest_digest FROM workload_backups WHERE id=? AND status='available'`, in.BackupID).Scan(&tmplID, &b.digest)
	if err != nil {
		return b, incompatible("source_unverified")
	}
	if tmplID != w.TemplateID {
		return b, incompatible("template_mismatch")
	}
	if err = s.backupCheck(ctx, in.BackupID); err != nil {
		return b, err
	}
	mode := strings.TrimSpace(in.RestoreMode)
	if mode == "" {
		mode = "script"
	}
	if mode != "script" && mode != "extract" {
		return b, validationError("initial_backup.restore_mode", "invalid_value", "恢复模式仅支持 script 或 extract")
	}
	b.restoreMode = mode
	if mode == "extract" {
		if !validExtractSubdir(in.ExtractSubdir) {
			return b, validationError("initial_backup.extract_subdir", "invalid_value", "请指定项目目录内不存在的相对子目录")
		}
		topDir := top(in.ExtractSubdir)
		for _, e := range chain[len(chain)-1].Entries {
			if top(e.Path) == topDir {
				return b, projectConflict("unsafe_target")
			}
		}
		b.extractSubdir = in.ExtractSubdir
		return b, nil
	}
	b.approvalDigest, err = s.restoreScriptBinding(ctx, w.TemplateID, in.Target, nil)
	return b, err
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
	binding := objectHash([]any{id, w.ID, w.ServerID, in.BackupID, in.Target, w.TemplateID, b.restoreMode, b.extractSubdir, b.approvalDigest, b.digest})
	res, err := tx.ExecContext(ctx, `INSERT INTO backup_restores(id,workload_id,backup_id,template_id,target_version,restore_mode,extract_subdir,approval_digest,manifest_digest,phase,binding_digest,created_at)
    SELECT ?,?,?,?,?,?,?,?,?,'bound',?,? FROM workload_backups WHERE id=? AND manifest_digest=? AND status='available'`,
		id, w.ID, in.BackupID, w.TemplateID, in.Target, b.restoreMode, b.extractSubdir, b.approvalDigest, b.digest, binding, now, in.BackupID, b.digest)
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
	ManifestDigest  string   `json:"manifest_digest"`
	Bytes           int64    `json:"size_bytes"`
	Source          string   `json:"source_kind"`
	EnvironmentRisk bool     `json:"cross_environment"`
	Credentials     []string `json:"missing_credentials"`
	Checks          []string `json:"checks"`
	BindingDigest   string   `json:"binding_digest"`
}

func (s *Service) restorePreview(ctx context.Context, w Workload, p *syncPlan, site driver.Site) error {
	if w.restoreTarget() == 0 {
		return nil
	}
	in := w.InitialBackup
	v := &restorePreview{InitialBackup: *in, Credentials: []string{}, Checks: []string{}}
	var server string
	err := s.db.QueryRowContext(ctx, `SELECT r.restore_mode,r.extract_subdir,r.approval_digest,r.binding_digest,r.manifest_digest,b.size_bytes,b.source_kind,coalesce(b.server_id,'')
        FROM backup_restores r JOIN workload_backups b ON b.id=r.backup_id AND r.manifest_digest=b.manifest_digest
        WHERE r.id=? AND r.workload_id=? AND r.template_id=? AND r.phase=? AND b.status='available'`,
		in.ID, w.ID, w.TemplateID, in.Phase).Scan(&v.RestoreMode, &v.ExtractSubdir, &v.ApprovalDigest, &v.BindingDigest, &v.ManifestDigest, &v.Bytes, &v.Source, &server)
	if err != nil {
		return projectConflict("source_unverified")
	}
	v.EnvironmentRisk = server != w.ServerID
	p.Preview.Restore = v
	p.Scope["0/restore/binding"] = v.BindingDigest
	if in.Phase != "bound" {
		return projectConflict("result_unknown")
	}
	if p.Preview.Target != in.Target {
		return stalePreview()
	}
	if err = s.backupCheck(ctx, in.BackupID); err != nil {
		return err
	}
	if v.RestoreMode == "script" {
		_, err = s.restoreScriptBinding(ctx, w.TemplateID, in.Target, &v.ApprovalDigest)
		return err
	}
	if v.RestoreMode == "extract" {
		if !validExtractSubdir(v.ExtractSubdir) {
			return projectConflict("unsafe_target")
		}
		targetTop := top(v.ExtractSubdir)
		for _, entry := range site.Entries {
			if entry.Path == v.ExtractSubdir || top(entry.Path) == targetTop {
				return projectConflict("unsafe_target")
			}
		}
	}
	return nil
}

type restoreCandidate struct {
	TemplateID            string `json:"template_id"`
	TargetVersion         int64  `json:"target_version"`
	SupportsScriptRestore bool   `json:"supports_script_restore"`
	SupportsExtract       bool   `json:"supports_extract_restore"`
	ScriptStatus          string `json:"script_status"`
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
	options := map[string]any{
		"template_id":          record.TemplateID,
		"version":              record.Version,
		"snapshot_available":   false,
		"candidates":           candidates,
		"missing_dependencies": []string{},
	}
	if record.Status != "available" || len(record.Objects) == 0 {
		options["reason"] = "source_unverified"
		return options, nil
	}
	list, err := o.workloads.templates.Versions(ctx, record.TemplateID, 0)
	if err != nil {
		options["reason"] = "snapshot_missing"
		return options, nil
	}
	for _, v := range list.([]artifact.VersionInfo) {
		if v.State != "complete" {
			break
		}
		st, err := o.library.CheckTemplateVersion(ctx, record.TemplateID, v.Number)
		if err != nil {
			continue
		}
		if v.Number == record.Version {
			options["snapshot_available"] = true
			options["recommended_version"] = v.Number
			options["recommendation"] = "original_version"
		}
		scriptStatus := st.Status
		if scriptStatus == "available" && !st.HasRestoreScript {
			scriptStatus = "unavailable"
		}
		candidates = append(candidates, restoreCandidate{
			TemplateID:            record.TemplateID,
			TargetVersion:         v.Number,
			SupportsScriptRestore: st.HasRestoreScript && st.Status == "available",
			SupportsExtract:       true,
			ScriptStatus:          scriptStatus,
		})
	}
	options["candidates"] = candidates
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
	var records, plans, active, unretrieved int
	var recordsScope string
	err := db.QueryRowContext(ctx, `SELECT
        (SELECT count(*) FROM workload_backups WHERE workload_id=?1 AND status<>'deleted'),
        (SELECT count(*) FROM backup_members WHERE workload_id=?1),
        (SELECT count(*) FROM backup_claims WHERE workload_id=?1),
        (SELECT count(*) FROM backup_claims WHERE workload_id=?1 AND exporting=1),
        (SELECT json_group_array(id ORDER BY id) FROM workload_backups WHERE workload_id=?1 AND status<>'deleted')||
        (SELECT json_group_array(plan_id ORDER BY plan_id) FROM backup_members WHERE workload_id=?1)`, id).Scan(&records, &plans, &active, &unretrieved, &recordsScope)
	if err != nil {
		return nil, err
	}
	impact := map[string]any{"retained_records": records, "affected_plans": plans, "active_claims": active, "unretrieved": unretrieved, "scope_digest": digest(recordsScope)}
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
