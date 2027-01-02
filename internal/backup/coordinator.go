package backup

import (
	"context"
	"database/sql"
	"errors"
	"log/slog"
	"time"

	"github.com/google/uuid"

	"github.com/kongshan4219/stackpier/internal/apperr"
)

// The controller never consumes a task worker. Every dispatch must acquire
// the workload and server claims inside the normal task admission transaction.
func (c *Controller) dispatch(ctx context.Context, b Batch, i *Item, m *Member) error {
	// A preflight failure must take effect in group order. A stopped member
	// in a later group cannot retroactively suppress an earlier group.
	if m.Reason != "" {
		return c.updateItem(ctx, i, "failed", m.Reason, "", "")
	}
	if c.approval(&b.Snapshot.Plan, m) != m.Approved && c.planScope(&b.Snapshot.Plan, m, true) != m.Approved {
		return c.updateItem(ctx, i, "failed", "plan_scope_changed", "", "")
	}
	run := Run{Source: i.Source, PlanID: b.PlanID, BatchID: b.ID, ItemID: i.ID, AttemptID: uuid.NewString()}
	stamp := at(c.now())
	tx, err := c.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	for _, dep := range m.Requires {
		if ref := b.Snapshot.Evidence[dep]; ref != "" {
			var available bool
			if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM backup_refs r JOIN workload_backups w ON w.id=r.backup_id WHERE r.holder_kind='retry' AND r.holder_id=? AND w.id=? AND w.status='available')`, b.ID, ref).Scan(&available); err != nil {
				return err
			}
			if !available {
				if err := tx.Rollback(); err != nil {
					return err
				}
				return c.updateItem(ctx, i, "skipped", "dependency_missing", dep, "")
			}
		}
	}
	result, err := tx.ExecContext(ctx, `UPDATE backup_items SET status='queued',reason='' WHERE id=? AND status='waiting' AND EXISTS(SELECT 1 FROM backup_batches WHERE id=? AND cancelled=0)`, i.ID, b.ID)
	if err != nil {
		return err
	}
	if n, _ := result.RowsAffected(); n == 0 {
		return nil
	}
	if _, err = tx.ExecContext(ctx, `INSERT INTO backup_attempts(id,item_id,seq,created_at,updated_at,run_json) VALUES(?,?,?,?,?,?)`, run.AttemptID, i.ID, len(i.Attempts)+1, stamp, stamp, jsonText(run)); err != nil {
		return err
	}
	if err = tx.Commit(); err != nil {
		return err
	}
	i.Status = "queued"
	_, err = c.runner.EnqueueBackup(ctx, run)
	if err == nil {
		return nil
	}
	reason := "not_dispatched"
	var app *apperr.AppError
	if errors.As(err, &app) {
		if app.Code == apperr.CodeWorkloadBusy {
			reason = "workload_busy"
		} else if code := libraryReason(app); code != "store_unavailable" {
			reason = code
		}
	}
	// Only a missing task reference proves that admission did not commit.
	result, err = c.db.ExecContext(ctx, "UPDATE backup_attempts SET stage='failed',reason=?,updated_at=? WHERE id=? AND task_id IS NULL AND stage='prepared'", reason, at(c.now()), run.AttemptID)
	if err != nil {
		return err
	}
	if n, _ := result.RowsAffected(); n == 0 {
		return nil
	}
	return c.afterFailed(ctx, b, i, Attempt{ID: run.AttemptID, Reason: reason}, len(i.Attempts)+1)
}

func (c *Controller) afterFailed(ctx context.Context, b Batch, i *Item, a Attempt, seq int) error {
	if !b.Cancelled && seq <= b.Snapshot.Retry.MaxRetries && (a.Reason == "not_dispatched" || a.Reason == "workload_busy" || a.Reason == "server_busy") {
		next := at(c.now().Add(time.Second * time.Duration(b.Snapshot.Retry.Interval)))
		if _, err := c.db.ExecContext(ctx, "UPDATE backup_attempts SET retry_at=? WHERE id=?", next, a.ID); err != nil {
			return err
		}
		return c.updateItem(ctx, i, "waiting", "retry_scheduled", "", "")
	}
	return c.updateItem(ctx, i, "failed", a.Reason, "", "")
}

func (c *Controller) refreshItem(ctx context.Context, b Batch, i *Item) error {
	if len(i.Attempts) == 0 || i.Status == "waiting" {
		return nil
	}
	a := i.Attempts[len(i.Attempts)-1]
	if i.Status == "succeeded" {
		if i.Reason == "cleanup_pending" && a.Stage == "acknowledged" && a.TaskStatus != "pending" && a.TaskStatus != "running" {
			return c.updateItem(ctx, i, "succeeded", "", "", i.BackupID)
		}
		return nil
	}
	if terminal(i.Status) {
		return nil
	}
	if a.TaskStatus == "pending" || a.TaskStatus == "running" {
		if i.Status != "running" && a.TaskStatus == "running" {
			return c.updateItem(ctx, i, "running", "", "", "")
		}
		return nil
	}
	if a.available != "" && (a.Stage == "acknowledged" || a.Stage == "indexed") {
		return c.markItemSucceeded(ctx, i, a)
	}
	if a.Stage == "failed" {
		return c.afterFailed(ctx, b, i, a, len(i.Attempts))
	}
	if a.Stage == "prepared" {
		if _, err := c.db.ExecContext(ctx, "UPDATE backup_attempts SET stage='failed',reason='not_dispatched' WHERE id=? AND stage='prepared'", a.ID); err != nil {
			return err
		}
		a.Reason = "not_dispatched"
		return c.afterFailed(ctx, b, i, a, len(i.Attempts))
	}
	// An interrupted SSH call is never a reason to start a second export.
	// Automatic retries and manual reconciliation both reuse the original ID.
	// States covered: exporting / sealed / fetching / indexed (and legacy dispatched / receiving).
	if a.Stage == "indexed" {
		if i.Status != "needs_review" {
			if err := c.updateItem(ctx, i, "needs_review", "cleanup_pending", "", ""); err != nil {
				return err
			}
		}
	} else if i.Status != "needs_review" {
		if err := c.updateItem(ctx, i, "needs_review", "result_unknown", "", ""); err != nil {
			return err
		}
	}
	if !b.Cancelled && a.ReconcileCount < b.Snapshot.Retry.MaxRetries {
		updated, _ := time.Parse(time.RFC3339, a.Updated)
		if !c.now().Before(updated.Add(time.Second * time.Duration(b.Snapshot.Retry.Interval))) {
			_, err := c.reconcile(ctx, a.ID)
			return err
		}
	}
	return nil
}

func (c *Controller) reconcile(ctx context.Context, id string) (string, error) {
	if _, loaded := c.attemptActions.LoadOrStore(id, true); loaded {
		return "", planConflict("attempt_busy")
	}
	defer c.attemptActions.Delete(id)
	run, err := c.attemptRun(ctx, id)
	if err != nil {
		return "", err
	}
	res, err := c.db.ExecContext(ctx, `UPDATE backup_attempts SET reconcile_count=reconcile_count+1, updated_at=? WHERE id=? AND stage NOT IN ('prepared','failed','acknowledged') AND NOT EXISTS(SELECT 1 FROM tasks WHERE id=backup_attempts.task_id AND status IN ('pending','running'))`, at(c.now()), id)
	if err != nil {
		return "", err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return "", planConflict("attempt_busy")
	}
	return c.runner.ReconcileBackup(ctx, run)
}

func (c *Controller) advance(ctx context.Context, id string) (bool, error) {
	b, err := c.Batch(ctx, id)
	if err != nil || terminal(b.Status) {
		return false, err
	}
	if b.Status == "queued" {
		if _, err = c.db.ExecContext(ctx, "UPDATE backup_batches SET status='running',started_at=?,storage_mode=? WHERE id=? AND status='queued'", at(c.now()), c.lib.storageMode(), id); err != nil {
			return false, err
		}
	}
	members := map[string]*Item{}
	policy := map[string]*Member{}
	busy := map[string]bool{}
	for _, m := range b.Snapshot.members() {
		policy[m.ID] = m
	}
	var stop string
	for j := range b.Items {
		i := &b.Items[j]
		members[i.MemberID] = i
		if err = c.refreshItem(ctx, b, i); err != nil {
			return false, err
		}
		if active(i.Status) || i.Status == "needs_review" {
			busy[i.ServerID] = true
		}
		if i.Status == "failed" && policy[i.MemberID].OnFailure == "stop" {
			stop = i.MemberID
		}
	}
	for _, g := range b.Snapshot.Groups {
		groupPending := false
		for j := range g.Members {
			m := &g.Members[j]
			i := members[m.ID]
			if terminal(i.Status) {
				continue
			}
			if i.Status != "waiting" {
				groupPending = true
				continue
			}
			switch {
			case b.Cancelled:
				err = c.updateItem(ctx, i, "cancelled", "cancel_requested", "", "")
			case stop != "":
				err = c.updateItem(ctx, i, "skipped", "stop_on_failure", stop, "")
			default:
				for _, dep := range m.Requires {
					if b.Snapshot.Evidence[dep] == "" && (members[dep] == nil || members[dep].Status != "succeeded") {
						err = c.updateItem(ctx, i, "skipped", "dependency_failed", dep, "")
						break
					}
				}
				if err != nil {
					return false, err
				}
				if i.Status != "waiting" {
					continue
				}
				waitingRetry := len(i.Attempts) > 0 && i.Attempts[len(i.Attempts)-1].RetryAt > at(c.now())
				if !waitingRetry && !busy[i.ServerID] && (!groupPending || g.Mode == "parallel") {
					if err = c.dispatch(ctx, b, i, m); err != nil {
						return false, err
					}
					if i.Status == "failed" && m.OnFailure == "stop" {
						stop = m.ID
					}
					if active(i.Status) {
						busy[i.ServerID] = true
					}
				}
			}
			if err != nil {
				return false, err
			}
			if !terminal(i.Status) {
				groupPending = true
			}
		}
		if groupPending && !b.Cancelled && stop == "" {
			break
		}
	}
	unfinished, review := false, false
	for _, i := range b.Items {
		unfinished = unfinished || !terminal(i.Status)
		review = review || i.Status == "needs_review"
	}
	status := "running"
	if review {
		status = "needs_review"
	}
	if status != b.Status {
		if _, err = c.db.ExecContext(ctx, "UPDATE backup_batches SET status=? WHERE id=?", status, b.ID); err != nil {
			return false, err
		}
	}
	return !unfinished, nil
}

func (c *Controller) journalAbandonments(ctx context.Context) error {
	// Each entry is removed only by the same transaction which advances
	// the library's journal cursor. Limit work per tick on large hosts.
	for range 32 {
		var op, workload, server string
		err := c.db.QueryRowContext(ctx, "SELECT operation_id,workload_id,server_id FROM backup_abandonments ORDER BY rowid LIMIT 1").Scan(&op, &workload, &server)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		if err = c.lib.Journal(ctx, op, "server_destroyed", workload, server); err != nil {
			return err
		}
	}
	return nil
}

func (c *Controller) tick(ctx context.Context) error {
	if c.EnterBackup != nil {
		leave, ok := c.EnterBackup()
		if !ok {
			return nil
		}
		defer leave()
	}
	if err := EnsureActiveV2(ctx, c.db); err != nil {
		return nil
	}
	if err := c.lib.Ready(); err != nil {
		return err
	}
	admissionErr := errors.Join(c.journalAbandonments(ctx), c.due(ctx))
	ids, err := planIDs(ctx, c.db, "SELECT id FROM backup_batches WHERE status IN ('queued','running','needs_review') ORDER BY created_at,rowid")
	if err != nil {
		return err
	}
	for _, id := range ids {
		c.mu.Lock()
		working := c.finishing[id]
		c.mu.Unlock()
		if working {
			continue
		}
		ready, e := c.advance(ctx, id)
		if e != nil {
			err = errors.Join(err, e)
			continue
		}
		if !ready {
			continue
		}
		c.mu.Lock()
		c.finishing[id] = true
		c.mu.Unlock()
		c.jobs.Go(func() {
			defer func() { c.mu.Lock(); delete(c.finishing, id); c.mu.Unlock() }()
			if e := c.finish(ctx, id); e != nil && ctx.Err() == nil {
				slog.Warn("backup finalization interrupted", "batch", id, "reason", libraryReason(e))
			}
		})
	}
	return errors.Join(admissionErr, err)
}

func (c *Controller) Run(ctx context.Context) {
	defer c.jobs.Wait()
	c.jobs.Go(func() { c.notify(ctx) })
	ticker := time.NewTicker(time.Second)
	defer ticker.Stop()
	var warned bool
	for {
		if ctx.Err() != nil {
			return
		}
		err := c.tick(ctx)
		if err != nil && !warned && ctx.Err() == nil {
			slog.Warn("backup scheduler paused", "reason", libraryReason(err))
		}
		warned = err != nil
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}
