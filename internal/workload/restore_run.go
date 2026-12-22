package workload

import (
	"context"
	"database/sql"
	"encoding/json"
	"os"
	"slices"
	"strings"
	"time"

	"github.com/kongshan4219/stackpier/internal/backup"
	"github.com/kongshan4219/stackpier/internal/workload/driver"
)

func flagRestoreReview(ctx context.Context, tx *sql.Tx, taskID string) error {
	_, err := tx.ExecContext(ctx, `UPDATE backup_restores SET phase='needs_review',revision=revision+1
		WHERE task_id=? AND phase IN ('deploying_files','uploading','restoring','publish_intent')`, taskID)
	return err
}

func (r *projectRun) markRestoreFailed(ctx context.Context, receipt *driver.RestoreReceipt) {
	in := r.w.InitialBackup
	if in == nil {
		return
	}
	var data any
	if receipt != nil {
		b, _ := json.Marshal(receipt)
		data = string(b)
	}
	_, _ = r.o.workloads.db.ExecContext(context.WithoutCancel(ctx), `UPDATE backup_restores SET phase='failed',receipt_json=coalesce(?,receipt_json),revision=revision+1
		WHERE id=? AND binding_digest=? AND phase IN ('bound','deploying_files','uploading','restoring')`,
		data, in.ID, r.input.Scope["0/restore/binding"])
	in.Phase = "failed"
}

func (r *projectRun) restoreProgress(ctx context.Context, stage, systemdUnit string, receipt *driver.RestoreReceipt) error {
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
	res, err := r.o.workloads.db.ExecContext(ctx, `UPDATE backup_restores SET phase=?,systemd_unit=CASE WHEN ?!='' THEN ? ELSE systemd_unit END,receipt_json=coalesce(?,receipt_json),task_id=?,revision=revision+1
        WHERE id=? AND phase=? AND binding_digest=? AND EXISTS (SELECT 1 FROM tasks WHERE id=? AND status='running')`,
		stage, systemdUnit, systemdUnit, data, r.job.Task.ID, in.ID, in.Phase, r.input.Scope["0/restore/binding"], r.job.Task.ID)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n != 1 {
		return projectConflict("result_unknown")
	}
	in.Phase = stage
	return nil
}

func (r *projectRun) defaultWorkloadRunUser() string {
	if r.w.Type == TypeDockerCompose {
		return "root"
	}
	if user := strings.TrimSpace(r.input.Program.RunUser); user != "" {
		return user
	}
	return "root"
}

