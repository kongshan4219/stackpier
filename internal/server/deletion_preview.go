package server

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"strings"

	"github.com/kongshan4219/stackpier/internal/apperr"
)

type DeleteConfirmation struct {
	Name      string `json:"confirm_server_name"`
	Token     string `json:"delete_token"`
	Destroyed *bool  `json:"confirm_original_server_destroyed"`
	Abandon   bool   `json:"confirm_abandon_backups,omitempty"`
}
type deletionWorkload struct {
	ID       string `json:"workload_id"`
	Name     string `json:"name"`
	Slug     string `json:"slug"`
	Kind     string `json:"type"`
	Template string `json:"template_name"`
	Revision int    `json:"config_revision"`
	Observed string `json:"observed_state"`
	Deployed *int64 `json:"deployed_version"`
	Synced   *int64 `json:"synced_version"`
	Remote   bool   `json:"requires_uninstall"`
	Removed  bool   `json:"uninstalled"`
}
type DeletePreview struct {
	Backups   serverBackupImpact  `json:"backup_impact"`
	ID        string              `json:"server_id"`
	Name      string              `json:"name"`
	Host      string              `json:"host"`
	Port      int                 `json:"port"`
	Workloads []deletionWorkload  `json:"workloads"`
	Source    string              `json:"state_source"`
	Templates []string            `json:"template_names"`
	Data      []string            `json:"data_to_delete"`
	Retained  []string            `json:"retained_resources"`
	Active    []string         `json:"active_tasks"`
	Blockers  []map[string]any `json:"blockers"`
	Token     string           `json:"delete_token,omitempty"`
}

const busyMessage = "服务器正在执行其他操作，请稍后重新预览"

func deletionBusy() error {
	return apperr.New(409, apperr.CodeConflict, busyMessage, map[string]string{"reason": "server_busy"})
}

// Observations and task admissions may overlap. Only whole-server removal
// needs exclusive access, including against already dispatched observations.
func (r *Repository) Observe(ctx context.Context, id string) (func(), error) {
	if ctx != nil && ctx.Err() != nil {
		return nil, ctx.Err()
	}
	g := &r.operations
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.deleting[id] {
		return nil, deletionBusy()
	}
	if g.readers == nil {
		g.readers = make(map[string]int)
	}
	g.readers[id]++
	return func() {
		g.mu.Lock()
		defer g.mu.Unlock()
		g.readers[id]--
		if g.readers[id] == 0 {
			delete(g.readers, id)
		}
	}, nil
}

// Call with g.mu held. A preview only observes this state. Admission must
// check it again under the same lock that reserves the server.
func (g *operationGates) deletionBlockedLocked(id string) bool {
	return g.deleting[id] || g.byID[id] != nil || g.readers[id] > 0
}

func (r *Repository) beginDeletion(id string) (func(), error) {
	g := &r.operations
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.deletionBlockedLocked(id) {
		return nil, deletionBusy()
	}
	if g.deleting == nil {
		g.deleting = make(map[string]bool)
	}
	g.deleting[id] = true
	return func() { g.mu.Lock(); delete(g.deleting, id); g.mu.Unlock() }, nil
}

func (d *Deletions) signature(id, scope string) string {
	m := hmac.New(sha256.New, d.key[:])
	m.Write([]byte("server-delete/" + id + "/" + scope))
	return hex.EncodeToString(m.Sum(nil))
}

