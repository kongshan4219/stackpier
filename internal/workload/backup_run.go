package workload

import (
	"archive/tar"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"strings"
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
	Protocol         string    `json:"protocol,omitempty"`
	SourceKind       string    `json:"source_kind,omitempty"`
	SourceDir        string    `json:"source_dir,omitempty"`
	ManifestSHA      string    `json:"manifest_sha256,omitempty"`
	ManifestSize     int64     `json:"manifest_size,omitempty"`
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
	current := p.source.ApprovalDigest == s.ApprovalDigest
	legacyRoot := p.legacyApprovalDigest != "" && p.legacyApprovalDigest == s.ApprovalDigest
	legacyTemplate := (p.legacyTemplateDigest != "" && p.legacyTemplateDigest == s.ApprovalDigest) ||
		(p.legacyTemplateRootDigest != "" && p.legacyTemplateRootDigest == s.ApprovalDigest)
	// Historical owners are only accepted for an exactly matching verified
	// historical source; non-resume exports always use the current root policy.
	return ((current || resume && legacyRoot) && s.RunAs == p.source.RunAs ||
		resume && legacyTemplate && s.RunAs == p.legacyConfig.RunAs) &&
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
		AttemptID:         a.Run.AttemptID,
		RequestID:         a.evidence.RequestID,
		Identity:          identity(a.pub.work),
		ApprovalDigest:    s.ApprovalDigest,
		ReleaseTask:       a.pub.work.Runtime.ReleaseTask,
		Release:           a.pub.release,
		EnvSHA:            a.pub.work.Runtime.EnvSHA,
		Version:           s.Version,
		Revision:          s.Revision,
		BackupScriptSHA:   a.pub.backupScriptSHA,
		RunAs:             a.pub.source.RunAs,
		RequiresRunning:   a.pub.source.RequiresRunning,
		ContainerAccess:   a.pub.source.ContainerAccess,
		ComposeProject:    composeProject,
		Env:               env,
		TimeoutSec:        a.pub.source.TimeoutSec,
		MaxBytes:          a.pub.source.MaxBytes,
		MaxEntries:        a.pub.maxEntries,
		CacheEnabled:      a.pub.source.CacheEnabled,
		CacheRoot:         a.pub.source.CacheRoot,
		WorkloadID:        a.pub.source.WorkloadID,
		Compression:       a.pub.source.Compression,
		LocalStream:       a.pub.source.LocalStream,
		ArchiveTimeoutSec: a.pub.source.ArchiveTimeoutSec,
		StreamV4:          a.useV4Stream(context.Background()),
	}
}

func (a *exportAttempt) hasLegacyPlanRules(ctx context.Context) bool {
	if a.Run.PlanID == "" {
		return false
	}
	rows, err := a.o.workloads.db.QueryContext(ctx, "SELECT rule_json FROM backup_rules WHERE plan_id=?", a.Run.PlanID)
	if err != nil {
		return false
	}
	defer rows.Close()
	for rows.Next() {
		var raw string
		if rows.Scan(&raw) != nil {
			continue
		}
		var r backup.Rule
		if json.Unmarshal([]byte(raw), &r) == nil && len(r.DestinationIDs) > 0 {
			return true
		}
	}
	return false
}

