package artifact

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"errors"
	"strings"

	"github.com/kongshan4219/stackpier/internal/apperr"
)

type Blocker struct {
	Reason  string `json:"reason"`
	Message string `json:"message"`
}
type UploadPreview struct {
	Blockers []Blocker `json:"blockers"`
	Token    string    `json:"upload_token,omitempty"`
	Confirm  bool      `json:"requires_overwrite_confirmation"`
}
type reference struct {
	ID     string `json:"id"`
	Server string `json:"server_id"`
	Name   string `json:"name"`
	State  string `json:"observed_state"`
}
type DeletePreview struct {
	BackupImpact BackupImpact `json:"backup_impact"`
	ID           string       `json:"template_id,omitempty"`
	content      string
	indexed      bool
	Name         string      `json:"template_name"`
	Path         string      `json:"storage_path"`
	Missing      bool        `json:"directory_missing"`
	Count        *int        `json:"version_count"`
	Size         *int64      `json:"size_bytes"`
	Changed      *bool       `json:"has_unregistered_changes"`
	Workloads    []reference `json:"workloads"`
	Blockers     []Blocker   `json:"blockers"`
	Token        string      `json:"delete_token,omitempty"`
}

type BackupImpact struct {
	Records      int    `json:"retained_records"`
	Dependencies int    `json:"original_version_dependencies"`
	Plans        int    `json:"affected_plans"`
	Active       int    `json:"active_claims"`
	Restores     int    `json:"pending_restores"`
	Unretrieved  int    `json:"unretrieved"`
	Scope        string `json:"scope_digest"`
}

// The count alone cannot distinguish two different records during confirmation.
func templateBackupImpact(ctx context.Context, q scopeReader, id string) (BackupImpact, error) {
	var b BackupImpact
	var scope string
	err := q.QueryRowContext(ctx, `SELECT
 (SELECT count(*) FROM workload_backups WHERE template_id=?1 AND status<>'deleted'),
 (SELECT count(*) FROM workload_backups WHERE template_id=?1 AND status<>'deleted' AND content_mode='data'),
 (SELECT count(DISTINCT m.plan_id) FROM backup_members m JOIN workloads w ON w.id=m.workload_id JOIN backup_plans p ON p.id=m.plan_id WHERE w.template_id=?1 AND p.deleted_at IS NULL),
 (SELECT count(*) FROM backup_claims c JOIN workloads w ON w.id=c.workload_id WHERE w.template_id=?1),
 (SELECT count(*) FROM backup_restores WHERE template_id=?1 AND phase NOT IN ('consumed','abandoned')),
 (SELECT count(*) FROM backup_claims c JOIN workloads w ON w.id=c.workload_id WHERE w.template_id=?1 AND c.exporting=1),
 json_array(
 (SELECT json_group_array(json_array(id,version,manifest_digest,revision,status) ORDER BY id) FROM workload_backups WHERE template_id=?1 AND status<>'deleted'),
 (SELECT json_group_array(json_array(id,target_version,phase,revision) ORDER BY id) FROM backup_restores WHERE template_id=?1 AND phase NOT IN ('consumed','abandoned')),
 (SELECT json_group_array(json_array(p.id,p.revision) ORDER BY p.id) FROM backup_plans p WHERE p.deleted_at IS NULL AND p.id IN (SELECT m.plan_id FROM backup_members m JOIN workloads w ON w.id=m.workload_id WHERE w.template_id=?1)),
 (SELECT json_group_array(json_array(c.operation_id,c.reason) ORDER BY c.operation_id) FROM backup_claims c JOIN workloads w ON w.id=c.workload_id WHERE w.template_id=?1))`, id).Scan(&b.Records, &b.Dependencies, &b.Plans, &b.Active, &b.Restores, &b.Unretrieved, &scope)
	b.Scope = checksum([]byte(scope))
	return b, err
}

