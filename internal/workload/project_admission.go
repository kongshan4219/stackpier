package workload

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/kongshan4219/stackpier/internal/apperr"
	"github.com/kongshan4219/stackpier/internal/task"
	"github.com/kongshan4219/stackpier/internal/workload/driver"
)

type projectInput struct {
	Target      int64
	Revision    int
	Program     driver.ProjectProgram
	Env         map[string]string
	Desired     string
	Mode        string
	Scope       map[string]string
	Destination string
}

func destination(ref driver.WorkloadRef) string {
	return objectHash([]any{ref.Target.ServerID, ref.Target.Host, ref.Target.Port, ref.ManagedRoot})
}
func stalePreview() error {
	return apperr.New(409, apperr.CodeConflict, "部署范围已变化，请重新预览", map[string]any{"reason": "preview_stale", "action": "preview_again"})
}
func (o *Operations) AdmitProject(ctx context.Context, id, action string, fields map[string]string) (task.Task, error) {
	var none task.Task
	var active string
	err := o.workloads.db.QueryRowContext(ctx, `SELECT coalesce((SELECT id FROM tasks WHERE workload_id=? AND status IN ('pending','running')),'')`, id).Scan(&active)
	if err != nil {
		return none, err
	}
	if active != "" {
		return none, busy(active)
	}
	w, err := o.workloads.Get(ctx, id)
	if err != nil {
		return none, err
	}
	if w.TemplateIdentity == "migrating" || o.workloads.templates.Renaming(w.TemplateName) {
		return none, projectConflict("template_busy")
	}
	release, err := o.servers.Observe(ctx, w.ServerID)
	if err != nil {
		return none, err
	}
	defer release()
	ref, _, _, err := o.reference(ctx, w)
	if err != nil {
		return none, err
	}
	input := projectInput{Revision: w.ConfigRevision, Destination: destination(ref)}
	var plan *syncPlan
	switch action {
	case "deploy":
		token := fields["deploy_token"]
		hash, signature, ok := strings.Cut(token, ".")
		mac := hmac.New(sha256.New, o.deploymentKey[:])
		fmt.Fprintf(mac, "%s/%s", id, hash)
		if len(fields) != 1 || !ok || len(hash) != 64 || !hmac.Equal([]byte(signature), []byte(hex.EncodeToString(mac.Sum(nil)))) {
			return none, validationError("deploy_token", "invalid_token", "请先预览部署")
		}
		plan, err = o.preview(ctx, w, ref)
		if err != nil {
			return none, err
		}
		if plan.Preview.Token != token {
			return none, stalePreview()
		}
		input.Env = w.Env
		input.Desired = w.DesiredState
		input.Target = plan.Preview.Target
		input.Scope = plan.Scope
		if err = json.Unmarshal(w.Spec, &input.Program); err != nil {
			return none, err
		}
		// The existing workload already prevents deletion. Recheck the version
		// and pin its chain in BindTx without serializing sibling deployments.
	case "remove":
		input.Mode = fields["remove_mode"]
		if len(fields) != 1 || input.Mode != "keep_data" && input.Mode != "full" {
			return none, validationError("remove_mode", "required", "请明确选择卸载方式")
		}
		if w.Touched == 0 && w.Runtime.Intent == "" {
			return none, projectConflict("not_deployed")
		}
		if w.Runtime.Removed && input.Mode != "full" {
			return none, projectConflict("uninstalled")
		}
	case "start", "restart", "stop", "trigger":
		if action == "trigger" && w.Type != TypeSystemdTimer || action == "restart" && w.Type == TypeSystemdTimer {
			return none, validationError("action", "unsupported", "该类型不支持此操作")
		}
		if len(fields) > 0 {
			return none, validationError("body", "unknown_field", "该操作不接受参数")
		}
		if action != "stop" && w.Runtime.blockReason() != "" {
			return none, projectConflict(w.Runtime.blockReason())
		}
		if w.Runtime.Removed || w.Touched == 0 && w.Runtime.Intent == "" {
			return none, projectConflict("not_deployed")
		}
	default:
		return none, validationError("action", "unsupported", "不支持的操作")
	}
	payload := map[string]any{"workload_name": w.Name, "workload_slug": w.Slug, "config_revision": w.ConfigRevision, "template_name": w.TemplateName}
	if plan != nil {
		payload["target_version"] = input.Target
		payload["sync_versions"] = plan.Preview.Sequence
	}
	if action == "remove" {
		payload["remove_mode"] = input.Mode
	}
	public, _ := json.Marshal(payload)
	raw, _ := json.Marshal(input)
	return o.tasks.Enqueue(ctx, task.EnqueueRequest{ServerID: w.ServerID, WorkloadID: id, Action: action, Payload: public, InputJSON: raw,
		BindTx: func(ctx context.Context, tx *sql.Tx, taskID string) error {
			live, _, err := o.workloads.GetByIDTx(ctx, tx, id)
			if err != nil {
				return err
			}
			if live.TemplateIdentity == "migrating" || o.workloads.templates.Renaming(live.TemplateName) {
				return projectConflict("template_busy")
			}
			if live.ConfigRevision != w.ConfigRevision || live.TemplateName != w.TemplateName || live.TemplateID != w.TemplateID || live.TemplateIdentity != w.TemplateIdentity || live.Touched != w.Touched || live.Runtime.blockReason() != w.Runtime.blockReason() || objectHash(live.Runtime) != objectHash(w.Runtime) {
				return stalePreview()
			}
			var host, root string
			var port int
			if err = tx.QueryRowContext(ctx, "SELECT host,port,managed_root FROM servers WHERE id=?", w.ServerID).Scan(&host, &port, &root); err != nil {
				return err
			}
			if host != ref.Target.Host || port != ref.Target.Port || root != ref.ManagedRoot {
				return stalePreview()
			}
			if _, err = tx.ExecContext(ctx, "UPDATE tasks SET template_name=?,target_version=nullif(?,0),config_revision=? WHERE id=?", w.TemplateName, input.Target, input.Revision, taskID); err != nil {
				return err
			}
			if plan != nil {
				if version(live.Latest) != input.Target {
					return stalePreview()
				}
				for _, v := range plan.Versions {
					res, err := tx.ExecContext(ctx, `INSERT INTO task_version_refs(task_id,template_name,version)
    SELECT ?,template_name,version FROM template_versions WHERE template_name=? AND version=? AND state='complete'`, taskID, w.TemplateName, v)
					if err != nil {
						return err
					}
					if n, _ := res.RowsAffected(); n != 1 {
						return stalePreview()
					}
				}
				if err = o.rememberEnv(ctx, tx, id, w.ConfigRevision, w.Env); err != nil {
					return err
				}
			}
			_, err = tx.ExecContext(ctx, "UPDATE workloads SET sync_generation=sync_generation+1 WHERE id=?", id)
			return err
		}})
}