func (d *Deletions) Preview(ctx context.Context, id string) (DeletePreview, error) {
	tx, err := d.repo.db.BeginTx(ctx, nil)
	if err != nil {
		return DeletePreview{}, err
	}
	defer tx.Rollback()
	p, err := d.preview(ctx, tx, id)
	if err != nil || len(p.Blockers) != 0 {
		return p, err
	}
	g := &d.repo.operations
	g.mu.Lock()
	busy := g.deletionBlockedLocked(id)
	g.mu.Unlock()
	if busy {
		p.Token = ""
		p.Blockers = append(p.Blockers, map[string]any{"reason": "server_busy", "message": busyMessage})
	}
	return p, nil
}
func (d *Deletions) preview(ctx context.Context, tx *sql.Tx, id string) (DeletePreview, error) {
	p := DeletePreview{ID: id, Workloads: []deletionWorkload{}, Source: "records", Templates: []string{}, Active: []string{}, Blockers: []map[string]any{},
		Data:     []string{"服务器信息和凭据", "工作负载、实例目录和运行数据", "部署记录和任务历史", "监控样本和卷记录"},
		Retained: []string{"项目模板及其历史版本", "所有 Docker 卷", "外部挂载来源", "Docker 镜像"}}
	var endpoint, history string
	var running bool
	err := tx.QueryRowContext(ctx, `SELECT name,host,port,json_array(managed_root,username,host_key_fingerprint,use_sudo),
 json_array((SELECT count(*) FROM tasks WHERE server_id=s.id),(SELECT count(*) FROM server_deletions WHERE server_id=s.id),
 (SELECT count(*) FROM docker_volumes WHERE server_id=s.id)),
 EXISTS(SELECT 1 FROM server_deletions WHERE server_id=s.id AND status='running') FROM servers s WHERE id=?`, id).Scan(&p.Name, &p.Host, &p.Port, &endpoint, &history, &running)
	if errors.Is(err, sql.ErrNoRows) {
		return p, notFoundError(id)
	}
	if err != nil {
		return p, err
	}
	rows, err := tx.QueryContext(ctx, `SELECT id,name,slug,type,(SELECT template_name FROM project_templates WHERE template_id=workloads.template_id),config_revision,observed_state,deployed_version,synced_version,
 remote_touched<>0 OR deployed_version IS NOT NULL OR coalesce(json_extract(runtime_json,'$.Intent'),'')<>'',
 coalesce(json_extract(runtime_json,'$.Removed'),0), json_array(deployed_revision,compose_endpoint,compose_engine_id,json_extract(runtime_json,'$.ReleaseHash'),json_extract(runtime_json,'$.PlanHash'))
 FROM workloads WHERE server_id=? ORDER BY slug,id`, id)
	if err != nil {
		return p, err
	}
	seen := map[string]bool{}
	var proofs []string
	for rows.Next() {
		var w deletionWorkload
		var proof string
		if err = rows.Scan(&w.ID, &w.Name, &w.Slug, &w.Kind, &w.Template, &w.Revision, &w.Observed, &w.Deployed, &w.Synced, &w.Remote, &w.Removed, &proof); err != nil {
			rows.Close()
			return p, err
		}
		p.Workloads = append(p.Workloads, w)
		proofs = append(proofs, proof)
		if !seen[w.Template] {
			p.Templates = append(p.Templates, w.Template)
			seen[w.Template] = true
		}
	}
	rows.Close()
	if err = rows.Err(); err != nil {
		return p, err
	}
	rows, err = tx.QueryContext(ctx, "SELECT id FROM tasks WHERE server_id=? AND status IN ('pending','running') ORDER BY id", id)
	if err != nil {
		return p, err
	}
	defer rows.Close()
	for rows.Next() {
		var task string
		if err = rows.Scan(&task); err != nil {
			return p, err
		}
		p.Active = append(p.Active, task)
	}
	if err = rows.Err(); err != nil {
		return p, err
	}
	if running {
		p.Blockers = append(p.Blockers, map[string]any{"reason": "deletion_running", "message": "正在彻底删除服务器"})
	}
	if len(p.Active) > 0 {
		p.Blockers = append(p.Blockers, map[string]any{"reason": "active_tasks", "message": "请等待所有排队及执行中的任务结束"})
	}
	syncTargetIDs, err := certificateSyncTargetIDs(ctx, tx, id)
	if err != nil {
		return p, err
	}
	if len(syncTargetIDs) > 0 {
		p.Blockers = append(p.Blockers, map[string]any{
			"reason":     "sync_targets_exist",
			"message":    "请先解除该服务器的证书同步关系",
			"target_ids": syncTargetIDs,
		})
	}
	impact, proof, err := serverBackups(ctx, tx, id)
	if err != nil {
		return p, err
	}
	p.Backups = impact
	proofs = append(proofs, proof)
	if impact.Retained > 0 {
		p.Retained = append(p.Retained, "管理机业务备份、归档及历史记录")
	}
	if len(p.Blockers) == 0 {
		raw, err := json.Marshal([]any{p, endpoint, history, proofs})
		if err != nil {
			return p, err
		}
		sum := sha256.Sum256(raw)
		scope := hex.EncodeToString(sum[:])
		p.Token = scope + "." + d.signature(id, scope)
	}
	return p, nil
}

func (d *Deletions) confirm(ctx context.Context, tx *sql.Tx, id string, in DeleteConfirmation) (DeletePreview, error) {
	scope, sig, ok := strings.Cut(in.Token, ".")
	if in.Destroyed == nil || !ok || len(scope) != 64 || !hmac.Equal([]byte(sig), []byte(d.signature(id, scope))) {
		return DeletePreview{}, validationError("delete_token", "invalid_confirmation", "请重新预览并明确确认整机删除范围")
	}
	p, err := d.preview(ctx, tx, id)
	if err != nil {
		return p, err
	}
	if len(p.Blockers) > 0 {
		for _, b := range p.Blockers {
			if b["reason"] == "sync_targets_exist" {
				if ids, ok := b["target_ids"].([]string); ok {
					return p, syncTargetsExistError(id, ids)
				}
			}
		}
		return p, deletionBusy()
	}
	if in.Token != p.Token {
		return p, apperr.New(409, apperr.CodeConflict, "服务器删除范围已变化，请重新预览", map[string]string{"reason": "preview_stale", "action": "preview_again"})
	}
	if p.Name != in.Name {
		return p, validationError("confirm_server_name", "name_mismatch", "请输入完整服务器名称")
	}
	if len(p.Backups.Claims) > 0 && (!*in.Destroyed || !in.Abandon) {
		return p, apperr.New(409, apperr.CodeConflict, "存在未取回或未核实的备份，仅在原服务器已销毁且明确确认放弃后可清理记录", map[string]string{"reason": "backup_in_use"})
	}
	return p, nil
}
