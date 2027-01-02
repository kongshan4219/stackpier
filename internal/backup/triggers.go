package backup

import (
	"context"
	"database/sql"
	"errors"
	"math"
	"time"

	"github.com/google/uuid"

	"github.com/kongshan4219/stackpier/internal/schedule"
)

type Action struct {
	Action        string   `json:"action"`
	Token         string   `json:"confirm_token"`
	Revision      int      `json:"revision"`
	Name          string   `json:"confirm_name"`
	ID            string   `json:"confirm_id"`
	Reason        string   `json:"reason"`
	Scope         string   `json:"scope"`
	ItemIDs       []string `json:"item_ids"`
	ObjectID      string   `json:"object_id"`
	DestinationID string   `json:"destination_id"`
	EventID       string   `json:"event_id"`
}

type frozenPlan struct {
	Plan
	Evidence map[string]string `json:"evidence,omitempty"`
}

func addBound(a, b int64) int64 {
	if b < 0 || a > math.MaxInt64-b {
		return math.MaxInt64
	}
	return a + b
}

func (c *Controller) previewPlan(ctx context.Context, p *Plan, action string) (map[string]any, error) {
	var blockers, warnings []map[string]any
	scope := map[string]any{"plan": p, "store_id": c.lib.StoreID(), "path": c.cfg.WorkloadBackupDir, "action": action}
	if p.ID != "" {
		var count int
		if err := c.db.QueryRowContext(ctx, "SELECT count(*) FROM backup_batches WHERE plan_id=? AND status IN ('queued','running','needs_review')", p.ID).Scan(&count); err != nil {
			return nil, err
		}
		if count > 0 && action != "enable" {
			blockers = append(blockers, map[string]any{"reason": "plan_busy"})
		}
	}
	if action == "delete" {
		var n int
		if err := c.db.QueryRowContext(ctx, "SELECT count(*) FROM workload_backups WHERE plan_id=? AND status!='deleted'", p.ID).Scan(&n); err != nil {
			return nil, err
		}
		scope["retained_backups"] = n
		warnings = append(warnings, map[string]any{"reason": "rotation_stopped"})
		return Preview(action, scope, blockers, warnings), nil
	}
	previous := map[string]string{}
	for _, m := range p.members() {
		previous[m.ID] = m.Approved
	}
	c.inspect(ctx, p, true)
	sizes := map[string]int64{}
	dests := map[string]int64{"": 0}
	for _, m := range p.members() {
		// Execution eligibility is checked independently of plan confirmation.
		if m.Reason != "" {
			blockers = append(blockers, map[string]any{"member_id": m.ID, "reason": m.Reason})
			continue
		}
		if p.ID != "" && previous[m.ID] != "" && previous[m.ID] != m.Approved {
			warnings = append(warnings, map[string]any{"member_id": m.ID, "reason": "plan_scope_changed"})
		}
		size := m.Source.MaxBytes
		if size <= 0 {
			size = c.cfg.BackupLimits.MaxItemBytes
		}
		sizes[m.ID] = size
		dests[""] = addBound(dests[""], size)
	}
	for _, rule := range p.Rules {
		if len(rule.DestinationIDs) == 0 {
			continue
		}
		var bound int64
		for _, id := range rule.MemberIDs {
			bound = addBound(bound, sizes[id])
			bound = addBound(bound, int64(c.cfg.BackupLimits.MaxEntries)*2048)
		}
		bound = addBound(bound, bound/100+65536)
		dests[""] = addBound(dests[""], bound)
		for _, id := range rule.DestinationIDs {
			dests[id] = addBound(dests[id], bound)
		}
	}
	var targets []map[string]any
	byFS := map[string]int64{}
	for id, size := range dests {
		root := c.lib.roots[id]
		if root != nil && root.err == nil {
			if info, e := root.check(); e == nil {
				byFS[info.Filesystem] = addBound(byFS[info.Filesystem], size)
			}
		}
	}
	for id, size := range dests {
		root := c.lib.roots[id]
		if root != nil && root.err == nil {
			if info, e := root.check(); e == nil {
				size = byFS[info.Filesystem]
			}
		}
		if root == nil {
			blockers = append(blockers, map[string]any{"destination_id": id, "reason": "destination_missing"})
		} else if err := c.lib.CheckDestination(id, size); err != nil {
			blockers = append(blockers, map[string]any{"destination_id": id, "reason": libraryReason(err)})
		}
	}
	for _, d := range c.cfg.BackupDestinations {
		if _, ok := dests[d.ID]; ok {
			entry := map[string]any{"id": d.ID, "kind": d.Kind, "path": d.Path}
			if r := c.lib.roots[d.ID]; r != nil {
				entry["store_id"] = r.ID
			}
			targets = append(targets, entry)
		}
	}
	for _, id := range p.WebhookIDs {
		valid := false
		for _, wh := range c.cfg.BackupWebhooks {
			if wh.ID == id {
				valid = true
			}
		}
		if !valid {
			blockers = append(blockers, map[string]any{"reason": "webhook_missing", "webhook_id": id})
		}
	}
	if c.lib.DualDisk() {
		if err := c.lib.IndependentReady(); err != nil {
			blockers = append(blockers, map[string]any{"destination_id": IndependentDestinationID, "reason": libraryReason(err)})
		} else {
			indNeed := dests[""]
			if err := c.lib.CheckDestination(IndependentDestinationID, indNeed); err != nil {
				blockers = append(blockers, map[string]any{"destination_id": IndependentDestinationID, "reason": libraryReason(err)})
			}
			targets = append(targets, map[string]any{"id": IndependentDestinationID, "kind": "independent", "path": c.cfg.BackupIndependentDir})
		}
	}
	scope["storage_mode"] = c.lib.storageMode()
	scope["destinations"] = targets
	scope["max_bytes"] = dests
	warnings = append(warnings, map[string]any{"reason": "plaintext_backup"})
	return Preview(action, scope, blockers, warnings), nil
}

