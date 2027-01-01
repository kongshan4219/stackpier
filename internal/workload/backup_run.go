package workload

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"io"
	"time"

	"github.com/google/uuid"

	"github.com/kongshan4219/stackpier/internal/apperr"
	"github.com/kongshan4219/stackpier/internal/backup"
	"github.com/kongshan4219/stackpier/internal/task"
	"github.com/kongshan4219/stackpier/internal/workload/driver"
)

type backupJob struct {
	Run    backup.Run
	Resume bool
}

type attemptEvidence struct {
	RequestID        string    `json:"request_id"`
	Scope            string    `json:"scope"`
	SystemdUnit      string    `json:"systemd_unit,omitempty"`
	ArchiveSHA       string    `json:"archive_sha256,omitempty"`
	ArchiveSize      int64     `json:"archive_size,omitempty"`
	UncompressedSize int64     `json:"uncompressed_size,omitempty"`
	EntryCount       int       `json:"entry_count,omitempty"`
	StartedAt        time.Time `json:"started_at"`
	SealedAt         time.Time `json:"sealed_at"`
	Resolvable       bool      `json:"resolvable"`
	FailureReason    string    `json:"failure_reason,omitempty"`
}

func (o *Operations) EnqueueBackup(ctx context.Context, run backup.Run) (string, error) {
	return o.admitBackup(ctx, run, false)
}

func (o *Operations) ReconcileBackup(ctx context.Context, run backup.Run) (string, error) {
	return o.admitBackup(ctx, run, true)
}

func frozenSource(p publishedInputs, r backup.Run, resume bool) bool {
	s := r.Source
	// Operational tuning applies to the next run, not a queued export.
	// Existing reconciliation remains compatible: it never reruns backup.sh.
	if !resume && (p.source.TimeoutSec != s.TimeoutSec || p.source.MaxBytes != s.MaxBytes || p.source.RequiresRunning != s.RequiresRunning) {
		return false
	}
	return (p.source.ApprovalDigest == s.ApprovalDigest || resume && p.legacyApprovalDigest != "" && p.legacyApprovalDigest == s.ApprovalDigest) &&
		p.source.Version == s.Version &&
		p.source.Revision == s.Revision &&
		p.work.ServerID == s.ServerID &&
		p.work.TemplateID == s.TemplateID
}

