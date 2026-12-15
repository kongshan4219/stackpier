package workload

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"time"

	"github.com/kongshan4219/stackpier/internal/backup"
	"github.com/kongshan4219/stackpier/internal/task"
	"github.com/kongshan4219/stackpier/internal/workload/driver"
)

type RestoreStatus struct {
	InitialBackup
	WorkloadID    string   `json:"workload_id"`
	TemplateID    string   `json:"template_id"`
	Revision      int      `json:"revision"`
	Format        string   `json:"format_id"`
	TargetPath    string   `json:"target"`
	TaskID        string   `json:"task_id,omitempty"`
	ConsumedAt    *string  `json:"consumed_at"`
	AwaitingStart bool     `json:"awaiting_start"`
	Verification  string   `json:"verification"`
	VerifiedAt    *string  `json:"verified_at"`
	CleanedAt     *string  `json:"cleaned_at"`
	Checks        []string `json:"checks"`
	FileVerified  bool     `json:"file_verified"`
	Written       bool     `json:"written"`
	Published     bool     `json:"published"`
	receipt       *driver.RestoreReceipt
}

func (o *Operations) RestoreStatus(ctx context.Context, id string) (RestoreStatus, error) {
	var s RestoreStatus
	var raw string
	var checks string
	err := o.workloads.db.QueryRowContext(ctx, `SELECT r.id,r.workload_id,r.backup_id,r.template_id,r.target_version,r.restore_profile_id,r.phase,r.revision,
        json_extract(r.profile_json,'$.format_id'),json_extract(r.profile_json,'$.target'),coalesce(r.task_id,''),r.consumed_at,r.awaiting_start,
        r.verification,r.verified_at,r.cleaned_at,coalesce(r.receipt_json,'null'),b.verified_at IS NOT NULL,
        coalesce(json_extract(r.profile_json,'$.checks'),'[]')
        FROM backup_restores r LEFT JOIN workload_backups b ON b.id=r.backup_id WHERE r.workload_id=?`, id).
		Scan(&s.ID, &s.WorkloadID, &s.BackupID, &s.TemplateID, &s.Target, &s.ProfileID, &s.Phase, &s.Revision, &s.Format, &s.TargetPath, &s.TaskID, &s.ConsumedAt, &s.AwaitingStart, &s.Verification, &s.VerifiedAt, &s.CleanedAt, &raw, &s.FileVerified, &checks)
	if errors.Is(err, sql.ErrNoRows) {
		return s, resourceNotFound("restore", id)
	}
	if err != nil {
		return s, err
	}
	if json.Unmarshal([]byte(raw), &s.receipt) != nil || json.Unmarshal([]byte(checks), &s.Checks) != nil {
		return s, projectConflict("result_unknown")
	}
	s.Written = s.receipt != nil && s.receipt.Mode == "copy_before_start"
	s.Published = s.ConsumedAt != nil
	s.Checks = (backup.RestoreProfile{FormatID: s.Format, Checks: s.Checks}).RequiredChecks()
	return s, nil
}

type VerificationInput struct {
	Passed   *bool    `json:"passed"`
	Checks   []string `json:"checks"`
	Note     string   `json:"note"`
	Revision int      `json:"revision"`
}

func (o *Operations) VerifyRestore(ctx context.Context, id string, in VerificationInput) (RestoreStatus, error) {
	var none RestoreStatus
	if in.Revision <= 0 {
		return none, validationError("revision", "required", "请提交当前恢复修订")
	}
	if in.Passed == nil || len(in.Checks) == 0 || len(in.Checks) > 100 || len(in.Note) > 2048 {
		return none, validationError("checks", "invalid_value", "请记录业务核验项及结果")
	}
	w, err := o.workloads.Get(ctx, id)
	if err != nil {
		return none, err
	}
	s, err := o.RestoreStatus(ctx, id)
	if err != nil {
		return none, err
	}
	if s.Phase != "consumed" || s.AwaitingStart || w.Runtime.Removed {
		return none, projectConflict("result_unknown")
	}
	if in.Revision != s.Revision {
		return none, projectConflict("revision_changed")
	}
	if *in.Passed {
		for _, key := range s.Checks {
			if !slices.Contains(in.Checks, key) {
				return none, validationError("checks", "missing_required", "请完成全部业务核验项")
			}
		}
	}
	_, secrets, _, err := o.reference(ctx, w)
	if err != nil {
		return none, err
	}
	for i, key := range in.Checks {
		if len(key) > 256 || strings.TrimSpace(key) == "" {
			return none, validationError("checks", "invalid_value", "请填写核验项")
		}
		in.Checks[i] = task.RedactString(key, secrets...)
	}
	in.Note = task.RedactString(in.Note, secrets...)
	raw, _ := json.Marshal(in)
	state := "failed"
	if *in.Passed {
		state = "passed"
	}
	return o.commitRestoreAction(ctx, s, state, string(raw), false)
}