func confirmView(action string, view map[string]any, token string) error {
	if _, ok := view["confirm_token"]; !ok {
		return planConflict("preview_stale")
	}
	return Confirm(action, view["scope"], token)
}

func (c *Controller) PlanAction(ctx context.Context, id, action string, a Action) (any, error) {
	p, err := loadPlan(ctx, c.db, id)
	if err != nil {
		return nil, err
	}
	if action != "preview" && a.Revision != p.Revision {
		return nil, revisionError(p.Revision)
	}
	if action == "disable" {
		p.Enabled = false
		return c.persist(ctx, p, true, false)
	}
	preview := action == "preview"
	if preview {
		action = a.Action
	}
	if action != "enable" && action != "run" && action != "delete" {
		return nil, planInvalid("action")
	}
	if err = p.future(c.now()); err != nil {
		return nil, err
	}
	view, err := c.previewPlan(ctx, &p, action)
	if err != nil || preview {
		return view, err
	}
	if err = confirmView(action, view, a.Token); err != nil {
		return nil, err
	}
	if action != "preview" && action != "disable" && action != "delete" {
		if err = EnsureActiveV2(ctx, c.db); err != nil {
			return nil, err
		}
	}
	switch action {
	case "enable":
		reset := !p.Enabled
		p.Enabled = true
		return c.persist(ctx, p, reset, false)
	case "delete":
		if a.Name != p.Name {
			return nil, planInvalid("confirm_name")
		}
		p.Enabled = false
		return c.persist(ctx, p, true, true)
	default:
		return c.manual(ctx, frozenPlan{Plan: p}, "")
	}
}

func (c *Controller) Single(ctx context.Context, id string, preview bool, a Action) (any, error) {
	if err := EnsureActiveV2(ctx, c.db); err != nil {
		return nil, err
	}
	p := Plan{Groups: []Group{{Mode: "serial", Members: []Member{{ID: id, WorkloadID: id, OnFailure: "continue"}}}}, Rules: []Rule{}}
	view, err := c.previewPlan(ctx, &p, "single")
	if err != nil || preview {
		return view, err
	}
	if err = confirmView("single", view, a.Token); err != nil {
		return nil, err
	}
	if err = c.mark(); err != nil {
		return nil, err
	}
	return c.manual(ctx, frozenPlan{Plan: p}, "")
}

func (c *Controller) manual(ctx context.Context, p frozenPlan, origin string) (any, error) {
	tx, err := c.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	if p.ID != "" {
		if err = checkIdle(ctx, tx, p.ID); err != nil {
			return nil, err
		}
		var rev int
		if err = tx.QueryRowContext(ctx, "SELECT revision FROM backup_plans WHERE id=? AND deleted_at IS NULL", p.ID).Scan(&rev); err != nil {
			return nil, planRead(err)
		}
		if rev != p.Revision {
			return nil, revisionError(rev)
		}
	}
	trigger := "manual"
	if origin != "" {
		trigger = "retry"
	}
	id := uuid.NewString()
	if err = c.insertBatch(ctx, tx, p, id, trigger, "", origin, at(c.now())); err != nil {
		return nil, err
	}
	if err = RecordRequestTx(ctx, tx, "batch", id); err != nil {
		return nil, err
	}
	return map[string]string{"batch_id": id}, tx.Commit()
}