func (a *exportAttempt) useV4Stream(ctx context.Context) bool {
	if a.o.library != nil && a.o.library.DualDisk() {
		return true
	}
	if a.pub.source.Compression == "none" || a.pub.source.CacheEnabled {
		return true
	}
	return !a.hasLegacyPlanRules(ctx)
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
		CacheRoot:      a.pub.source.CacheRoot,
		WorkloadID:     a.pub.source.WorkloadID,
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
		CacheRoot:      a.pub.source.CacheRoot,
		WorkloadID:     a.pub.source.WorkloadID,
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
		CacheRoot:      a.pub.source.CacheRoot,
		WorkloadID:     a.pub.source.WorkloadID,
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
	// A resumed historical attempt reads the output with its original bound
	// owner. It never launches or grants privileges to a legacy script.
	if a.Resume && s.ApprovalDigest != p.source.ApprovalDigest {
		p.source.RunAs = s.RunAs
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
		if a.o.library.DualDisk() {
			if err = a.o.library.IndependentReady(); err != nil {
				return err
			}
			if err = a.o.library.CheckDestination(backup.IndependentDestinationID, p.source.MaxBytes); err != nil {
				return err
			}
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
		a.evidence.Protocol = result.Protocol
		a.evidence.SourceKind = result.SourceKind
		a.evidence.SourceDir = result.SourceDir
		a.evidence.ManifestSHA = result.ManifestSHA
		a.evidence.ManifestSize = result.ManifestSize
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
	if a.evidence.Protocol == driver.BackupProtocolV4Stream || a.o.library.DualDisk() || a.pub.source.Compression == "none" {
		saved, copyErr, v4Err := a.ingestV4(ctx, record, idle)
		if reason := backup.ArchiveRejectionReason(v4Err); reason != "" {
			a.evidence.FailureReason = reason
			if err := a.advance(ctx, "fetching"); err != nil {
				return err
			}
			return a.ackFailure(ctx)
		}
		if v4Err != nil {
			if errors.Is(v4Err, driver.ErrLocalStreamChallengeFailed) {
				a.reason = "local_stream_unverified"
			}
			var app *apperr.AppError
			if errors.As(v4Err, &app) {
				if details, ok := app.Details.(map[string]any); ok && details["reason"] == "insufficient_space" {
					a.reason = "insufficient_space"
				}
			}
			return v4Err
		}
		if ackErr := a.ack(ctx, saved.ID); ackErr != nil {
			return ackErr
		}
		if copyErr != nil {
			// Independent copy is safely published and remote lock released,
			// but primary copy failed: fail the attempt so batch will not run
			// destructive retention and admin can retry copy directly.
			a.reason = "copy_failed"
			return copyErr
		}
		return nil
	}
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

func (a *exportAttempt) batchRecoveryPointAndTimezone(ctx context.Context) (string, string, error) {
	var rp, snapRaw string
	hasBatch := false
	if a.Run.BatchID != "" {
		err := a.o.workloads.db.QueryRowContext(ctx, "SELECT coalesce(recovery_point,''),snapshot_json FROM backup_batches WHERE id=?", a.Run.BatchID).Scan(&rp, &snapRaw)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return "", "", err
		}
		if err == nil {
			hasBatch = true
		}
	}
	tz := "UTC"
	var snap struct {
		Schedule struct {
			Timezone string `json:"timezone"`
		} `json:"schedule"`
	}
	if snapRaw != "" && json.Unmarshal([]byte(snapRaw), &snap) == nil && snap.Schedule.Timezone != "" {
		tz = snap.Schedule.Timezone
	}
	if rp != "" {
		return rp, tz, nil
	}
	allocated, err := a.o.library.AllocateRecoveryPoint(a.evidence.SealedAt, tz)
	if err != nil {
		return "", tz, err
	}
	if !hasBatch {
		return allocated, tz, nil
	}
	mode := "single"
	if a.o.library.DualDisk() {
		mode = "dual"
	}
	_, _ = a.o.workloads.db.ExecContext(ctx, "UPDATE backup_batches SET recovery_point=?,storage_mode=? WHERE id=? AND (recovery_point IS NULL OR recovery_point='')", allocated, mode, a.Run.BatchID)
	_ = a.o.workloads.db.QueryRowContext(ctx, "SELECT coalesce(recovery_point,'') FROM backup_batches WHERE id=?", a.Run.BatchID).Scan(&rp)
	if rp == "" {
		rp = allocated
	}
	return rp, tz, nil
}

func (a *exportAttempt) recordStageMetrics(ctx context.Context, res *backup.StreamV4Result) {
	if res == nil || a.Run.BatchID == "" {
		return
	}
	var raw string
	_ = a.o.workloads.db.QueryRowContext(ctx, "SELECT coalesce(stage_metrics_json,'{}') FROM backup_batches WHERE id=?", a.Run.BatchID).Scan(&raw)
	metrics := map[string]any{}
	_ = json.Unmarshal([]byte(raw), &metrics)
	add := func(k string, v int64) {
		prev, _ := metrics[k].(float64)
		metrics[k] = int64(prev) + v
	}
	add("read_bytes", res.ReadBytes)
	add("read_ms", res.ReadDurationMs)
	add("archive_ms", res.ArchiveDurationMs)
	add("verify_ms", res.VerifyDurationMs)
	add("copy_ms", res.CopyDurationMs)
	add("payload_bytes", res.PayloadSize)
	if encoded, err := json.Marshal(metrics); err == nil {
		_, _ = a.o.workloads.db.ExecContext(context.WithoutCancel(ctx), "UPDATE backup_batches SET stage_metrics_json=? WHERE id=?", string(encoded), a.Run.BatchID)
	}
}

type backupByteCounter struct {
	w io.Writer
	n int64
}

func (c *backupByteCounter) Write(p []byte) (int, error) {
	n, err := c.w.Write(p)
	c.n += int64(n)
	return n, err
}

func (a *exportAttempt) ingestV4(ctx context.Context, record backup.Record, idle time.Duration) (backup.Record, error, error) {
	archiveTimeout := a.pub.source.ArchiveTimeoutSec
	if archiveTimeout <= 0 {
		archiveTimeout = a.o.limits().ArchiveTimeoutSec
	}
	archiveCtx := ctx
	if archiveTimeout > 0 {
		var cancel context.CancelFunc
		archiveCtx, cancel = context.WithTimeout(ctx, time.Duration(archiveTimeout)*time.Second)
		defer cancel()
	}
	rp, tz, err := a.batchRecoveryPointAndTimezone(archiveCtx)
	if err != nil {
		return backup.Record{}, nil, err
	}
	comp := a.pub.source.Compression
	if comp == "" {
		comp = "gzip"
	}
	params := backup.StreamV4Params{
		OperationID:   a.Run.AttemptID,
		Record:        record,
		RecoveryPoint: rp,
		MemberDir:     backup.SafeMemberDirName(record.WorkloadName, record.WorkloadID, a.Run.AttemptID, nil),
		Compression:   comp,
		Timezone:      tz,
		MaxBytes:      a.pub.source.MaxBytes,
		MaxEntries:    a.pub.maxEntries,
		EstimatedSize: a.evidence.UncompressedSize,
	}
	var emitter backup.V4EntryEmitter
	if a.evidence.Protocol == driver.BackupProtocolV4Stream {
		entries, err := a.o.systemd.FetchBackupManifestV4(archiveCtx, a.pub.ref, a.fetchRequest(), a.pub.maxEntries)
		if err != nil {
			return backup.Record{}, nil, err
		}
		if a.pub.source.LocalStream {
			emitter = func(emit func(backup.Entry, io.Reader) error) error {
				return a.o.systemd.StreamLocalV4(archiveCtx, a.pub.ref, a.fetchRequest(), entries, a.evidence.SourceDir, emit)
			}
		} else {
			emitter = func(emit func(backup.Entry, io.Reader) error) error {
				return a.o.systemd.StreamRemoteV4(archiveCtx, a.pub.ref, a.fetchRequest(), entries, a.evidence.SourceDir, idle, emit)
			}
		}
	} else {
		// Stream-transcode legacy archive.tar.gz directly into IngestStreamV4
		// via io.Pipe without staging an uncompressed copy on disk.
		emitter = func(emit func(backup.Entry, io.Reader) error) error {
			pr, pw := io.Pipe()
			fetchErrCh := make(chan error, 1)
			hasher := sha256.New()
			counter := &backupByteCounter{w: io.MultiWriter(pw, hasher)}
			go func() {
				fe := a.o.systemd.FetchBackupArchive(archiveCtx, a.pub.ref, a.fetchRequest(), counter, idle, nil)
				fetchErrCh <- fe
				_ = pw.CloseWithError(fe)
			}()
			gz, gzErr := gzip.NewReader(pr)
			if gzErr != nil {
				_ = pr.Close()
				<-fetchErrCh
				return gzErr
			}
			tr := tar.NewReader(gz)
			var consumeErr error
			for {
				hdr, err := tr.Next()
				if errors.Is(err, io.EOF) {
					break
				}
				if err != nil {
					consumeErr = err
					break
				}
				name := strings.TrimPrefix(hdr.Name, "./")
				name = strings.TrimSuffix(name, "/")
				if name == "" || name == "." {
					continue
				}
				switch hdr.Typeflag {
				case tar.TypeDir:
					consumeErr = emit(backup.Entry{Path: name, Type: "directory", Mode: uint32(hdr.Mode & 0o777)}, io.LimitReader(tr, 0))
				case tar.TypeReg:
					consumeErr = emit(backup.Entry{Path: name, Type: "file", Size: hdr.Size, Mode: uint32(hdr.Mode & 0o777)}, io.LimitReader(tr, hdr.Size+1))
				default:
					consumeErr = incompatible("unsafe_entry")
				}
				if consumeErr != nil {
					break
				}
			}
			_ = gz.Close()
			if consumeErr == nil {
				_, _ = io.Copy(io.Discard, pr)
			}
			_ = pr.Close()
			fe := <-fetchErrCh
			if consumeErr != nil {
				return consumeErr
			}
			if fe != nil {
				return fe
			}
			if a.evidence.ArchiveSize > 0 && counter.n != a.evidence.ArchiveSize {
				return incompatible("unsafe_entry")
			}
			if a.evidence.ArchiveSHA != "" && hex.EncodeToString(hasher.Sum(nil)) != a.evidence.ArchiveSHA {
				return incompatible("unsafe_entry")
			}
			return nil
		}
	}
	res, err := a.o.library.IngestStreamV4(archiveCtx, params, emitter)
	if err != nil {
		return backup.Record{}, nil, err
	}
	a.recordStageMetrics(archiveCtx, res)
	return res.Record, res.CopyErr, nil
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