func (o *Operations) commitRestoreAction(ctx context.Context, s RestoreStatus, state, checks string, clean bool) (RestoreStatus, error) {
	var none RestoreStatus
	tx, err := o.workloads.db.BeginTx(ctx, nil)
	if err != nil {
		return none, err
	}
	defer tx.Rollback()
	now := time.Now().UTC().Format(time.RFC3339Nano)
	var res sql.Result
	if clean {
		res, err = tx.ExecContext(ctx, `UPDATE backup_restores SET cleaned_at=?,receipt_json=json_set(receipt_json,'$.cleaned',json('true')),revision=revision+1
			WHERE id=? AND revision=? AND verification='passed' AND phase='consumed' AND cleaned_at IS NULL`, now, s.ID, s.Revision)
		state = "sql_cleaned"
	} else {
		if err = checkBackupClaim(ctx, tx, s.WorkloadID); err != nil {
			return none, err
		}
		res, err = tx.ExecContext(ctx, `UPDATE backup_restores SET verification=?,verified_at=?,checks_json=?,revision=revision+1
            WHERE id=? AND revision=? AND phase='consumed' AND awaiting_start=0 AND NOT EXISTS(SELECT 1 FROM tasks WHERE workload_id=? AND status IN ('pending','running'))`,
			state, now, checks, s.ID, s.Revision, s.WorkloadID)
	}
	if err != nil {
		return none, err
	}
	if n, _ := res.RowsAffected(); n != 1 {
		return none, projectConflict("revision_changed")
	}
	if clean {
		if _, err = tx.ExecContext(ctx, "DELETE FROM backup_claims WHERE operation_id=? AND reason='cleanup'", s.ID); err != nil {
			return none, err
		}
	}
	if _, err = tx.ExecContext(ctx, `INSERT INTO backup_events(operation_id,sequence,backup_id,kind,reason,created_at)
        SELECT ?1,coalesce(max(sequence),0)+1,?2,'restore',?3,?4 FROM backup_events WHERE operation_id=?1`, s.ID, s.BackupID, state, now); err != nil {
		return none, err
	}
	if err = backup.RecordRequestTx(ctx, tx, "restore", s.ID); err != nil {
		return none, err
	}
	if err = tx.Commit(); err != nil {
		return none, err
	}
	return o.RestoreStatus(ctx, s.WorkloadID)
}

func (o *Operations) restoreRemote(ctx context.Context, w Workload, command driver.ProjectCommand) (driver.Site, error) {
	release, err := o.servers.Observe(ctx, w.ServerID)
	if err != nil {
		return driver.Site{}, err
	}
	defer release()
	ref, _, _, err := o.reference(ctx, w)
	if err != nil {
		return driver.Site{}, err
	}
	probe, cancel := o.queryContext(ctx)
	defer cancel()
	r := projectRun{o: o, w: w, ref: ref}
	return r.command(probe, command)
}