func (c *Controller) insertBatch(ctx context.Context, tx *sql.Tx, p frozenPlan, id, trigger, scheduled, origin, now string) error {
	_, err := tx.ExecContext(ctx, `INSERT INTO backup_batches(id,plan_id,plan_revision,trigger,scheduled_at,origin_id,status,snapshot_json,created_at,storage_mode)
 VALUES(?,NULLIF(?,''),?,?,NULLIF(?,''),NULLIF(?,''),'queued',?,?,?)`, id, p.ID, p.Revision, trigger, scheduled, origin, jsonText(p), now, c.lib.storageMode())
	if err != nil {
		return err
	}
	for _, ref := range p.Evidence {
		res, err := tx.ExecContext(ctx, `INSERT INTO backup_refs(holder_kind,holder_id,backup_id)
		 SELECT 'retry',?,id FROM workload_backups WHERE id=? AND status='available' AND batch_id=?`, id, ref, origin)
		if err != nil {
			return err
		}
		if n, _ := res.RowsAffected(); n != 1 {
			return planConflict("dependency_missing")
		}
	}
	for _, m := range p.members() {
		if _, err = tx.ExecContext(ctx, `INSERT INTO backup_items(id,batch_id,member_id,workload_id,server_id,status,reason,source_json) VALUES(?,?,?,?,?,'waiting',?,?)`, uuid.NewString(), id, m.ID, m.WorkloadID, m.Source.ServerID, m.Reason, jsonText(m.Source)); err != nil {
			return err
		}
	}
	return nil
}

// Due times are UTC identities. Record the missed interval in one row
// regardless of the length of the outage, never materializing its minutes.
func (c *Controller) due(ctx context.Context) error {
	now := c.now().UTC()
	ids, err := planIDs(ctx, c.db, "SELECT id FROM backup_plans WHERE enabled=1 AND deleted_at IS NULL AND next_at<=?", at(now))
	if err != nil {
		return err
	}
	for _, id := range ids {
		if e := c.trigger(ctx, id, now); e != nil && !errors.Is(e, sql.ErrNoRows) {
			err = errors.Join(err, e)
		}
	}
	return err
}

func (c *Controller) trigger(ctx context.Context, id string, now time.Time) error {
	p, err := loadPlan(ctx, c.db, id)
	if err != nil {
		return err
	}
	if !p.Enabled {
		return nil
	}
	clock, err := schedule.Parse(p.Schedule.Cron, p.Schedule.Timezone)
	if err != nil {
		return err
	}
	c.inspect(ctx, &p, false)
	tx, err := c.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var cursor, next string
	if err = tx.QueryRowContext(ctx, "SELECT cursor,next_at FROM backup_plans WHERE id=? AND revision=? AND deleted_at IS NULL AND enabled=1 AND next_at<=?", id, p.Revision, at(now)).Scan(&cursor, &next); err != nil {
		return err
	}
	latest := clock.AtOrBefore(now)
	if at(latest) <= cursor {
		return nil
	}
	reason, trigger, batch := "accepted", "scheduled", uuid.NewString()
	if latest.Before(now.Truncate(time.Minute)) {
		trigger = "catch_up"
		if !*p.Schedule.CatchUp {
			reason = "missed"
		}
	}
	if reason == "accepted" {
		if err = checkIdle(ctx, tx, id); err != nil {
			var count int
			if e := tx.QueryRowContext(ctx, "SELECT count(*) FROM backup_batches WHERE plan_id=? AND status IN ('queued','running','needs_review')", id).Scan(&count); e != nil || count == 0 {
				return err
			}
			reason = "skipped_overlap"
		}
	}
	if reason != "accepted" {
		batch = ""
	}
	if next < at(latest) {
		prev := clock.AtOrBefore(latest.Add(-time.Minute))
		if _, err = tx.ExecContext(ctx, `INSERT OR IGNORE INTO backup_triggers(plan_id,scheduled_at,status,from_at) VALUES(?,?,'missed',?)`, id, at(prev), next); err != nil {
			return err
		}
	}
	res, err := tx.ExecContext(ctx, `INSERT OR IGNORE INTO backup_triggers(plan_id,scheduled_at,status,batch_id,from_at) VALUES(?,?,?,NULLIF(?,''),?)`, id, at(latest), reason, batch, next)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 1 && batch != "" {
		if err = c.insertBatch(ctx, tx, frozenPlan{Plan: p}, batch, trigger, at(latest), "", at(now)); err != nil {
			return err
		}
	}
	if _, err = tx.ExecContext(ctx, "UPDATE backup_plans SET cursor=?,next_at=? WHERE id=? AND cursor=?", at(latest), at(clock.Next(latest)), id, cursor); err != nil {
		return err
	}
	return tx.Commit()
}
