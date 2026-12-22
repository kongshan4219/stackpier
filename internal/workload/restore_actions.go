package workload

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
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
	TaskID        string   `json:"task_id,omitempty"`
	SystemdUnit   string   `json:"systemd_unit,omitempty"`
	ConsumedAt    *string  `json:"consumed_at"`
	AwaitingStart bool     `json:"awaiting_start"`
	Verification  string   `json:"verification"`
	VerifiedAt    *string  `json:"verified_at"`
	Checks        []string `json:"checks"`
	FileVerified  bool     `json:"file_verified"`
	Published     bool     `json:"published"`
	receipt       *driver.RestoreReceipt
}

func (o *Operations) RestoreStatus(ctx context.Context, id string) (RestoreStatus, error) {
	var s RestoreStatus
	var raw, checks string
	err := o.workloads.db.QueryRowContext(ctx, `SELECT r.id,r.workload_id,r.backup_id,r.template_id,r.target_version,r.restore_mode,r.extract_subdir,r.approval_digest,r.phase,r.revision,
        coalesce(r.task_id,''),coalesce(r.systemd_unit,''),r.consumed_at,r.awaiting_start,
        r.verification,r.verified_at,coalesce(r.receipt_json,'null'),b.verified_at IS NOT NULL,
        coalesce(r.checks_json,'[]')
        FROM backup_restores r LEFT JOIN workload_backups b ON b.id=r.backup_id WHERE r.workload_id=?`, id).
		Scan(&s.ID, &s.WorkloadID, &s.BackupID, &s.TemplateID, &s.Target, &s.RestoreMode, &s.ExtractSubdir, &s.ApprovalDigest, &s.Phase, &s.Revision,
			&s.TaskID, &s.SystemdUnit, &s.ConsumedAt, &s.AwaitingStart, &s.Verification, &s.VerifiedAt, &raw, &s.FileVerified, &checks)
	if errors.Is(err, sql.ErrNoRows) {
		return s, resourceNotFound("restore", id)
	}
	if err != nil {
		return s, err
	}
	if json.Unmarshal([]byte(raw), &s.receipt) != nil {
		return s, projectConflict("result_unknown")
	}
	s.Checks = []string{}
	_ = json.Unmarshal([]byte(checks), &s.Checks)
	s.Published = s.ConsumedAt != nil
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
	raw, _ := json.Marshal(in.Checks)
	state := "failed"
	if *in.Passed {
		state = "passed"
	}
	tx, err := o.workloads.db.BeginTx(ctx, nil)
	if err != nil {
		return none, err
	}
	defer tx.Rollback()
	if err = checkBackupClaim(ctx, tx, s.WorkloadID); err != nil {
		return none, err
	}
	now := time.Now().UTC().Format(time.RFC3339Nano)
	res, err := tx.ExecContext(ctx, `UPDATE backup_restores SET verification=?,verified_at=?,checks_json=?,revision=revision+1
        WHERE id=? AND revision=? AND phase='consumed' AND awaiting_start=0 AND NOT EXISTS(SELECT 1 FROM tasks WHERE workload_id=? AND status IN ('pending','running'))`,
		state, now, string(raw), s.ID, s.Revision, s.WorkloadID)
	if err != nil {
		return none, err
	}
	if n, _ := res.RowsAffected(); n != 1 {
		return none, projectConflict("revision_changed")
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

func (o *Operations) ReconcileRestore(ctx context.Context, id string) (RestoreStatus, error) {
	var none RestoreStatus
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
	site, err := o.restoreRemote(ctx, w, driver.ProjectCommand{Op: "restore_reconcile"})
	if err != nil {
		return none, err
	}
	receipt := site.Restore
	if receipt != nil && receipt.Phase == "consumed" && s.Phase != "consumed" {
		if _, err = o.Sync(ctx, id); err != nil {
			return none, err
		}
		fresh, err := o.RestoreStatus(ctx, id)
		if err == nil && !fresh.Published {
			return none, projectConflict("result_unknown")
		}
		return fresh, err
	}
	if receipt != nil && receipt.Phase == "failed" && s.Phase != "failed" {
		b, _ := json.Marshal(receipt)
		if _, err = o.workloads.db.ExecContext(ctx, `UPDATE backup_restores SET phase='failed',receipt_json=?,revision=revision+1 WHERE id=? AND revision=?`, string(b), s.ID, s.Revision); err != nil {
			return none, err
		}
		return o.RestoreStatus(ctx, id)
	}
	return none, projectConflict("result_unknown")
}