func (o *Operations) CleanRestore(ctx context.Context, id, token string, preview bool) (any, error) {
	if _, active := o.restoreActions.LoadOrStore(id, true); active {
		return nil, busy("")
	}
	defer o.restoreActions.Delete(id)
	s, err := o.RestoreStatus(ctx, id)
	if err != nil {
		return nil, err
	}
	w, err := o.workloads.Get(ctx, id)
	if err != nil {
		return nil, err
	}
	reason := ""
	receipt := s.receipt
	var inspected driver.Site
	scope := map[string]any{"workload_id": id, "backup_id": s.BackupID, "restore_id": s.ID, "revision": s.Revision, "path": "sql/all_databases.sql"}
	switch {
	case s.Verification != "passed":
		reason = "verification_required"
	case s.Phase != "consumed" || s.CleanedAt != nil || s.AwaitingStart || s.Format != "mysql-full-sql" || s.TargetPath != "sql" || receipt == nil || len(receipt.SQLID) != 2 || receipt.SQLSHA == "":
		reason = "unsafe_target"
	case w.ServerDeleting || w.Runtime.Removed || w.Runtime.blockReason() != "":
		reason = "source_unverified"
	default:
		scope["file_identity"] = receipt.SQLID
		scope["sha256"] = receipt.SQLSHA
		scope["receipt_digest"] = objectHash(receipt)
		srv, e := o.servers.GetByID(ctx, w.ServerID)
		if e != nil {
			return nil, e
		}
		scope["destination_digest"] = objectHash([]any{w.ServerID, srv.Host, srv.Port, srv.ManagedRoot, srv.HostKeyFingerprint})
		inspected, e = o.restoreRemote(ctx, w, driver.ProjectCommand{Op: "restore_cleanup_preview", ExpectedRestore: receipt})
		if e != nil || objectHash(inspected.Restore) != objectHash(receipt) || !publishedIntact(w, inspected) ||
			inspected.Compose == nil || w.Runtime.Compose.MountSHA == "" || inspected.Compose.Proof.MountSHA != w.Runtime.Compose.MountSHA {
			reason = "source_unverified"
		} else {
			scope["publication_digest"] = objectHash([]any{inspected.Release, inspected.Compose.Proof})
		}
	}
	if preview {
		var blockers []map[string]any
		if reason != "" {
			blockers = append(blockers, map[string]any{"reason": reason})
		}
		return backup.Preview("restore_cleanup", scope, blockers, nil), nil
	}
	if reason != "" {
		return nil, projectConflict(reason)
	}
	if err = backup.Confirm("restore_cleanup", scope, token); err != nil {
		return nil, err
	}
	res, err := o.workloads.db.ExecContext(ctx, `INSERT OR IGNORE INTO backup_claims(workload_id,operation_id,server_id,reason)
        SELECT workload_id,id,?,'cleanup' FROM backup_restores WHERE id=? AND revision=? AND verification='passed' AND cleaned_at IS NULL
        AND NOT EXISTS(SELECT 1 FROM tasks WHERE workload_id=? AND status IN ('pending','running'))
        AND NOT EXISTS(SELECT 1 FROM server_deletions WHERE server_id=? AND status='running')`, w.ServerID, s.ID, s.Revision, id, w.ServerID)
	if err != nil {
		return nil, err
	}
	if n, _ := res.RowsAffected(); n != 1 {
		return nil, busy("")
	}
	site, err := o.restoreRemote(ctx, w, driver.ProjectCommand{Op: "restore_cleanup", ExpectedRestore: receipt, Expected: &inspected})
	if err != nil {
		return nil, err
	}
	expected := *receipt
	expected.Cleaned = true
	if objectHash(site.Restore) != objectHash(expected) {
		return nil, projectConflict("result_unknown")
	}
	return o.commitRestoreAction(ctx, s, "", "", true)
}