func (p *Projects) sign(action, name, hash string) string {
	mac := hmac.New(sha256.New, p.key[:])
	mac.Write([]byte(action + "\x00" + name + "\x00" + hash))
	return hash + "." + hex.EncodeToString(mac.Sum(nil))
}
func (p *Projects) verify(action, name, token, expected string) error {
	hash, _, ok := strings.Cut(token, ".")
	if !ok || len(hash) != 64 || subtle.ConstantTimeCompare([]byte(token), []byte(p.sign(action, name, hash))) != 1 {
		return invalid("invalid_token", action+"_token")
	}
	if token != expected {
		return stale()
	}
	return nil
}
func (p *Projects) preview(ctx context.Context, name string, deleting bool) (projectState, Project, []Blocker, error) {
	var state projectState
	blocks := []Blocker{}
	item, known, err := p.project(ctx, name)
	if err != nil {
		return state, item, nil, err
	}
	if item.Missing {
		if !known && deleting {
			return state, item, nil, missingProject()
		}
		if known && !deleting {
			blocks = append(blocks, Blocker{"directory_missing", "原项目目录缺失，不能用新上传替代。"})
		}
	} else {
		if item.Locked {
			blocks = append(blocks, Blocker{"locked", "模板已锁定，请由创建者在管理机上解除锁定。"})
		}
		state, err = p.inspect(ctx, name)
		if err != nil {
			var ae *apperr.AppError
			if !errors.As(err, &ae) {
				return state, item, nil, err
			}
			blocks = append(blocks, Blocker{reasonOf(err), "请检查工作目录、历史归属和快照完整性。"})
		}
	}
	if deleting && (!item.Verified || !known && state.History.latest() != nil) {
		blocks = append(blocks, Blocker{"relations_unverified", "部署关系待核实，暂时无法删除。"})
	}
	return state, item, blocks, nil
}
func (p *Projects) uploadPreview(ctx context.Context, name string) (UploadPreview, projectState, error) {
	if isID(name) {
		return UploadPreview{}, projectState{}, invalid("invalid_name", name)
	}
	state, item, blocks, err := p.preview(ctx, name, false)
	result := UploadPreview{Blockers: blocks, Confirm: state.changed()}
	if err == nil && len(blocks) == 0 {
		result.Token = p.sign("upload", name, fingerprint([]any{item.ID, state}))
	}
	return result, state, err
}
func (p *Projects) PreviewUpload(ctx context.Context, name string) (UploadPreview, error) {
	release, err := p.acquire(name)
	if err != nil {
		return UploadPreview{}, err
	}
	defer release()
	result, _, err := p.uploadPreview(ctx, name)
	return result, err
}
func (p *Projects) previewDelete(ctx context.Context, name string) (DeletePreview, error) {
	state, item, blocks, err := p.preview(ctx, name, true)
	result := DeletePreview{content: fingerprint(state), Name: item.Name, ID: item.ID, Path: p.dir(name), Missing: item.Missing, Blockers: blocks, Workloads: []reference{}}
	if err != nil {
		return result, err
	}
	result.indexed = item.indexed
	result.BackupImpact, err = templateBackupImpact(ctx, p.db, item.ID)
	if err != nil {
		return result, err
	}
	if !item.Missing && state.Work.ID != "" {
		count, size, changed := len(state.History.Versions), state.Work.Bytes+state.History.Bytes, state.changed()
		result.Count = &count
		result.Size = &size
		result.Changed = &changed
	}
	rows, err := p.db.QueryContext(ctx, "SELECT id,server_id,name,observed_state FROM workloads WHERE template_id=? ORDER BY id", item.ID)
	if err != nil {
		return result, err
	}
	for rows.Next() {
		var ref reference
		if err = rows.Scan(&ref.ID, &ref.Server, &ref.Name, &ref.State); err != nil {
			rows.Close()
			return result, err
		}
		result.Workloads = append(result.Workloads, ref)
	}
	rows.Close()
	if err = rows.Err(); err != nil {
		return result, err
	}
	if len(result.Workloads) > 0 {
		result.Blockers = append(result.Blockers, Blocker{"template_in_use", "仍有工作负载引用此模板，请先核对关联实例。"})
	}
	var active bool
	err = p.db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM tasks WHERE template_id=? AND status IN ('running','pending'))
 OR EXISTS(SELECT 1 FROM task_version_refs WHERE template_id=?) OR EXISTS(SELECT 1 FROM recovery_version_refs WHERE template_id=?)`, item.ID, item.ID, item.ID).Scan(&active)
	if err != nil {
		return result, err
	}
	if active {
		result.Blockers = append(result.Blockers, Blocker{"task_active", "存在在途任务或未完成的恢复。"})
	}
	if len(result.Blockers) == 0 {
		result.Token = p.sign("delete", name, fingerprint([]any{result, state, item.ID, item.Latest}))
	}
	return result, nil
}
func (p *Projects) PreviewDelete(ctx context.Context, name string) (DeletePreview, error) {
	release, err := p.acquire(name)
	if err != nil {
		return DeletePreview{}, err
	}
	defer release()
	return p.previewDelete(ctx, name)
}
func (p *Projects) DeleteTemplate(ctx context.Context, name, confirm, token string) error {

	release, err := p.acquire(name)
	if err != nil {
		return err
	}
	defer release()
	result, err := p.previewDelete(ctx, name)
	if err != nil {
		return err
	}
	if result.Name != confirm {
		return invalid("name_mismatch", "confirm_template_name")
	}
	if err = p.verify("delete", name, token, result.Token); err != nil {
		return err
	}
	return p.deleteProject(ctx, result)
}