func (o *Operations) admitBackup(ctx context.Context, r backup.Run, resume bool) (string, error) {
	if err := backup.EnsureActiveV2(ctx, o.workloads.db); err != nil {
		return "", err
	}
	if err := o.library.Ready(); err != nil {
		return "", err
	}
	s := r.Source
	p, err := o.resolveBackup(ctx, s.WorkloadID, false)
	if err != nil {
		return "", err
	}
	if !frozenSource(p, r, resume) {
		return "", projectConflict("method_changed")
	}
	unitName := driver.BackupSystemdUnitName(r.AttemptID)
	public, _ := json.Marshal(map[string]any{
		"backup_batch_id":   r.BatchID,
		"backup_item_id":    r.ItemID,
		"backup_attempt_id": r.AttemptID,
		"systemd_unit":      unitName,
		"workload_name":     s.WorkloadName,
		"target_version":    s.Version,
	})
	raw, _ := json.Marshal(backupJob{Run: r, Resume: resume})
	req := task.EnqueueRequest{ServerID: s.ServerID, WorkloadID: s.WorkloadID, Action: task.ActionBackup, Payload: public, InputJSON: raw}
	if resume {
		req.ResumeAttemptID = r.AttemptID
	}
	req.BindTx = func(ctx context.Context, tx *sql.Tx, taskID string) error {
		live, _, err := o.workloads.GetByIDTx(ctx, tx, s.WorkloadID)
		if err != nil {
			return err
		}
		if live.ServerDeleting || live.ServerID != s.ServerID || live.TemplateID != s.TemplateID ||
			version(live.Deployed) != s.Version || live.DeployedRevision != s.Revision ||
			live.Runtime.ReleaseHash != p.work.Runtime.ReleaseHash || live.Runtime.blockReason() != "" {
			return projectConflict("method_changed")
		}
		if p.backfill {
			if live.ConfigRevision != s.Revision {
				return incompatible("source_unverified")
			}
			if err = recordPublication(ctx, tx, p.work, p.work.DesiredState); err != nil {
				return err
			}
		}
		var stage string
		var bound sql.NullString
		if err = tx.QueryRowContext(ctx, "SELECT stage,task_id FROM backup_attempts WHERE id=? AND item_id=?", r.AttemptID, r.ItemID).Scan(&stage, &bound); err != nil {
			return err
		}
		if resume {
			var own bool
			if err = tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM backup_claims WHERE operation_id=? AND workload_id=? AND server_id=?)`, r.AttemptID, s.WorkloadID, s.ServerID).Scan(&own); err != nil {
				return err
			}
			if !bound.Valid || !own || stage == "failed" || stage == "acknowledged" || stage == "prepared" {
				return projectConflict("result_unknown")
			}
		} else {
			if stage != "prepared" || bound.Valid {
				return projectConflict("request_mismatch")
			}
			var cancelled bool
			if err = tx.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM backup_batches WHERE id=? AND cancelled=1)", r.BatchID).Scan(&cancelled); err != nil {
				return err
			}
			if cancelled {
				return projectConflict("cancelled")
			}
			info, _ := json.Marshal(attemptEvidence{
				RequestID:   uuid.NewString(),
				Scope:       s.ApprovalDigest,
				SystemdUnit: unitName,
			})
			res, err := tx.ExecContext(ctx, `INSERT OR IGNORE INTO backup_claims(workload_id,server_id,operation_id,reason,evidence,exporting) VALUES(?,?,?,'prepared',?,1)`, s.WorkloadID, s.ServerID, r.AttemptID, string(info))
			if err != nil {
				return err
			}
			if n, _ := res.RowsAffected(); n != 1 {
				return busy("")
			}
		}
		if _, err = tx.ExecContext(ctx, `UPDATE tasks SET template_name=?,template_id=?,target_version=?,config_revision=? WHERE id=?`, s.TemplateName, s.TemplateID, s.Version, s.Revision, taskID); err != nil {
			return err
		}
		if _, err = tx.ExecContext(ctx, `INSERT INTO task_version_refs(task_id,template_id,version) VALUES(?,?,?)`, taskID, s.TemplateID, s.Version); err != nil {
			return err
		}
		if _, err = tx.ExecContext(ctx, `UPDATE backup_attempts SET task_id=?,systemd_unit=?,updated_at=?,reason='' WHERE id=?`, taskID, unitName, time.Now().UTC().Format(time.RFC3339Nano), r.AttemptID); err != nil {
			return err
		}
		if resume {
			return backup.RecordRequestTx(ctx, tx, "task", taskID)
		}
		return nil
	}
	t, err := o.tasks.Enqueue(ctx, req)
	return t.ID, err
}

type exportAttempt struct {
	o *Operations
	backupJob
	pub      publishedInputs
	evidence attemptEvidence
	jobID    string
	stage    string
	reason   string
}

func completeAttempt(ctx context.Context, tx *sql.Tx, id, stage, reason string) error {
	if stage == "prepared" {
		stage = "failed"
	}
	if _, err := tx.ExecContext(ctx, "UPDATE backup_attempts SET stage=?,reason=?,updated_at=? WHERE id=?", stage, reason, time.Now().UTC().Format(time.RFC3339Nano), id); err != nil {
		return err
	}
	if stage == "acknowledged" {
		if _, err := tx.ExecContext(ctx, `UPDATE backup_items SET reason='' WHERE id=(SELECT item_id FROM backup_attempts WHERE id=?) AND status='succeeded' AND reason='cleanup_pending'`, id); err != nil {
			return err
		}
	}
	if stage == "failed" || stage == "acknowledged" {
		_, err := tx.ExecContext(ctx, "DELETE FROM backup_claims WHERE operation_id=?", id)
		return err
	}
	_, err := tx.ExecContext(ctx, `UPDATE backup_claims SET reason=? WHERE operation_id=?`, stage, id)
	return err
}

func (o *Operations) runBackup(ctx context.Context, e *task.Execution) (task.ExecutionResult, error) {
	var result task.ExecutionResult
	a := &exportAttempt{o: o, jobID: e.Task.ID}
	if json.Unmarshal(e.InputJSON, &a.backupJob) != nil || a.Run.Source.WorkloadID != e.WorkloadID || a.Run.Source.ServerID != e.Task.ServerID {
		return result, projectConflict("request_mismatch")
	}
	var raw string
	err := o.workloads.db.QueryRowContext(ctx, `SELECT c.evidence,a.stage FROM backup_claims c JOIN backup_attempts a ON a.id=c.operation_id
       WHERE a.task_id=? AND a.id=? AND c.workload_id=? AND c.server_id=?`, e.Task.ID, a.Run.AttemptID, e.WorkloadID, e.Task.ServerID).Scan(&raw, &a.stage)
	if err != nil || json.Unmarshal([]byte(raw), &a.evidence) != nil || a.evidence.RequestID == "" || a.evidence.Scope != a.Run.Source.ApprovalDigest {
		return result, projectConflict("result_unknown")
	}
	ctx = backup.ObserveAttempt(ctx, o.workloads.db, a.Run.AttemptID, a.jobID)
	err = a.execute(ctx)
	if err != nil && a.reason == "" {
		a.reason = "result_unknown"
		if a.stage == "prepared" {
			a.reason = "preflight_failed"
		}
		if a.stage == "indexed" {
			a.reason = "cleanup_pending"
		}
	}
	result.OnCompleteTx = func(ctx context.Context, tx *sql.Tx) error {
		return completeAttempt(ctx, tx, a.Run.AttemptID, a.stage, a.reason)
	}
	if a.reason == "empty_backup" {
		return result, incompatible(a.reason)
	}
	if err != nil {
		return result, projectConflict(a.reason)
	}
	return result, nil
}

func (a *exportAttempt) advance(ctx context.Context, stage string) error {
	tx, err := a.o.workloads.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	evidence, _ := json.Marshal(a.evidence)
	res, err := tx.ExecContext(ctx, `UPDATE backup_claims SET reason=?,evidence=? WHERE operation_id=?`, stage, string(evidence), a.Run.AttemptID)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n != 1 {
		return projectConflict("claim_lost")
	}
	res, err = tx.ExecContext(ctx, `UPDATE backup_attempts SET stage=?,systemd_unit=CASE WHEN ?!='' THEN ? ELSE systemd_unit END,updated_at=? WHERE id=? AND task_id=?`,
		stage, a.evidence.SystemdUnit, a.evidence.SystemdUnit, time.Now().UTC().Format(time.RFC3339Nano), a.Run.AttemptID, a.jobID)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n != 1 {
		return projectConflict("claim_lost")
	}
	if err = tx.Commit(); err == nil {
		a.stage = stage
	}
	return err
}

func (a *exportAttempt) journal(ctx context.Context, stage string) error {
	return a.o.library.Journal(ctx, a.Run.AttemptID, stage, a.Run.Source.WorkloadID, a.Run.Source.ServerID)
}

func (a *exportAttempt) exportRequest() driver.BackupExportRequest {
	s := a.Run.Source
	env := make(map[string]string, len(a.pub.source.EnvNames))
	for _, k := range a.pub.source.EnvNames {
		env[k] = a.pub.work.Env[k]
	}
	composeProject := ""
	if a.pub.source.ContainerAccess && a.pub.work.Type == TypeDockerCompose {
		composeProject = driver.ManagedComposeProjectName(a.pub.work.Slug)
	}
	return driver.BackupExportRequest{
		AttemptID:       a.Run.AttemptID,
		RequestID:       a.evidence.RequestID,
		Identity:        identity(a.pub.work),
		ApprovalDigest:  s.ApprovalDigest,
		ReleaseTask:     a.pub.work.Runtime.ReleaseTask,
		Release:         a.pub.release,
		EnvSHA:          a.pub.work.Runtime.EnvSHA,
		Version:         s.Version,
		Revision:        s.Revision,
		BackupScriptSHA: a.pub.backupScriptSHA,
		RunAs:           a.pub.source.RunAs,
		RequiresRunning: a.pub.source.RequiresRunning,
		ContainerAccess: a.pub.source.ContainerAccess,
		ComposeProject:  composeProject,
		Env:             env,
		TimeoutSec:        a.pub.source.TimeoutSec,
		MaxBytes:          a.pub.source.MaxBytes,
		MaxEntries:        a.pub.maxEntries,
		CacheEnabled:      a.pub.source.CacheEnabled,
		CacheRoot:         a.pub.source.CacheRoot,
		WorkloadID:        a.pub.source.WorkloadID,
		Compression:       a.pub.source.Compression,
		LocalStream:       a.pub.source.LocalStream,
		ArchiveTimeoutSec: a.pub.source.ArchiveTimeoutSec,
	}
}

func (a *exportAttempt) statusRequest() driver.BackupStatusRequest {
	s := a.Run.Source
	return driver.BackupStatusRequest{
		AttemptID:      a.Run.AttemptID,
		RequestID:      a.evidence.RequestID,
		Identity:       identity(a.pub.work),
		ApprovalDigest: s.ApprovalDigest,
		ReleaseTask:    a.pub.work.Runtime.ReleaseTask,
		Version:        s.Version,
		Revision:       s.Revision,
		RunAs:          a.pub.source.RunAs,
		MaxBytes:       a.pub.source.MaxBytes,
	}
}

func (a *exportAttempt) fetchRequest() driver.BackupFetchRequest {
	s := a.Run.Source
	return driver.BackupFetchRequest{
		AttemptID:      a.Run.AttemptID,
		RequestID:      a.evidence.RequestID,
		Identity:       identity(a.pub.work),
		ApprovalDigest: s.ApprovalDigest,
		ReleaseTask:    a.pub.work.Runtime.ReleaseTask,
		Version:        s.Version,
		Revision:       s.Revision,
		RunAs:          a.pub.source.RunAs,
		ArchiveSHA:     a.evidence.ArchiveSHA,
		ArchiveSize:    a.evidence.ArchiveSize,
		MaxBytes:       a.pub.source.MaxBytes,
	}
}

func (a *exportAttempt) ackRequest(backupID string) driver.BackupAckRequest {
	s := a.Run.Source
	return driver.BackupAckRequest{
		AttemptID:      a.Run.AttemptID,
		RequestID:      a.evidence.RequestID,
		Identity:       identity(a.pub.work),
		ApprovalDigest: s.ApprovalDigest,
		ReleaseTask:    a.pub.work.Runtime.ReleaseTask,
		Version:        s.Version,
		Revision:       s.Revision,
		BackupID:       backupID,
	}
}

func (a *exportAttempt) pollUntilTerminal(ctx context.Context) (driver.BackupStatusResult, error) {
	pollCtx, cancel := context.WithTimeout(ctx, time.Duration(a.pub.source.TimeoutSec+30)*time.Second)
	defer cancel()
	delays := []time.Duration{200 * time.Millisecond, 500 * time.Millisecond, time.Second, 2 * time.Second}
	idx := 0
	for {
		res, err := a.o.systemd.QueryBackupStatus(pollCtx, a.pub.ref, a.statusRequest())
		if err != nil {
			return res, err
		}
		if res.Status != "running" {
			return res, nil
		}
		a.observeRemote(pollCtx, res)
		wait := delays[idx]
		if idx < len(delays)-1 {
			idx++
		}
		select {
		case <-pollCtx.Done():
			return driver.BackupStatusResult{}, pollCtx.Err()
		case <-time.After(wait):
		}
	}
}

func (a *exportAttempt) observeRemote(ctx context.Context, res driver.BackupStatusResult) {
	phase := res.ProgressPhase
	if phase == "" {
		phase = "remote_running"
	}
	backup.ReportProgress(ctx, backup.ProgressObservation{Phase: phase, BytesDone: res.ProgressBytes})
}

func (a *exportAttempt) execute(ctx context.Context) error {
	backup.ReportProgress(ctx, backup.ProgressObservation{Phase: "preflight"})
	if err := backup.EnsureActiveV2(ctx, a.o.workloads.db); err != nil {
		return err
	}
	if err := a.o.library.Ready(); err != nil {
		return err
	}
	s := a.Run.Source
	p, err := a.o.resolveBackup(ctx, s.WorkloadID, !a.Resume)
	if err != nil {
		return err
	}
	if !frozenSource(p, a.Run, a.Resume) {
		return projectConflict("method_changed")
	}
	a.pub = p
	unitName := driver.BackupSystemdUnitName(a.Run.AttemptID)
	a.evidence.SystemdUnit = unitName

	var result driver.BackupStatusResult
	if !a.Resume {
		if a.stage != "prepared" {
			return projectConflict("request_mismatch")
		}
		expReq := a.exportRequest()
		if err = expReq.Validate(p.ref); err != nil {
			return err
		}
		if err = a.o.library.CheckDestination("", p.source.MaxBytes); err != nil {
			return err
		}
		var cancelled bool
		if err = a.o.workloads.db.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM backup_batches WHERE id=? AND cancelled=1)", a.Run.BatchID).Scan(&cancelled); err != nil || cancelled {
			return projectConflict("cancelled")
		}
		a.evidence.StartedAt = time.Now().UTC()
		if err = a.advance(ctx, "exporting"); err != nil {
			return err
		}
		if err = a.journal(ctx, "exporting"); err != nil {
			// No command was sent yet.
			a.stage = "prepared"
			return err
		}
		backup.ReportProgress(ctx, backup.ProgressObservation{Phase: "remote_starting"})
		result, err = a.o.systemd.StartBackupExport(ctx, p.ref, expReq)
		if err != nil {
			return err
		}
		if result.Status == "running" {
			result, err = a.pollUntilTerminal(ctx)
			if err != nil {
				return err
			}
		}
	} else {
		// Resume path NEVER calls StartBackupExport or re-runs backup.sh.
		var id string
		err = a.o.workloads.db.QueryRowContext(ctx, "SELECT id FROM workload_backups WHERE attempt_id=? AND status='available'", a.Run.AttemptID).Scan(&id)
		if err == nil {
			rd, openErr := a.o.library.Open(ctx, id)
			if openErr != nil {
				return openErr
			}
			defer rd.Close()
			if rd.Record.AttemptID != a.Run.AttemptID || a.evidence.ArchiveSHA == "" {
				return projectConflict("result_unknown")
			}
			return a.ack(ctx, id)
		}
		if !errors.Is(err, sql.ErrNoRows) || a.stage == "indexed" {
			return projectConflict("result_unknown")
		}
		if a.evidence.FailureReason != "" {
			return a.ackFailure(ctx)
		}
		result, err = a.o.systemd.QueryBackupStatus(ctx, p.ref, a.statusRequest())
		if err != nil {
			return err
		}
		if result.Status == "running" {
			result, err = a.pollUntilTerminal(ctx)
			if err != nil {
				return err
			}
		}
	}

	a.evidence.Resolvable = false
	switch result.Status {
	case "not_started":
		if err = a.journal(ctx, "resolved"); err != nil {
			return err
		}
		a.stage, a.reason = "failed", "preflight_failed"
		if result.Reason != "" {
			a.reason = result.Reason
		}
		return projectConflict(a.reason)
	case "failed":
		if a.evidence.ArchiveSHA != "" || result.ArchiveSHA != "" {
			return projectConflict("result_unknown")
		}
		a.evidence.FailureReason = "export_failed"
		if result.Reason != "" {
			a.evidence.FailureReason = result.Reason
		}
		if err = a.advance(ctx, "exporting"); err != nil {
			return err
		}
		return a.ackFailure(ctx)
	case "sealed":
		if a.evidence.ArchiveSHA != "" && a.evidence.ArchiveSHA != result.ArchiveSHA {
			return projectConflict("result_unknown")
		}
		a.evidence.ArchiveSHA = result.ArchiveSHA
		a.evidence.ArchiveSize = result.ArchiveSize
		a.evidence.UncompressedSize = result.UncompressedSize
		a.evidence.EntryCount = result.EntryCount
		if a.evidence.SealedAt.IsZero() {
			a.evidence.SealedAt = time.Now().UTC()
		}
		if err = a.advance(ctx, "sealed"); err != nil {
			return err
		}
	default:
		a.evidence.Resolvable = a.Resume && result.Status == "unknown" && result.Reason == "stopped_no_output" && a.evidence.ArchiveSHA == ""
		if err = a.advance(ctx, a.stage); err != nil {
			return err
		}
		return projectConflict("result_unknown")
	}

	if _, err = a.o.workloads.db.ExecContext(ctx, `UPDATE backup_attempts SET bytes_total=?,bytes_done=0 WHERE id=? AND task_id=?`, a.evidence.ArchiveSize, a.Run.AttemptID, a.jobID); err != nil {
		return err
	}
	if err = a.advance(ctx, "fetching"); err != nil {
		return err
	}

	idle := time.Duration(a.o.limits().NoProgressTimeoutSec) * time.Second
	record := backup.Record{
		AttemptID:        a.Run.AttemptID,
		BatchID:          a.Run.BatchID,
		PlanID:           a.Run.PlanID,
		WorkloadID:       s.WorkloadID,
		WorkloadName:     s.WorkloadName,
		ServerID:         s.ServerID,
		ServerName:       s.ServerName,
		TemplateID:       s.TemplateID,
		TemplateName:     s.TemplateName,
		Version:          s.Version,
		DeployedRevision: int64(s.Revision),
		ArchiveDigest:    a.evidence.ArchiveSHA,
		DataAt:           &a.evidence.SealedAt,
		StartedAt:        &a.evidence.StartedAt,
	}
	ctx = backup.WithExpectedProgressEntries(ctx, int64(a.evidence.EntryCount))
	saved, err := a.o.library.SaveFromArchive(ctx, record, a.evidence.ArchiveSHA, a.evidence.ArchiveSize, a.evidence.UncompressedSize, p.source.MaxBytes, func(w io.Writer) error {
		return a.o.systemd.FetchBackupArchive(ctx, p.ref, a.fetchRequest(), w, idle, nil)
	})
	if reason := backup.ArchiveRejectionReason(err); reason != "" {
		// Persist the terminal rejection before cleanup so a retry only repeats ACK.
		a.evidence.FailureReason = reason
		if err := a.advance(ctx, "fetching"); err != nil {
			return err
		}
		return a.ackFailure(ctx)
	}
	if err != nil {
		var app *apperr.AppError
		if errors.As(err, &app) {
			if details, ok := app.Details.(map[string]any); ok && details["reason"] == "insufficient_space" {
				// Preserve the fetching stage and retained remote archive while
				// surfacing the actual retryable storage failure in task details.
				a.reason = "insufficient_space"
			}
		}
		return err
	}
	return a.ack(ctx, saved.ID)
}

func (a *exportAttempt) ackFailure(ctx context.Context) error {
	if err := a.ack(ctx, ""); err != nil {
		return err
	}
	a.reason = a.evidence.FailureReason
	return projectConflict(a.reason)
}

func (a *exportAttempt) ack(ctx context.Context, id string) error {
	backup.ReportProgress(ctx, backup.ProgressObservation{Phase: "cleanup"})
	if id != "" {
		a.stage = "indexed"
	}
	if err := a.o.systemd.AckBackupCleanup(ctx, a.pub.ref, a.ackRequest(id)); err != nil {
		return err
	}
	terminal, journal := "acknowledged", "acknowledged"
	if id == "" {
		terminal, journal = "failed", "resolved"
	}
	if err := a.journal(ctx, journal); err != nil {
		return err
	}
	a.stage = terminal
	return nil
}

func (o *Operations) DiscardBackup(ctx context.Context, run backup.Run) error {
	p, err := o.resolveBackup(ctx, run.Source.WorkloadID, false)
	if err != nil {
		return err
	}
	if !frozenSource(p, run, true) {
		return projectConflict("method_changed")
	}
	var raw string
	var evidence attemptEvidence
	err = o.workloads.db.QueryRowContext(ctx, `SELECT evidence FROM backup_claims WHERE workload_id=? AND operation_id=? AND NOT EXISTS(SELECT 1 FROM tasks WHERE workload_id=? AND status IN ('running','pending'))`,
		run.Source.WorkloadID, run.AttemptID, run.Source.WorkloadID).Scan(&raw)
	if err != nil || json.Unmarshal([]byte(raw), &evidence) != nil || !evidence.Resolvable || evidence.RequestID == "" || evidence.Scope != run.Source.ApprovalDigest || evidence.ArchiveSHA != "" {
		return projectConflict("result_unknown")
	}
	s := run.Source
	return o.systemd.AckBackupCleanup(ctx, p.ref, driver.BackupAckRequest{
		AttemptID:      run.AttemptID,
		RequestID:      evidence.RequestID,
		Identity:       identity(p.work),
		ApprovalDigest: s.ApprovalDigest,
		ReleaseTask:    p.work.Runtime.ReleaseTask,
		Version:        s.Version,
		Revision:       s.Revision,
	})
}
