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
	"github.com/kongshan4219/stackpier/internal/backup"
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
	if w.TemplateIdentity == "migrating" {
		return none, projectConflict("template_busy")
	}
	if w.restoreAbandoned() {
		return none, projectConflict("source_unverified")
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
	if w.restoreTarget() > 0 && action != "deploy" && action != "stop" && !(action == "remove" && fields["remove_mode"] == "full") && action != "backup" {
		return none, projectConflict("result_unknown")
	}
	var plan *syncPlan
	switch action {
	case "deploy":
		token := fields["deploy_token"]
		hash, signature, ok := strings.Cut(token, ".")
		if len(fields) != 1 || !ok || len(hash) != 64 {
			return none, validationError("deploy_token", "invalid_token", "请先预览部署")
		}
		restore := strings.Contains(signature, ".")
		if restore {
			if err = backup.Confirm("restore_deploy", id+"/"+hash, signature); err != nil {
				return none, stalePreview()
			}
		} else {
			mac := hmac.New(sha256.New, o.deploymentKey[:])
			fmt.Fprintf(mac, "%s/%s", id, hash)
			if !hmac.Equal([]byte(signature), []byte(hex.EncodeToString(mac.Sum(nil)))) {
				return none, validationError("deploy_token", "invalid_token", "请先预览部署")
			}
		}
		if restore != (w.restoreTarget() > 0) {
			return none, stalePreview()
		}
		plan, err = o.preview(ctx, w, ref)
		if err != nil {
			return none, err
		}
		if current, _, _ := strings.Cut(plan.Preview.Token, "."); current != hash {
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
		if len(fields) != 1 && !(input.Mode == "full" && len(fields) == 2 && fields["confirm_token"] != "") || input.Mode != "keep_data" && input.Mode != "full" {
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
			if live.TemplateIdentity == "migrating" {
				return projectConflict("template_busy")
			}
			if action == "remove" && input.Mode == "full" {
				p, e := removePreview(ctx, tx, live)
				if e != nil {
					return e
				}
				if p["requires_confirmation"] == true || fields["confirm_token"] != "" {
					if fields["confirm_token"] == "" {
						return stalePreview()
					}
					if e = backup.Confirm("remove", p["scope"], fields["confirm_token"]); e != nil {
						return e
					}
				}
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
			if _, err = tx.ExecContext(ctx, "UPDATE tasks SET template_name=?,template_id=?,target_version=nullif(?,0),config_revision=? WHERE id=?", w.TemplateName, w.TemplateID, input.Target, input.Revision, taskID); err != nil {
				return err
			}
			if plan != nil {
				if live.restoreTarget() == 0 && version(live.Latest) != input.Target || live.restoreTarget() > 0 && (live.restoreTarget() != input.Target || objectHash(live.InitialBackup) != objectHash(w.InitialBackup)) {
					return stalePreview()
				}
				for _, v := range plan.Versions {
					res, err := tx.ExecContext(ctx, `INSERT INTO task_version_refs(task_id,template_id,version)
    SELECT ?,template_id,version FROM template_versions WHERE template_id=? AND version=? AND state='complete'`, taskID, w.TemplateID, v)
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
