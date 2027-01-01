package backup

import (
	"context"
	"encoding/json"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"
)

func (c *Controller) RetryBatch(ctx context.Context, id string, preview bool, a Action) (any, error) {
	if err := EnsureActiveV2(ctx, c.db); err != nil {
		return nil, err
	}
	b, err := c.Batch(ctx, id)
	if err != nil {
		return nil, err
	}
	scope := map[string]any{"batch_id": id, "retry": a.Scope, "status": b.Status}
	var blockers, warnings []map[string]any
	if !terminal(b.Status) {
		blockers = append(blockers, map[string]any{"reason": "batch_busy"})
	}
	var operation func(context.Context) (string, error)
	var retry frozenPlan
	switch a.Scope {
	case "items":
		if len(a.ItemIDs) == 0 || !uniqueStrings(a.ItemIDs) {
			return nil, planInvalid("item_ids")
		}
		selected := map[string]bool{}
		prior := map[string]Item{}
		for _, i := range b.Items {
			prior[i.MemberID] = i
			if !slices.Contains(a.ItemIDs, i.ID) {
				continue
			}
			selected[i.MemberID] = true
			if i.Status != "failed" && i.Status != "skipped" && i.Status != "cancelled" {
				blockers = append(blockers, map[string]any{"reason": "item_not_retryable", "item_id": i.ID})
			}
		}
		if len(selected) != len(a.ItemIDs) {
			return nil, planInvalid("item_ids")
		}
		retry = frozenPlan{Plan: b.Snapshot.Plan, Evidence: map[string]string{}}
		retry.Groups = nil
		retry.Rules = []Rule{}
		if b.PlanID != "" {
			cur, err := loadPlan(ctx, c.db, b.PlanID)
			if err != nil || cur.Revision != b.Revision {
				blockers = append(blockers, map[string]any{"reason": "revision_changed"})
			}
		}
		for _, g := range b.Snapshot.Groups {
			group := Group{Mode: g.Mode}
			for _, m := range g.Members {
				if !selected[m.ID] {
					continue
				}
				for _, dep := range m.Requires {
					if selected[dep] {
						continue
					}
					from := prior[dep]
					var saved string
					err := c.db.QueryRowContext(ctx, "SELECT saved_at FROM workload_backups WHERE id=? AND status='available'", from.BackupID).Scan(&saved)
					if err != nil || from.Status != "succeeded" {
						blockers = append(blockers, map[string]any{"reason": "dependency_missing", "member_id": dep})
						continue
					}
					retry.Evidence[dep] = from.BackupID
					warnings = append(warnings, map[string]any{"reason": "reused_prior_evidence", "backup_id": from.BackupID, "saved_at": saved, "member_id": dep})
				}
				group.Members = append(group.Members, m)
			}
			if len(group.Members) > 0 {
				retry.Groups = append(retry.Groups, group)
			}
		}
		for _, rule := range b.Snapshot.Rules {
			if !slices.ContainsFunc(rule.MemberIDs, func(k string) bool { return !selected[k] }) {
				retry.Rules = append(retry.Rules, rule)
			}
		}
		view, err := c.previewPlan(ctx, &retry.Plan, "retry")
		if err != nil {
			return nil, err
		}
		scope["selected"] = view["scope"]
		scope["evidence"] = retry.Evidence
		blockers = append(blockers, view["blockers"].([]map[string]any)...)
		warnings = append(warnings, view["warnings"].([]map[string]any)...)
	case "copy":
		var found bool
		for _, r := range b.Archives {
			for _, dest := range r.Copies {
				if r.ObjectID == a.ObjectID && dest.ID == a.DestinationID && dest.Status == "failed" {
					found = true
				}
			}
		}
		if !found || a.ObjectID == "" {
			return nil, planInvalid("object_id")
		}
		var size int64
		var digest string
		err = c.db.QueryRowContext(ctx, "SELECT size_bytes,digest FROM backup_objects WHERE id=? AND status='available'", a.ObjectID).Scan(&size, &digest)
		if err != nil {
			return nil, planRead(err)
		}
		scope["object_id"] = a.ObjectID
		scope["digest"] = digest
		scope["destination_id"] = a.DestinationID
		isV4PrimaryCopy := a.DestinationID == "" || a.DestinationID == "primary"
		if isV4PrimaryCopy {
			scope["store_id"] = c.lib.primary.ID
			scope["path"] = c.lib.primary.path
			if e := c.lib.CheckDestination("", size); e != nil {
				blockers = append(blockers, map[string]any{"reason": libraryReason(e)})
			}
		} else if target := c.lib.roots[a.DestinationID]; target != nil {
			scope["store_id"] = target.ID
			scope["path"] = target.path
			if e := c.lib.CheckDestination(a.DestinationID, size); e != nil {
				blockers = append(blockers, map[string]any{"reason": libraryReason(e)})
			}
		} else {
			blockers = append(blockers, map[string]any{"reason": "destination_missing"})
		}
		warnings = append(warnings, map[string]any{"reason": "plaintext_backup"})
		operation = func(ctx context.Context) (string, error) {
			var o *Object
			var err error
			if isV4PrimaryCopy {
				o, err = c.lib.CopyV4ToPrimary(ctx, a.ObjectID)
			} else {
				o, err = c.lib.Copy(ctx, a.ObjectID, a.DestinationID)
			}
			if err != nil {
				return "", err
			}
			tx, err := c.db.BeginTx(ctx, nil)
			if err != nil {
				return "", err
			}
			defer tx.Rollback()
			var raw string
			var r Results
			if err = tx.QueryRowContext(ctx, "SELECT summary_json FROM backup_batches WHERE id=?", id).Scan(&raw); err != nil {
				return "", err
			}
			if err = json.Unmarshal([]byte(raw), &r); err != nil {
				return "", err
			}
			for _, ar := range r.Archives {
				if ar.ObjectID == a.ObjectID {
					for n, d := range ar.Copies {
						if d.ID == a.DestinationID {
							ar.Copies[n] = CopyResult{ID: d.ID, Status: "succeeded", ObjectID: o.ID}
						}
					}
				}
			}
			if _, err = tx.ExecContext(ctx, "UPDATE backup_batches SET summary_json=? WHERE id=?", jsonText(r), id); err != nil {
				return "", err
			}
			return o.ID, tx.Commit()
		}
	case "notification":
		idx := slices.IndexFunc(b.Notifications, func(n Notification) bool {
			return n.EventID == a.EventID && n.DestinationID == a.DestinationID && n.Status == "failed"
		})
		if idx < 0 {
			return nil, planInvalid("event_id")
		}
		scope["notification"] = b.Notifications[idx]
		operation = func(ctx context.Context) (string, error) {
			res, err := c.db.ExecContext(ctx, "UPDATE backup_notifications SET status='pending',next_at=? WHERE event_id=? AND destination_id=? AND status='failed'", at(c.now().Add(time.Minute)), a.EventID, a.DestinationID)
			if err != nil {
				return "", err
			}
			if n, _ := res.RowsAffected(); n == 0 {
				return "", planConflict("notification_busy")
			}
			return a.EventID, c.deliver(ctx, a.EventID, a.DestinationID)
		}
	default:
		return nil, planInvalid("scope")
	}
	view := Preview("retry", scope, blockers, warnings)
	if preview {
		return view, nil
	}
	if err = confirmView("retry", view, a.Token); err != nil {
		return nil, err
	}
	if operation == nil {
		return c.manual(ctx, retry, id)
	}
	op, err := c.lib.StartOperation(ctx, "retry_"+a.Scope, id, operation)
	return map[string]string{"operation_id": op}, err
}

