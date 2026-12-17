package certificate

import (
	"context"
	"database/sql"

	"github.com/kongshan4219/stackpier/internal/certificate/material"
)

// A platform rollback can rewind local intent, never the CA or Cloudflare.
// Freeze external effects before consuming the installer's restore marker.
func PauseRestored(ctx context.Context, db *sql.DB, dir string) error {
	if err := material.Rebind(ctx, db, dir); err != nil {
		return err
	}
	s := New(db, dir, Options{})
	all, e := ids(ctx, db, `SELECT id FROM certificate_runs r WHERE status IN ('pending','running')
 OR json_extract(data_json,'$.next_retry_at') IS NOT NULL
 OR (status='needs_review' AND NOT EXISTS(SELECT 1 FROM certificate_runs c
 WHERE c.parent_run_id=r.id AND c.stage<>'notification'))`)
	if e != nil {
		return e
	}
	// Only bind identities after the complete snapshot has been verified,
	// under the startup storage locks. A later directory change must still
	// fail the ordinary worker check. Do not adopt unrelated config edits.
	var frozen []*execution
	for _, id := range all {
		r, err := readRun(ctx, db, id)
		if err != nil {
			return err
		}
		previous := encode(r)
		if r.CertificateID != nil && r.Stage != "cleanup" && r.Stage != "notification" {
			c, err := readRecord(ctx, db, *r.CertificateID)
			if err != nil {
				return err
			}
			if c.Revision == r.Definition.Revision && value(c.Current) == value(r.BeforeVersionID) && c.DirectoryName == r.Definition.DirectoryName {
				_, r.Identity, err = s.files.Inspect(ctx, c.ID, c.DirectoryName)
				if err != nil {
					return err
				}
				if c.AutoRenew {
					r.Definition.Revision++
					r.Definition.AutoRenew = false
				}
			}
		}
		if r.Status != "needs_review" {
			now := s.now()
			r.review("outcome_unknown")
			r.EndedAt = &now
		}
		r.VerifyOnly = true
		if previous != encode(r) {
			frozen = append(frozen, r)
		}
	}
	return s.transaction(ctx, func(tx *sql.Tx) error {
		for _, r := range frozen {
			if err := s.save(ctx, tx, r); err != nil {
				return err
			}
		}
		if _, e = tx.ExecContext(ctx, `UPDATE certificate_notifications SET status='failed',next_retry_at=NULL WHERE status='pending'`); e != nil {
			return e
		}
		if _, e = tx.ExecContext(ctx, `UPDATE certificates SET auto_renew=0,revision=revision+1 WHERE auto_renew=1`); e != nil {
			return e
		}
		now := stamp(s.now())
		var hasSync bool
		if e = tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM sqlite_schema WHERE name='certificate_sync_targets')`).Scan(&hasSync); e != nil {
			return e
		}
		if hasSync {
			if _, e = tx.ExecContext(ctx, `DELETE FROM certificate_sync_pending`); e != nil {
				return e
			}
			if _, e = tx.ExecContext(ctx, `UPDATE certificate_sync_targets SET frozen=1,needs_review=1,auto_sync=0,reason='authorization_frozen',revision=revision+1,updated_at=?`, now); e != nil {
				return e
			}
			if _, e = tx.ExecContext(ctx, `UPDATE certificate_sync_tasks SET active=0,result='needs_review',reason='outcome_unknown',updated_at=? WHERE active=1`, now); e != nil {
				return e
			}
			if _, e = tx.ExecContext(ctx, `UPDATE tasks SET status='failed',error_code='TASK_INTERRUPTED',error_message='task interrupted by platform restore',finished_at=? WHERE action='certificate_sync' AND status IN ('pending','running')`, now); e != nil {
				return e
			}
			if _, e = tx.ExecContext(ctx, `UPDATE certificate_sync_notifications SET status='failed',next_retry_at=NULL,updated_at=? WHERE status='pending'`, now); e != nil {
				return e
			}
		}
		return nil
	})
}