func (o *Operations) ReconcileRestore(ctx context.Context, id string) (RestoreStatus, error) {
	var none RestoreStatus
	// A probe may complete a previous receipt. It cannot race a live cleanup
	// for that same restore, or release its claim while the unlink is in flight.
	if _, active := o.restoreActions.LoadOrStore(id, true); active {
		return none, busy("")
	}
	defer o.restoreActions.Delete(id)
	s, err := o.RestoreStatus(ctx, id)
	if err != nil {
		return none, err
	}
	w, err := o.workloads.Get(ctx, id)
	if err != nil {
		return none, err
	}
	if w.Touched == 0 || w.InitialBackup == nil || w.InitialBackup.ID != s.ID || w.restoreAbandoned() {
		return none, projectConflict("source_unverified")
	}
	// Reserve the same instance as Enqueue before opening SSH. A prior owner
	// can be resumed only for this exact restore ID. Keep durable claims intact
	// until their matching evidence has been reconciled.
	var claim string
	err = o.workloads.db.QueryRowContext(ctx, `INSERT INTO backup_claims(workload_id,operation_id,server_id,reason)
		SELECT r.workload_id,r.id,w.server_id,'restore_probe' FROM backup_restores r JOIN workloads w ON w.id=r.workload_id
		WHERE r.id=? AND r.revision=? AND w.id=? AND w.server_id=?
		AND NOT EXISTS(SELECT 1 FROM tasks WHERE workload_id=w.id AND status IN ('pending','running'))
		AND NOT EXISTS(SELECT 1 FROM server_deletions WHERE server_id=w.server_id AND status='running')
		ON CONFLICT(workload_id) DO UPDATE SET reason=backup_claims.reason
		WHERE backup_claims.operation_id=excluded.operation_id AND backup_claims.server_id=excluded.server_id
		AND backup_claims.reason IN ('restore_probe','needs_review','cleanup') RETURNING reason`, s.ID, s.Revision, id, w.ServerID).Scan(&claim)
	if errors.Is(err, sql.ErrNoRows) {
		return none, busy("")
	}
	if err != nil {
		return none, err
	}
	if claim == "restore_probe" {
		defer o.workloads.db.ExecContext(context.WithoutCancel(ctx), "DELETE FROM backup_claims WHERE operation_id=? AND reason='restore_probe'", s.ID)
	}
	site, err := o.restoreRemote(ctx, w, driver.ProjectCommand{Op: "restore_reconcile"})
	if err != nil {
		return none, err
	}
	receipt := site.Restore
	if receipt == nil {
		if s.Phase != "needs_review" || s.receipt != nil || s.Published || site.Unit != "absent" || site.Release != nil || site.Plan != nil ||
			site.Manifest == nil || site.Manifest.Version != s.Target || !w.ownsManifest(site) || !w.Runtime.knownManifest(site) {
			return none, projectConflict("result_unknown")
		}
		for _, e := range site.Entries {
			if top(e.Path) == s.TargetPath || s.Format == "mysql-full-sql" && top(e.Path) == "data" {
				return none, projectConflict("unsafe_target")
			}
		}
		return o.resumeRestore(ctx, s, "preparing", nil)
	}
	if receipt.ID != s.ID || receipt.BackupID != s.BackupID || receipt.Version != s.Target || objectHash(receipt.Identity) != objectHash(identity(w)) {
		return none, projectConflict("result_unknown")
	}
	if receipt.Phase == "consumed" && s.Phase != "consumed" {
		if _, err = o.Sync(ctx, id); err != nil {
			return none, err
		}
		fresh, err := o.RestoreStatus(ctx, id)
		if err == nil && !fresh.Published {
			return none, projectConflict("result_unknown")
		}
		return fresh, err
	}
	if receipt.Phase == "consumed" && s.Phase == "consumed" {
		if s.receipt == nil || !publishedIntact(w, site) {
			return none, projectConflict("result_unknown")
		}
		expected := *s.receipt
		expected.Cleaned = receipt.Cleaned
		expected.AwaitingStart = receipt.AwaitingStart
		if objectHash(expected) != objectHash(receipt) || s.CleanedAt != nil && !receipt.Cleaned || !s.AwaitingStart && receipt.AwaitingStart {
			return none, projectConflict("result_unknown")
		}
		if s.AwaitingStart && !receipt.AwaitingStart {
			if site.Unit != "running" && site.Unit != "enabled" {
				return none, projectConflict("result_unknown")
			}
			data, _ := json.Marshal(receipt)
			res, err := o.workloads.db.ExecContext(ctx, `UPDATE backup_restores SET awaiting_start=0,receipt_json=?,revision=revision+1
				WHERE id=? AND revision=? AND phase='consumed' AND awaiting_start=1
				AND NOT EXISTS(SELECT 1 FROM tasks WHERE workload_id=? AND status IN ('pending','running'))`, string(data), s.ID, s.Revision, id)
			if err != nil {
				return none, err
			}
			if n, _ := res.RowsAffected(); n != 1 {
				return none, projectConflict("result_unknown")
			}
			return o.RestoreStatus(ctx, id)
		}
		if receipt.Cleaned && s.CleanedAt == nil && s.Verification == "passed" {
			return o.commitRestoreAction(ctx, s, "", "", true)
		}
		if claim == "cleanup" {
			check, err := o.restoreRemote(ctx, w, driver.ProjectCommand{Op: "restore_cleanup_preview", ExpectedRestore: receipt})
			if err != nil || objectHash(check.Restore) != objectHash(receipt) {
				return none, projectConflict("result_unknown")
			}
			if _, err = o.workloads.db.ExecContext(ctx, "DELETE FROM backup_claims WHERE operation_id=? AND reason='cleanup'", s.ID); err != nil {
				return none, err
			}
		}
		return s, nil
	}
	if !s.Published && site.Release == nil && site.Unit == "absent" && receipt.Task == s.TaskID && (receipt.Phase == "write_intent" || receipt.Phase == "written") {
		return o.resumeRestore(ctx, s, receipt.Phase, receipt)
	}
	return none, projectConflict("result_unknown")
}

func (o *Operations) resumeRestore(ctx context.Context, s RestoreStatus, phase string, receipt *driver.RestoreReceipt) (RestoreStatus, error) {
	var none RestoreStatus
	var data, digest any
	if receipt != nil {
		b, _ := json.Marshal(receipt)
		data, digest = string(b), receipt.ManifestDigest
	}
	tx, err := o.workloads.db.BeginTx(ctx, nil)
	if err != nil {
		return none, err
	}
	defer tx.Rollback()
	res, err := tx.ExecContext(ctx, `UPDATE backup_restores SET phase=?,receipt_json=?,revision=revision+1 WHERE id=? AND revision=? AND task_id=? AND manifest_digest=coalesce(?,manifest_digest)
            AND NOT EXISTS(SELECT 1 FROM tasks WHERE workload_id=? AND status IN ('pending','running'))`, phase, data, s.ID, s.Revision, s.TaskID, digest, s.WorkloadID)
	if err != nil {
		return none, err
	}
	if n, _ := res.RowsAffected(); n != 1 {
		return none, projectConflict("result_unknown")
	}
	if _, err = tx.ExecContext(ctx, "DELETE FROM backup_claims WHERE operation_id=? AND reason='needs_review'", s.ID); err != nil {
		return none, err
	}
	if err = tx.Commit(); err != nil {
		return none, err
	}
	return o.RestoreStatus(ctx, s.WorkloadID)
}