func (c *Controller) AttemptAction(ctx context.Context, id, action string, a Action) (any, error) {
	if action == "reconcile" {
		task, err := c.reconcile(ctx, id)
		return map[string]string{"task_id": task}, err
	}
	if _, loaded := c.attemptActions.LoadOrStore(id, true); loaded {
		return nil, planConflict("attempt_busy")
	}
	defer c.attemptActions.Delete(id)
	run, err := c.attemptRun(ctx, id)
	if err != nil {
		return nil, err
	}
	var proof, updated, stage string
	var revision int
	var busy bool
	err = c.db.QueryRowContext(ctx, `SELECT coalesce(c.evidence,''),a.updated_at,a.stage,a.reconcile_count+1,coalesce(t.status IN ('running','pending'),0)
 FROM backup_attempts a LEFT JOIN backup_claims c ON c.operation_id=a.id LEFT JOIN tasks t ON t.id=a.task_id WHERE a.id=?`, id).Scan(&proof, &updated, &stage, &revision, &busy)
	if err != nil {
		return nil, planRead(err)
	}
	var evidence struct {
		Resolvable bool   `json:"resolvable"`
		Manifest   string `json:"manifest_digest"`
		ArchiveSHA string `json:"archive_sha256"`
	}
	var blockers []map[string]any
	if json.Unmarshal([]byte(proof), &evidence) != nil || !evidence.Resolvable || evidence.Manifest != "" || evidence.ArchiveSHA != "" || busy || (stage != "exporting" && stage != "dispatched") {
		blockers = append(blockers, map[string]any{"reason": "result_unknown"})
	}
	scope := map[string]any{"revision": revision, "attempt_id": id, "stage": stage, "evidence_digest": planHash(proof), "updated_at": updated, "stopped_no_output": len(blockers) == 0, "source": run.Source}
	view := Preview("resolve", scope, blockers, nil)
	if action == "resolve-preview" {
		return view, nil
	}
	if err = confirmView("resolve", view, a.Token); err != nil {
		return nil, err
	}
	if a.ID != id || strings.TrimSpace(a.Reason) == "" || len(a.Reason) > 512 || a.Revision != revision {
		return nil, planInvalid("confirmation")
	}
	discard, ok := c.runner.(interface {
		DiscardBackup(context.Context, Run) error
	})
	if !ok {
		return nil, planConflict("result_unknown")
	}
	// Persist intent before touching the private remote directory. An
	// interrupted discard can only be resumed with the same stopped proof.
	res, err := c.db.ExecContext(ctx, `UPDATE backup_attempts SET reason='resolve_intent' WHERE id=? AND stage=? AND updated_at=? AND reconcile_count=?
	AND EXISTS(SELECT 1 FROM backup_claims WHERE operation_id=? AND evidence=?)
	AND NOT EXISTS(SELECT 1 FROM tasks WHERE id=backup_attempts.task_id AND status IN ('pending','running'))`, id, stage, updated, revision-1, id, proof)
	if err != nil {
		return nil, err
	}
	if n, _ := res.RowsAffected(); n != 1 {
		return nil, planConflict("result_unknown")
	}
	if err = discard.DiscardBackup(ctx, run); err != nil {
		return nil, err
	}
	if err = c.lib.Journal(ctx, id, "resolved", run.Source.WorkloadID, run.Source.ServerID); err != nil {
		return nil, err
	}
	tx, err := c.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	res, err = tx.ExecContext(ctx, `UPDATE backup_attempts SET stage='failed',reason='resolved_failure',updated_at=? WHERE id=? AND stage=? AND updated_at=? AND reconcile_count=? AND NOT EXISTS (SELECT 1 FROM tasks WHERE id=backup_attempts.task_id AND status IN ('pending','running'))`, at(c.now()), id, stage, updated, revision-1)
	if err != nil {
		return nil, err
	}
	if n, _ := res.RowsAffected(); n != 1 {
		return nil, planConflict("result_unknown")
	}
	res, err = tx.ExecContext(ctx, "DELETE FROM backup_claims WHERE operation_id=? AND evidence=?", id, proof)
	if err != nil {
		return nil, err
	}
	if n, _ := res.RowsAffected(); n != 1 {
		return nil, planConflict("result_unknown")
	}
	_, err = tx.ExecContext(ctx, "INSERT INTO backup_events(operation_id,sequence,backup_id,kind,reason,created_at) VALUES(?,1,'','resolved_failure',?,?)", uuid.NewString(), planHash(a.Reason), at(c.now()))
	if err != nil {
		return nil, err
	}
	if err = RecordRequestTx(ctx, tx, "attempt", id); err != nil {
		return nil, err
	}
	return map[string]string{"attempt_id": id, "status": "failed"}, tx.Commit()
}
