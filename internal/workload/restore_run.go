package workload

import (
	"context"
	"database/sql"
	"encoding/json"
	"slices"
	"time"

	"github.com/kongshan4219/stackpier/internal/workload/driver"
)

func flagRestoreReview(ctx context.Context, tx *sql.Tx, taskID string) error {
	_, err := tx.ExecContext(ctx, `UPDATE backup_restores SET phase='needs_review',revision=revision+1
		WHERE task_id=? AND phase IN ('deploying_files','uploading','restoring','publish_intent')`, taskID)
	return err
}

func (r *projectRun) restoreProgress(ctx context.Context, stage string, receipt *driver.RestoreReceipt) error {
	in := r.w.InitialBackup
	if stage == "restoring" || stage == "publish_intent" {
		if err := r.o.library.Journal(ctx, in.ID, stage, r.w.ID, r.w.ServerID); err != nil {
			return err
		}
	}
	var data any
	if receipt != nil {
		b, _ := json.Marshal(receipt)
		data = string(b)
	}
	res, err := r.o.workloads.db.ExecContext(ctx, `UPDATE backup_restores SET phase=?,receipt_json=coalesce(?,receipt_json),task_id=?,revision=revision+1
        WHERE id=? AND phase=? AND binding_digest=? AND EXISTS (SELECT 1 FROM tasks WHERE id=? AND status='running')`,
		stage, data, r.job.Task.ID, in.ID, in.Phase, r.input.Scope["0/restore/binding"], r.job.Task.ID)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n != 1 {
		return projectConflict("result_unknown")
	}
	in.Phase = stage
	return nil
}

// Placeholder for slice 3B compilation; slice 3C implements the full 4-step
// upload/restore.sh/safe-extract executor.
func (r *projectRun) restoreData(ctx context.Context, site driver.Site, v *restorePreview, stage string, hashes []string) (driver.Site, error) {
	return site, incompatible("restore_not_ready")
}

func restoreConsumed(w Workload, site driver.Site) bool {
	in := w.InitialBackup
	if in == nil || in.Phase == "consumed" {
		return true
	}
	receipt := site.Restore
	return receipt != nil && receipt.Phase == "consumed" && receipt.ID == in.ID && receipt.BackupID == in.BackupID &&
		receipt.Version == in.Target && site.Release != nil && receipt.Task == site.Release.Task && receipt.Revision == site.Release.Revision &&
		objectHash(receipt.Identity) == objectHash(identity(w)) && receipt.AwaitingStart == slices.Contains([]string{"stopped", "disabled"}, w.Runtime.PendingDesired)
}

func consumeRestore(ctx context.Context, tx *sql.Tx, w Workload, receipt *driver.RestoreReceipt) error {
	if w.InitialBackup == nil || w.InitialBackup.Phase == "consumed" {
		return nil
	}
	if receipt == nil {
		return projectConflict("result_unknown")
	}
	b, _ := json.Marshal(receipt)
	now := time.Now().UTC().Format(time.RFC3339Nano)
	res, err := tx.ExecContext(ctx, `UPDATE backup_restores SET phase='consumed',consumed_at=?,receipt_json=?,awaiting_start=?,revision=revision+1
     WHERE id=? AND workload_id=? AND phase IN ('publish_intent','needs_review') AND task_id=? AND manifest_digest=?`,
		now, string(b), receipt.AwaitingStart, receipt.ID, w.ID, w.Runtime.ReleaseTask, receipt.ManifestDigest)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n != 1 {
		return projectConflict("result_unknown")
	}
	if _, err = tx.ExecContext(ctx, `DELETE FROM backup_refs WHERE holder_kind='restore' AND holder_id=?`, receipt.ID); err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, "DELETE FROM backup_claims WHERE operation_id=? AND workload_id=?", receipt.ID, w.ID)
	return err
}

func (r *projectRun) completeRestore(ctx context.Context, tx *sql.Tx) error {
	if r.w.InitialBackup == nil || r.receipt == nil {
		return nil
	}
	if r.w.restoreTarget() != 0 {
		return consumeRestore(ctx, tx, r.w, r.receipt)
	}
	b, _ := json.Marshal(r.receipt)
	_, err := tx.ExecContext(ctx, "UPDATE backup_restores SET awaiting_start=?,receipt_json=?,revision=revision+1 WHERE id=? AND phase='consumed'", r.receipt.AwaitingStart, string(b), r.w.InitialBackup.ID)
	return err
}
