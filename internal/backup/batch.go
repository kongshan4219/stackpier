package backup

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
)

type Attempt struct {
	ID             string               `json:"attempt_id"`
	TaskID         string               `json:"task_id,omitempty"`
	SystemdUnit    string               `json:"systemd_unit,omitempty"`
	Stage          string               `json:"stage"`
	Reason         string               `json:"reason,omitempty"`
	Progress       int64                `json:"bytes_done"`
	Total          *int64               `json:"bytes_total"`
	RetryAt        string               `json:"retry_at,omitempty"`
	ReconcileCount int                  `json:"reconcile_count"`
	TaskStatus     string               `json:"task_status,omitempty"`
	Updated        string               `json:"updated_at"`
	Observation    *ProgressObservation `json:"progress,omitempty"`
	available      string
}

type Item struct {
	ID         string    `json:"item_id"`
	MemberID   string    `json:"member_id"`
	WorkloadID string    `json:"workload_id"`
	ServerID   string    `json:"server_id"`
	Source     Source    `json:"source"`
	Status     string    `json:"status"`
	Reason     string    `json:"reason,omitempty"`
	BlockedBy  string    `json:"blocked_by,omitempty"`
	BackupID   string    `json:"backup_id,omitempty"`
	Attempts   []Attempt `json:"attempts"`
}

type ArchiveResult struct {
	RuleID   string       `json:"rule_id"`
	ObjectID string       `json:"object_id,omitempty"`
	Status   string       `json:"status"`
	Reason   string       `json:"reason,omitempty"`
	Copies   []CopyResult `json:"copies"`
}

type CopyResult struct {
	ID       string `json:"destination_id"`
	ObjectID string `json:"object_id,omitempty"`
	Status   string `json:"status"`
	Reason   string `json:"reason,omitempty"`
}

type Notification struct {
	EventID       string `json:"event_id"`
	DestinationID string `json:"destination_id"`
	Status        string `json:"status"`
	Reason        string `json:"reason,omitempty"`
	Tries         int    `json:"tries"`
}

type Results struct {
	Archives []ArchiveResult `json:"archives"`
	Cleanup  string          `json:"cleanup"`
}

type Batch struct {
	ID         string         `json:"id"`
	PlanID     string         `json:"plan_id,omitempty"`
	Revision   int            `json:"plan_revision"`
	Trigger    string         `json:"trigger"`
	Scheduled  string         `json:"scheduled_at,omitempty"`
	MissedFrom string         `json:"missed_from,omitempty"`
	Origin     string         `json:"origin_id,omitempty"`
	Status     string         `json:"status"`
	Created    string         `json:"created_at"`
	Started    string         `json:"started_at,omitempty"`
	Finished   string         `json:"finished_at,omitempty"`
	Cancelled  bool           `json:"cancel_requested"`
	Snapshot   frozenPlan     `json:"snapshot"`
	Counts     map[string]int `json:"counts"`
	Items      []Item         `json:"items"`
	Results
	PostprocessProgress []ProgressObservation `json:"postprocess_progress,omitempty"`
	Notifications       []Notification        `json:"notifications"`
	RecoveryPoint       string                `json:"recovery_point,omitempty"`
	StorageMode         string                `json:"storage_mode,omitempty"`
	StageMetrics        map[string]any        `json:"stage_metrics,omitempty"`
}