// restoreData executes steps 2 (upload & verify archive) and 3 (restore.sh
// script execution or safe relative-subdir extraction) strictly AFTER template
// files are synced and strictly BEFORE publish starts the service.
func (r *projectRun) restoreData(ctx context.Context, site driver.Site, v *restorePreview, _ string, _ []string) (driver.Site, error) {
	in := r.w.InitialBackup
	if v == nil || v.ID != in.ID || in.Target != r.input.Target || v.BindingDigest != r.input.Scope["0/restore/binding"] ||
		site.Release != nil || site.Plan != nil || site.Manifest == nil || site.Manifest.Version != in.Target {
		return site, projectConflict("preview_stale")
	}
	if r.o.library == nil {
		return site, incompatible("source_unverified")
	}
	if err := backup.EnsureActiveV2(ctx, r.o.workloads.db); err != nil {
		return site, err
	}

	limits := r.o.limits()
	execReq := driver.RestoreExecutionRequest{
		RestoreID:      in.ID,
		BackupID:       in.BackupID,
		Version:        in.Target,
		Revision:       r.input.Revision,
		TaskID:         r.job.Task.ID,
		ManifestDigest: v.ManifestDigest,
		ApprovalDigest: v.ApprovalDigest,
		Identity:       identity(r.w),
		RestoreMode:    v.RestoreMode,
		ExtractSubdir:  v.ExtractSubdir,
		MaxBytes:       limits.MaxItemBytes,
		MaxEntries:     limits.MaxEntries,
		TimeoutSec:     limits.ExportTimeoutSec,
		RunAs:          r.defaultWorkloadRunUser(),
	}

	if v.RestoreMode == "script" {
		cfg, err := backup.LoadTemplateBackupConfig(ctx, r.o.workloads.db, r.w.TemplateID, limits)
		if err != nil {
			return site, err
		}
		st, err := r.o.library.CheckTemplateApproval(ctx, r.w.TemplateID, in.Target)
		if err != nil {
			return site, err
		}
		if !st.HasRestoreScript {
			return site, incompatible("restore_script_missing")
		}
		if st.Status != "approved" || st.SecurityConfigDigest != v.ApprovalDigest {
			return site, projectConflict("approval_required")
		}
		chain, err := r.o.workloads.templates.Chain(ctx, r.w.TemplateID, in.Target, in.Target)
		if err != nil || len(chain) == 0 {
			return site, incompatible("snapshot_missing")
		}
		restoreSHA := ""
		for _, entry := range chain[len(chain)-1].Entries {
			if entry.Path == backup.RestoreScriptFile && entry.Type == "file" {
				restoreSHA = entry.SHA
				break
			}
		}
		if restoreSHA == "" {
			return site, incompatible("restore_script_missing")
		}
		env := make(map[string]string, len(cfg.EnvNames))
		for _, key := range cfg.EnvNames {
			if backup.IsForbiddenEnvName(key) {
				return site, projectConflict("env_forbidden")
			}
			val, ok := r.input.Env[key]
			if !ok {
				return site, projectConflict("missing_credentials")
			}
			env[key] = val
		}
		execReq.RestoreScriptSHA = restoreSHA
		execReq.RunAs = cfg.RunAs
		execReq.ContainerAccess = cfg.ContainerAccess
		execReq.Env = env
		if cfg.TimeoutSec > 0 && (execReq.TimeoutSec == 0 || cfg.TimeoutSec < execReq.TimeoutSec) {
			execReq.TimeoutSec = cfg.TimeoutSec
		}
		if cfg.MaxBytes > 0 && (execReq.MaxBytes == 0 || cfg.MaxBytes < execReq.MaxBytes) {
			execReq.MaxBytes = cfg.MaxBytes
		}
		if cfg.ContainerAccess && r.w.Type == TypeDockerCompose {
			execReq.ComposeProject = driver.ManagedComposeProjectName(r.w.Slug)
			if r.ref.ComposeEngine != nil {
				execReq.ComposeEndpoint = r.ref.ComposeEngine.Endpoint
			}
		}
	}

	if execReq.TimeoutSec <= 0 {
		execReq.TimeoutSec = backup.DefaultTemplateTimeoutSec
	}
	if execReq.MaxBytes <= 0 {
		execReq.MaxBytes = backup.DefaultTemplateMaxBytes
	}

	// Open verified backup record and pack deterministically into a temp file.
	rd, err := r.o.library.Open(ctx, in.BackupID)
	if err != nil {
		return site, err
	}
	defer rd.Close()
	if rd.Record.ManifestDigest != v.ManifestDigest {
		return site, incompatible("source_unverified")
	}
	tmpTar, err := os.CreateTemp("", "stackpier-restore-*.tar.gz")
	if err != nil {
		return site, err
	}
	tmpTarPath := tmpTar.Name()
	defer func() {
		_ = tmpTar.Close()
		_ = os.Remove(tmpTarPath)
	}()
	archiveSHA, archiveSize, err := rd.WriteTarGz(tmpTar, execReq.MaxBytes)
	if err != nil {
		return site, err
	}
	if _, err := tmpTar.Seek(0, 0); err != nil {
		return site, err
	}
	execReq.ArchiveSHA = archiveSHA
	execReq.ArchiveSize = archiveSize

	// Step 2: Upload & verify backup archive.
	if err := r.restoreProgress(ctx, "uploading", "", nil); err != nil {
		return site, err
	}
	if err := r.o.systemd.UploadRestoreArchive(ctx, r.ref, execReq, tmpTar); err != nil {
		r.markRestoreFailed(ctx, nil)
		return site, err
	}

	// Step 3: Execute restore.sh OR safe relative-subdir extract.
	unitName := ""
	if v.RestoreMode == "script" {
		unitName = driver.RestoreSystemdUnitName(in.ID)
	}
	if err := r.restoreProgress(ctx, "restoring", unitName, nil); err != nil {
		return site, err
	}
	if v.RestoreMode == "script" {
		err = r.o.systemd.ExecuteRestoreScript(ctx, r.ref, execReq)
	} else {
		err = r.o.systemd.ExecuteRestoreExtract(ctx, r.ref, execReq)
	}
	if err != nil {
		r.markRestoreFailed(ctx, &driver.RestoreReceipt{
			RestoreBinding: driver.RestoreBinding{
				ID: in.ID, BackupID: in.BackupID, Version: in.Target, Revision: r.input.Revision,
				Task: r.job.Task.ID, ManifestDigest: v.ManifestDigest, ApprovalDigest: v.ApprovalDigest,
				RestoreMode: v.RestoreMode, ExtractSubdir: v.ExtractSubdir,
			},
			Identity: identity(r.w),
			Phase:    "failed",
		})
		return site, err
	}

	// Step 3 succeeded: prepare binding so Step 4 (publish) advances publish_intent -> consumed.
	r.restore = &driver.RestoreCommand{
		RestoreBinding: driver.RestoreBinding{
			ID:             in.ID,
			BackupID:       in.BackupID,
			Version:        in.Target,
			Revision:       r.input.Revision,
			Task:           r.job.Task.ID,
			ManifestDigest: v.ManifestDigest,
			ApprovalDigest: v.ApprovalDigest,
			RestoreMode:    v.RestoreMode,
			ExtractSubdir:  v.ExtractSubdir,
		},
	}
	return site, nil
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
