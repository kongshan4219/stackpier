package backup

import (
	"context"
	"database/sql"
	"errors"

	"github.com/google/uuid"
)

type Operation struct {
	ID         string `json:"operation_id"`
	Kind       string `json:"kind"`
	Status     string `json:"status"`
	Stage      string `json:"stage"`
	TargetID   string `json:"target_id"`
	BytesDone  int64  `json:"bytes_done"`
	BytesTotal *int64 `json:"bytes_total"`
	Reason     string `json:"reason"`
	ResultID   string `json:"result_id"`
	CreatedAt  string `json:"created_at"`
	UpdatedAt  string `json:"updated_at"`
}

func (l *Library) StartOperation(ctx context.Context, kind, targetID string, run func(context.Context) (string, error)) (string, error) {
	id := uuid.NewString()
	now := libraryNow()
	err := l.startJob(ctx, id, kind, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `INSERT INTO backup_operations(id,kind,status,stage,target_id,request_id,request_digest,created_at,updated_at) VALUES(?,?,'queued','queued',?,?,coalesce((SELECT digest FROM backup_requests WHERE request_key=?),''),?,?)`, id, kind, targetID, RequestKey(ctx), RequestKey(ctx), now, now)
		return err
	}, run)
	return id, err
}

func (l *Library) startJob(ctx context.Context, id, kind string, prepare func(*sql.Tx) error, run func(context.Context) (string, error)) error {
	l.stop.Lock()
	defer l.stop.Unlock()
	if kind == "migrate_storage" {
		if l.StoreID() == "" {
			return unavailableLibrary("store_unavailable")
		}
		if l.review.Load() {
			return unavailableLibrary("reconciliation_required")
		}
	} else if kind != "reconcile" {
		if err := l.Ready(); err != nil {
			return err
		}
	} else if l.StoreID() == "" {
		return unavailableLibrary("store_unavailable")
	}
	tx, err := l.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err = prepare(tx); err != nil {
		return err
	}
	if err = RecordRequestTx(ctx, tx, "operation", id); err != nil {
		return err
	}
	if err = tx.Commit(); err != nil {
		return err
	}
	l.jobs.Go(func() {
		if _, err := l.db.Exec(`UPDATE backup_operations SET status='running',stage=?,updated_at=? WHERE id=?`, kind, libraryNow(), id); err != nil {
			return
		}
		runCtx := l.ctx
		// A manual copy retry has its own operation; never rewrite the original
		// batch’s historical progress or result while the retry is in flight.
		if kind == "retry_copy" {
			reporter := newProgressReporter(func(p ProgressObservation) {
				_, _ = l.db.ExecContext(l.ctx, `UPDATE backup_operations SET stage=?,
 bytes_done=CASE WHEN ?='copying' THEN coalesce(?,0) ELSE bytes_done END,
 bytes_total=CASE WHEN ?='copying' THEN ? ELSE bytes_total END,updated_at=? WHERE id=? AND status='running'`,
					p.Phase, p.Phase, p.BytesDone, p.Phase, p.BytesTotal, libraryNow(), id)
			})
			runCtx = withProgress(runCtx, reporter.observe)
		}
		result, err := run(runCtx)
		status, stage, reason := "succeeded", "completed", ""
		if err != nil {
			status, stage, reason = "failed", kind, libraryReason(err)
			if l.review.Load() || errors.Is(err, context.Canceled) {
				status = "needs_review"
			}
		}
		_, _ = l.db.Exec(`UPDATE backup_operations SET status=?,stage=?,result_id=?,reason=?,updated_at=? WHERE id=? AND status='running'`, status, stage, result, reason, libraryNow(), id)
	})
	return nil
}

func (l *Library) Operation(ctx context.Context, id string) (Operation, error) {
	var op Operation
	err := l.db.QueryRowContext(ctx, `SELECT id,kind,status,stage,target_id,bytes_done,bytes_total,reason,result_id,created_at,updated_at FROM backup_operations WHERE id=?`, id).Scan(&op.ID, &op.Kind, &op.Status, &op.Stage, &op.TargetID, &op.BytesDone, &op.BytesTotal, &op.Reason, &op.ResultID, &op.CreatedAt, &op.UpdatedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return op, missingLibrary()
	}
	return op, err
}