func (c *Controller) Batch(ctx context.Context, id string) (b Batch, err error) {
	var raw, summary, progress, stageMetrics string
	err = c.db.QueryRowContext(ctx, `SELECT id,coalesce(plan_id,''),plan_revision,trigger,coalesce(scheduled_at,''),coalesce(origin_id,''),status,cancelled,snapshot_json,created_at,coalesce(started_at,''),coalesce(finished_at,''),summary_json,progress_json,coalesce(recovery_point,''),coalesce(storage_mode,'single'),coalesce(stage_metrics_json,'{}') FROM backup_batches WHERE id=?`, id).Scan(&b.ID, &b.PlanID, &b.Revision, &b.Trigger, &b.Scheduled, &b.Origin, &b.Status, &b.Cancelled, &raw, &b.Created, &b.Started, &b.Finished, &summary, &progress, &b.RecoveryPoint, &b.StorageMode, &stageMetrics)
	if err != nil {
		return b, planRead(err)
	}
	// A queued batch has not started writing yet. Report the current
	// configured policy, including queues created before storage_mode was set.
	if b.Status == "queued" {
		b.StorageMode = c.lib.storageMode()
	}
	if err = json.Unmarshal([]byte(raw), &b.Snapshot); err != nil {
		return
	}
	if b.Scheduled != "" {
		err = c.db.QueryRowContext(ctx, `SELECT coalesce((SELECT from_at FROM backup_triggers
			WHERE plan_id=? AND scheduled_at=? AND batch_id=? AND (from_at<scheduled_at OR ?='catch_up')),'')`,
			b.PlanID, b.Scheduled, id, b.Trigger).Scan(&b.MissedFrom)
		if err != nil {
			return b, err
		}
	}
	b.Archives = []ArchiveResult{}
	b.Notifications = []Notification{}
	if err = json.Unmarshal([]byte(summary), &b.Results); err != nil {
		return
	}
	_ = json.Unmarshal([]byte(progress), &b.PostprocessProgress)
	if stageMetrics != "" {
		_ = json.Unmarshal([]byte(stageMetrics), &b.StageMetrics)
	}
	rows, err := c.db.QueryContext(ctx, `SELECT i.id,i.member_id,i.workload_id,i.server_id,i.status,i.reason,i.blocked_by,coalesce(i.backup_id,''),i.source_json,
 coalesce(a.id,''),coalesce(a.task_id,''),coalesce(a.systemd_unit,''),coalesce(a.stage,''),coalesce(a.reason,''),coalesce(a.bytes_done,0),a.bytes_total,coalesce(a.retry_at,''),coalesce(a.reconcile_count,0),coalesce(t.status,''),coalesce(a.updated_at,''),coalesce(w.id,''),coalesce(a.progress_json,'null')
 FROM backup_items i LEFT JOIN backup_attempts a ON a.item_id=i.id LEFT JOIN tasks t ON a.task_id=t.id LEFT JOIN workload_backups w ON a.id=w.attempt_id AND w.status='available'
 WHERE i.batch_id=? ORDER BY i.rowid,a.seq`, id)
	if err != nil {
		return
	}
	defer rows.Close()
	b.Counts = map[string]int{}
	for rows.Next() {
		var i Item
		var a Attempt
		err = rows.Scan(&i.ID, &i.MemberID, &i.WorkloadID, &i.ServerID, &i.Status, &i.Reason, &i.BlockedBy, &i.BackupID, &raw, &a.ID, &a.TaskID, &a.SystemdUnit, &a.Stage, &a.Reason, &a.Progress, &a.Total, &a.RetryAt, &a.ReconcileCount, &a.TaskStatus, &a.Updated, &a.available, &progress)
		if err != nil {
			return
		}
		if len(b.Items) == 0 || b.Items[len(b.Items)-1].ID != i.ID {
			if err = json.Unmarshal([]byte(raw), &i.Source); err != nil {
				return
			}
			i.Attempts = []Attempt{}
			b.Items = append(b.Items, i)
			b.Counts[i.Status]++
		}
		if a.ID != "" {
			_ = json.Unmarshal([]byte(progress), &a.Observation)
			cur := &b.Items[len(b.Items)-1]
			cur.Attempts = append(cur.Attempts, a)
		}
	}
	if err = rows.Err(); err != nil {
		return
	}
	rows, err = c.db.QueryContext(ctx, `SELECT event_id,destination_id,status,reason,tries FROM backup_notifications WHERE json_extract(body,'$.batch_id')=? ORDER BY rowid`, id)
	if err != nil {
		return
	}
	defer rows.Close()
	for rows.Next() {
		var n Notification
		if err = rows.Scan(&n.EventID, &n.DestinationID, &n.Status, &n.Reason, &n.Tries); err != nil {
			return
		}
		b.Notifications = append(b.Notifications, n)
	}
	return b, rows.Err()
}

