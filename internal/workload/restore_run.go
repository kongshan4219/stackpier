package workload

import (
	"context"
	"database/sql"
	"encoding/json"
	"slices"
	"time"

	"github.com/kongshan4219/stackpier/internal/backup"
	"github.com/kongshan4219/stackpier/internal/workload/driver"
)

func flagRestoreReview(ctx context.Context, tx *sql.Tx, taskID string) error {
	_, err := tx.ExecContext(ctx, `UPDATE backup_restores SET phase='needs_review',revision=revision+1
		WHERE task_id=? AND phase IN ('write_intent','publish_intent')`, taskID)
	return err
}

func (r *projectRun) restoreProgress(ctx context.Context, stage string, receipt *driver.RestoreReceipt) error {
	in := r.w.InitialBackup
	if stage == "write_intent" || stage == "publish_intent" {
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

// Initial data must never enter the Compose build context. It travels only
// after the final sync, under content digests, and is materialized separately.
func (r *projectRun) restoreData(ctx context.Context, site driver.Site, v *restorePreview, stage string, hashes []string) (driver.Site, error) {
	in := r.w.InitialBackup
	if v == nil || v.ID != in.ID || in.Target != r.input.Target || v.BindingDigest != r.input.Scope["0/restore/binding"] || site.Release != nil || site.Plan != nil || site.Manifest == nil || site.Manifest.Version != in.Target {
		return site, projectConflict("preview_stale")
	}
	if r.o.library == nil {
		return site, incompatible("source_unverified")
	}
	if in.Phase == "bound" {
		if err := r.restoreProgress(ctx, "preparing", nil); err != nil {
			return site, err
		}
	}
	rd, err := r.o.library.Open(ctx, in.BackupID)
	if err != nil {
		return site, err
	}
	defer rd.Close()
	if rd.Record.ManifestDigest != v.ManifestDigest || rd.Record.FormatID != v.Profile.FormatID || rd.Record.FormatVersion != v.Profile.FormatVersion {
		return site, incompatible("format_mismatch")
	}
	files := []backup.Entry{}
	if v.Profile.Mode == "copy_before_start" {
		files = rd.Entries
		sent := map[string]bool{}
		for _, h := range hashes {
			sent[h] = true
		}
		for _, e := range files {
			if e.Type != "file" || sent[e.SHA256] {
				continue
			}
			f, err := rd.OpenFile("payload", e.Path)
			if err != nil {
				return site, err
			}
			err = r.o.projectDriver(r.w.Type).PutProject(ctx, r.ref, stage, e.SHA256, f)
			f.Close()
			if err != nil {
				return site, err
			}
			sent[e.SHA256] = true
		}
	}
	list, err := json.Marshal(files)
	if err != nil {
		return site, err
	}
	r.restore = &driver.RestoreCommand{
		RestoreBinding: driver.RestoreBinding{ID: in.ID, BackupID: in.BackupID, Version: in.Target, Revision: r.input.Revision, Task: r.job.Task.ID, ManifestDigest: v.ManifestDigest, Target: v.TargetPath, FormatID: v.Format, Mode: v.Profile.Mode},
		Owner:          v.Profile.Owner, Permissions: v.Profile.Permissions, Entries: list,
	}
	if err = r.restoreProgress(ctx, "write_intent", nil); err != nil {
		return site, err
	}
	result, err := r.command(ctx, driver.ProjectCommand{Op: "restore_write", Stage: stage, Expected: &site, Restore: r.restore})
	if err != nil {
		return site, err
	}
	receipt := result.Restore
	if receipt == nil || receipt.RestoreBinding != r.restore.RestoreBinding || receipt.Phase != "written" || objectHash(receipt.Identity) != objectHash(identity(r.w)) ||
		v.Profile.Mode == "copy_before_start" && len(receipt.DirectoryID) != 2 || v.Format == "mysql-full-sql" && (len(receipt.SQLID) != 2 || len(files) != 1 || receipt.SQLSHA != files[0].SHA256) ||
		result.Release != nil || result.Plan != nil || result.Manifest == nil || objectHash(result.Manifest) != objectHash(site.Manifest) {
		return site, projectConflict("result_unknown")
	}
	if err = r.restoreProgress(ctx, "written", receipt); err != nil {
		return site, err
	}
	return result, nil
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
