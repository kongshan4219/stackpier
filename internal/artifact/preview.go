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
	content   string
	indexed   bool
	Name      string      `json:"template_name"`
	Path      string      `json:"storage_path"`
	Missing   bool        `json:"directory_missing"`
	Count     *int        `json:"version_count"`
	Size      *int64      `json:"size_bytes"`
	Changed   *bool       `json:"has_unregistered_changes"`
	Workloads []reference `json:"workloads"`
	Blockers  []Blocker   `json:"blockers"`
	Token     string      `json:"delete_token,omitempty"`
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
	result := DeletePreview{content: fingerprint(state), Name: name, Path: p.dir(name), Missing: item.Missing, Blockers: blocks, Workloads: []reference{}}
	if err != nil {
		return result, err
	}
	result.indexed = item.indexed
	if !item.Missing && state.Work.ID != "" {
		count, size, changed := len(state.History.Versions), state.Work.Bytes+state.History.Bytes, state.changed()
		result.Count = &count
		result.Size = &size
		result.Changed = &changed
	}
	rows, err := p.db.QueryContext(ctx, "SELECT id,server_id,name,observed_state FROM workloads WHERE template_name=? ORDER BY id", name)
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
	err = p.db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM tasks WHERE template_name=? AND status IN ('running','pending'))
 OR EXISTS(SELECT 1 FROM task_version_refs WHERE template_name=?) OR EXISTS(SELECT 1 FROM recovery_version_refs WHERE template_name=?)`, name, name, name).Scan(&active)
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
	if name != confirm {
		return invalid("name_mismatch", "confirm_template_name")
	}
	release, err := p.acquire(name)
	if err != nil {
		return err
	}
	defer release()
	result, err := p.previewDelete(ctx, name)
	if err != nil {
		return err
	}
	if err = p.verify("delete", name, token, result.Token); err != nil {
		return err
	}
	return p.deleteProject(ctx, result)
}