func (c *Controller) Batches(ctx context.Context, filters map[string]string, limit, offset int) ([]Batch, int, error) {
	clause := " WHERE 1=1"
	var args []any
	for _, col := range []string{"plan_id", "status"} {
		if v := filters[col]; v != "" {
			clause += " AND " + col + "=?"
			args = append(args, v)
		}
	}
	var sub []string
	for _, col := range []string{"workload_id", "server_id"} {
		if v := filters[col]; v != "" {
			sub = append(sub, col+"=?")
			args = append(args, v)
		}
	}
	if len(sub) > 0 {
		clause += " AND EXISTS(SELECT 1 FROM backup_items i WHERE i.batch_id=backup_batches.id AND " + strings.Join(sub, " AND ") + ")"
	}
	for _, d := range []struct{ key, op string }{{"from", ">="}, {"to", "<="}} {
		if v := filters[d.key]; v != "" {
			clause += " AND created_at" + d.op + "?"
			args = append(args, v)
		}
	}
	var n int
	if err := c.db.QueryRowContext(ctx, "SELECT count(*) FROM backup_batches"+clause, args...).Scan(&n); err != nil {
		return nil, 0, err
	}
	ids, err := planIDs(ctx, c.db, "SELECT id FROM backup_batches"+clause+" ORDER BY created_at DESC,id DESC LIMIT ? OFFSET ?", append(args, limit, offset)...)
	if err != nil {
		return nil, 0, err
	}
	list := []Batch{}
	for _, id := range ids {
		b, err := c.Batch(ctx, id)
		if err != nil {
			return nil, 0, err
		}
		b.PostprocessProgress = nil
		for i := range b.Items {
			for j := range b.Items[i].Attempts {
				b.Items[i].Attempts[j].Observation = nil
			}
		}
		list = append(list, b)
	}
	return list, n, nil
}

func (c *Controller) Cancel(ctx context.Context, id string) error {
	tx, err := c.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	result, err := tx.ExecContext(ctx, "UPDATE backup_batches SET cancelled=1 WHERE id=? AND status IN ('queued','running','needs_review')", id)
	if err != nil {
		return err
	}
	if n, _ := result.RowsAffected(); n == 0 {
		return planConflict("batch_finished")
	}
	if err = RecordRequestTx(ctx, tx, "batch", id); err != nil {
		return err
	}
	return tx.Commit()
}

func (c *Controller) updateItem(ctx context.Context, i *Item, status, reason, blockedBy, backupID string) error {
	res, err := c.db.ExecContext(ctx, `UPDATE backup_items SET status=?,reason=?,blocked_by=?,backup_id=NULLIF(?,'') WHERE id=? AND status=?`, status, reason, blockedBy, backupID, i.ID, i.Status)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return fmt.Errorf("backup item changed")
	}
	i.Status, i.Reason, i.BlockedBy, i.BackupID = status, reason, blockedBy, backupID
	return nil
}

func (c *Controller) markItemSucceeded(ctx context.Context, i *Item, a Attempt) error {
	reason := a.Reason
	if a.Stage == "acknowledged" {
		reason = ""
	}
	var finalReason string
	err := c.db.QueryRowContext(ctx, `UPDATE backup_items
		SET status='succeeded',
		    reason=CASE WHEN ?='cleanup_pending' AND EXISTS(SELECT 1 FROM backup_attempts WHERE id=? AND stage='acknowledged') THEN '' ELSE ? END,
		    blocked_by='',
		    backup_id=NULLIF(?,'')
		WHERE id=? AND status=?
		RETURNING reason`, reason, a.ID, reason, a.available, i.ID, i.Status).Scan(&finalReason)
	if errors.Is(err, sql.ErrNoRows) {
		return fmt.Errorf("backup item changed")
	}
	if err != nil {
		return err
	}
	i.Status, i.Reason, i.BlockedBy, i.BackupID = "succeeded", finalReason, "", a.available
	return nil
}

func (c *Controller) attemptRun(ctx context.Context, id string) (Run, error) {
	var raw string
	var run Run
	err := c.db.QueryRowContext(ctx, "SELECT run_json FROM backup_attempts WHERE id=?", id).Scan(&raw)
	if err != nil {
		return run, planRead(err)
	}
	err = json.Unmarshal([]byte(raw), &run)
	return run, err
}

func active(status string) bool { return status == "queued" || status == "running" }
func terminal(status string) bool {
	return !active(status) && status != "waiting" && status != "needs_review"
}
