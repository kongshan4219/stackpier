package workload

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"io"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/kongshan4219/stackpier/internal/backup"
	"github.com/kongshan4219/stackpier/internal/task"
	"github.com/kongshan4219/stackpier/internal/workload/driver"
)

type backupJob struct {
	Run    backup.Run
	Resume bool
}

type attemptEvidence struct {
	RequestID      string    `json:"request_id"`
	Scope          string    `json:"scope"`
	ManifestDigest string    `json:"manifest_digest"`
	StartedAt      time.Time `json:"started_at"`
	SealedAt       time.Time `json:"sealed_at"`
	Resolvable     bool      `json:"resolvable"`
	FailureReason  string    `json:"failure_reason,omitempty"`
}

func (o *Operations) EnqueueBackup(ctx context.Context, run backup.Run) (string, error) {
	return o.admitBackup(ctx, run, false)
}

func (o *Operations) ReconcileBackup(ctx context.Context, run backup.Run) (string, error) {
	return o.admitBackup(ctx, run, true)
}

func frozenSource(p publishedInputs, r backup.Run) bool {
	s := r.Source
	return p.source.ApprovalDigest == s.ApprovalDigest && p.source.Version == s.Version && p.source.Revision == s.Revision &&
		p.work.ServerID == s.ServerID && p.work.TemplateID == s.TemplateID
}

func (o *Operations) admitBackup(ctx context.Context, r backup.Run, resume bool) (string, error) {
	if err := o.library.Ready(); err != nil {
		return "", err
	}
	if r.ContentMode != "disaster" && r.ContentMode != "data" {
		return "", incompatible("format_mismatch")
	}
	s := r.Source
	p, err := o.resolveBackup(ctx, s.WorkloadID, s.MethodID, false)
	if err != nil {
		return "", err
	}
	if !frozenSource(p, r) {
		return "", projectConflict("method_changed")
	}
	public, _ := json.Marshal(map[string]any{"backup_batch_id": r.BatchID, "backup_item_id": r.ItemID, "backup_attempt_id": r.AttemptID, "method_id": s.MethodID, "content_mode": r.ContentMode, "workload_name": s.WorkloadName, "target_version": s.Version})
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
		if live.ServerDeleting || live.ServerID != s.ServerID || live.TemplateID != s.TemplateID || version(live.Deployed) != s.Version || live.DeployedRevision != s.Revision || live.Runtime.ReleaseHash != p.work.Runtime.ReleaseHash || live.Runtime.blockReason() != "" {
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
			info, _ := json.Marshal(attemptEvidence{RequestID: uuid.NewString(), Scope: s.ApprovalDigest})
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
		if _, err = tx.ExecContext(ctx, `UPDATE backup_attempts SET task_id=?,updated_at=?,reason='' WHERE id=?`, taskID, time.Now().UTC().Format(time.RFC3339Nano), r.AttemptID); err != nil {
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
	command  driver.BackupCommand
}

func completeAttempt(ctx context.Context, tx *sql.Tx, id, stage, reason string) error {
	if stage == "prepared" {
		stage = "failed"
	}
	if _, err := tx.ExecContext(ctx, "UPDATE backup_attempts SET stage=?,reason=?,updated_at=? WHERE id=?", stage, reason, time.Now().UTC().Format(time.RFC3339Nano), id); err != nil {
		return err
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
	err = a.execute(ctx, e)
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
	res, err = tx.ExecContext(ctx, `UPDATE backup_attempts SET stage=?,updated_at=? WHERE id=? AND task_id=?`, stage, time.Now().UTC().Format(time.RFC3339Nano), a.Run.AttemptID, a.jobID)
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

func (a *exportAttempt) request(op string, index int, entry backup.Entry) driver.BackupCommand {
	c := a.command
	c.Action, c.ManifestDigest, c.Index, c.Size, c.SHA = op, a.evidence.ManifestDigest, index, entry.Size, entry.SHA256
	if op == "begin" {
		c.Method = a.pub.method
		c.Release, c.EnvSHA = a.pub.release, a.pub.work.Runtime.EnvSHA
		c.Env = map[string]string{}
		for _, k := range a.pub.method.EnvNames {
			c.Env[k] = a.pub.work.Env[k]
		}
		if a.pub.method.ContainerAccess && a.pub.work.Type == TypeDockerCompose {
			c.ComposeProject = driver.ManagedComposeProjectName(a.pub.work.Slug)
		}
	}
	return c
}

func (a *exportAttempt) send(ctx context.Context, op string, index int, dst io.Writer, entry backup.Entry) (driver.BackupResult, error) {
	c := a.request(op, index, entry)
	idle := time.Duration(a.o.limits().NoProgressTimeoutSec) * time.Second
	if op == "begin" {
		idle = 0
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, (time.Duration(a.pub.method.TimeoutSec)+30)*time.Second)
		defer cancel()
	}
	return a.o.systemd.Backup(ctx, a.pub.ref, c, dst, idle)
}

func (a *exportAttempt) execute(ctx context.Context, e *task.Execution) error {
	if err := a.o.library.Ready(); err != nil {
		return err
	}
	s := a.Run.Source
	p, err := a.o.resolveBackup(ctx, s.WorkloadID, s.MethodID, !a.Resume)
	if err != nil {
		return err
	}
	if !frozenSource(p, a.Run) {
		return projectConflict("method_changed")
	}
	a.pub = p
	a.command = driver.BackupCommand{AttemptID: a.Run.AttemptID, RequestID: a.evidence.RequestID, Identity: identity(p.work), ApprovalDigest: s.ApprovalDigest, ReleaseTask: p.work.Runtime.ReleaseTask, Version: s.Version, Revision: s.Revision}
	op := "status"
	if !a.Resume {
		if a.stage != "prepared" {
			return projectConflict("request_mismatch")
		}
		if err = a.request("begin", 0, backup.Entry{}).Validate(p.ref); err != nil {
			return err
		}
		if err = a.o.library.CheckDestination("", p.method.MaxBytes); err != nil {
			return err
		}
		var cancelled bool
		if err = a.o.workloads.db.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM backup_batches WHERE id=? AND cancelled=1)", a.Run.BatchID).Scan(&cancelled); err != nil || cancelled {
			return projectConflict("cancelled")
		}
		a.evidence.StartedAt = time.Now().UTC()
		if err = a.advance(ctx, "dispatched"); err != nil {
			return err
		}
		if err = a.journal(ctx, "dispatched"); err != nil {
			// No command was sent. A journal write failure cannot orphan
			// remote output or authorize a later status-only attempt.
			a.stage = "prepared"
			return err
		}
		op = "begin"
	} else {
		var id string
		err = a.o.workloads.db.QueryRowContext(ctx, "SELECT id FROM workload_backups WHERE attempt_id=? AND status='available'", a.Run.AttemptID).Scan(&id)
		if err == nil {
			rd, err := a.o.library.Open(ctx, id)
			if err != nil {
				return err
			}
			defer rd.Close()
			if rd.Record.AttemptID != a.Run.AttemptID || a.evidence.ManifestDigest == "" {
				return projectConflict("result_unknown")
			}
			return a.ack(ctx, id)
		}
		if !errors.Is(err, sql.ErrNoRows) || a.stage == "indexed" {
			return projectConflict("result_unknown")
		}
		if a.evidence.FailureReason != "" && a.evidence.ManifestDigest == "" {
			return a.ackFailure(ctx)
		}
	}
	result, err := a.send(ctx, op, 0, io.Discard, backup.Entry{})
	if err != nil {
		return err
	}
	a.evidence.Resolvable = false
	switch result.Status {
	case "not_started":
		if op != "begin" || result.Reason != "release_changed" {
			return projectConflict("result_unknown")
		}
		if err = a.journal(ctx, "resolved"); err != nil {
			return err
		}
		a.stage, a.reason = "failed", "preflight_failed"
		return projectConflict(a.reason)
	case "failed":
		if a.evidence.ManifestDigest != "" || result.ManifestDigest != "" {
			return projectConflict("result_unknown")
		}
		a.evidence.FailureReason = "export_failed"
		if slices.Contains([]string{"insufficient_space", "method_changed", "timeout", "empty_output", "missing_output", "entry_limit", "size_limit", "source_changed", "unsafe_entry"}, result.Reason) {
			a.evidence.FailureReason = result.Reason
		}
		if err = a.advance(ctx, "dispatched"); err != nil {
			return err
		}
		return a.ackFailure(ctx)
	case "sealed":
		if a.evidence.ManifestDigest != "" && a.evidence.ManifestDigest != result.ManifestDigest {
			return projectConflict("result_unknown")
		}
		a.evidence.ManifestDigest = result.ManifestDigest
		if a.evidence.SealedAt.IsZero() {
			a.evidence.SealedAt = time.Now().UTC()
		}
		if err = a.advance(ctx, "sealed"); err != nil {
			return err
		}
	default:
		a.evidence.Resolvable = op == "status" && result.Status == "unknown" && result.Reason == "stopped_no_output" && a.evidence.ManifestDigest == ""
		if err = a.advance(ctx, a.stage); err != nil {
			return err
		}
		return projectConflict("result_unknown")
	}
	var data bytes.Buffer
	if _, err = a.send(ctx, "manifest", 0, &data, backup.Entry{}); err != nil {
		return err
	}
	entries, total, err := backup.ValidateExport(data.Bytes(), p.method)
	if err != nil {
		return err
	}
	if _, err = a.o.workloads.db.ExecContext(ctx, `UPDATE backup_attempts SET bytes_total=? WHERE id=?`, total, a.Run.AttemptID); err != nil {
		return err
	}
	var config []byte
	var files []backup.Entry
	if a.Run.ContentMode == "disaster" {
		config, files, err = a.disaster(ctx)
		if err != nil {
			return err
		}
	}
	if err = a.advance(ctx, "receiving"); err != nil {
		return err
	}
	record := backup.Record{AttemptID: a.Run.AttemptID, BatchID: a.Run.BatchID, PlanID: a.Run.PlanID, ContentMode: a.Run.ContentMode, MethodID: s.MethodID,
		WorkloadID: s.WorkloadID, WorkloadName: s.WorkloadName, ServerID: s.ServerID, ServerName: s.ServerName, TemplateID: s.TemplateID, TemplateName: s.TemplateName, Version: s.Version,
		DeployedRevision: int64(s.Revision), FormatID: p.method.FormatID, FormatVersion: p.method.FormatVersion, DataAt: &a.evidence.SealedAt, StartedAt: &a.evidence.StartedAt}
	saved, err := a.o.library.Save(ctx, record, entries, files, func(section string, i int, out io.Writer) error {
		if section == "deployment" {
			item := files[i]
			if item.Path == "config.json" {
				_, err := out.Write(config)
				return err
			}
			file, err := a.o.workloads.templates.OpenSnapshot(s.TemplateID, s.Version, strings.TrimPrefix(item.Path, "template/"))
			if err != nil {
				return err
			}
			defer file.Close()
			_, err = io.Copy(out, file)
			return err
		}
		_, err := a.send(ctx, "fetch", i, out, entries[i])
		if err == nil {
			_, err = a.o.workloads.db.ExecContext(ctx, "UPDATE backup_attempts SET bytes_done=min(bytes_total,bytes_done+?) WHERE id=?", entries[i].Size, a.Run.AttemptID)
		}
		return err
	})
	if err != nil {
		return err
	}
	return a.ack(ctx, saved.ID)
}

// A lost acknowledgement may leave no attempt directory to query. Persist
// the terminal refusal first so a retry can repeat only the idempotent ack.
func (a *exportAttempt) ackFailure(ctx context.Context) error {
	if err := a.ack(ctx, ""); err != nil {
		return err
	}
	a.reason = a.evidence.FailureReason
	return projectConflict(a.reason)
}

func (a *exportAttempt) ack(ctx context.Context, id string) error {
	if id != "" {
		a.stage = "indexed"
	}
	a.command.BackupID = id
	if _, err := a.send(ctx, "ack", 0, io.Discard, backup.Entry{}); err != nil {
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

type disasterConfiguration struct {
	Type    string            `json:"type"`
	Spec    json.RawMessage   `json:"spec_json"`
	Env     map[string]string `json:"env_json"`
	Desired string            `json:"desired_state"`
}

func (a *exportAttempt) disaster(ctx context.Context) ([]byte, []backup.Entry, error) {
	s := a.pub.source
	w := a.pub.work
	chain, err := a.o.workloads.templates.Chain(ctx, s.TemplateID, s.Version, s.Version)
	if err != nil {
		return nil, nil, err
	}
	cfg, err := json.Marshal(disasterConfiguration{Type: w.Type, Spec: w.Spec, Env: w.Env, Desired: w.DesiredState})
	if err != nil {
		return nil, nil, err
	}
	entries := []backup.Entry{{Path: "config.json", Type: "file", Size: int64(len(cfg)), SHA256: digest(string(cfg)), Mode: 0600}, {Path: "template", Type: "directory", Mode: 0700}}
	for _, item := range chain[0].Entries {
		e := backup.Entry{Path: "template/" + item.Path, Type: item.Type, SHA256: item.SHA, Mode: item.Mode}
		if item.Type == "file" {
			f, err := a.o.workloads.templates.OpenSnapshot(s.TemplateID, s.Version, item.Path)
			if err != nil {
				return nil, nil, err
			}
			e.Size, err = io.Copy(io.Discard, f)
			f.Close()
			if err != nil {
				return nil, nil, err
			}
		}
		entries = append(entries, e)
	}
	return cfg, entries, nil
}

func (o *Operations) DiscardBackup(ctx context.Context, run backup.Run) error {
	p, err := o.resolveBackup(ctx, run.Source.WorkloadID, run.Source.MethodID, false)
	if err != nil {
		return err
	}
	if !frozenSource(p, run) {
		return projectConflict("method_changed")
	}
	var raw string
	var evidence attemptEvidence
	err = o.workloads.db.QueryRowContext(ctx, `SELECT evidence FROM backup_claims WHERE workload_id=? AND operation_id=? AND NOT EXISTS(SELECT 1 FROM tasks WHERE workload_id=? AND status IN ('running','pending'))`, run.Source.WorkloadID, run.AttemptID, run.Source.WorkloadID).Scan(&raw)
	if err != nil || json.Unmarshal([]byte(raw), &evidence) != nil || !evidence.Resolvable || evidence.RequestID == "" || evidence.Scope != p.source.ApprovalDigest || evidence.ManifestDigest != "" {
		return projectConflict("result_unknown")
	}
	s := p.source
	cmd := driver.BackupCommand{Action: "discard", AttemptID: run.AttemptID, RequestID: evidence.RequestID, Identity: identity(p.work), ApprovalDigest: s.ApprovalDigest, ReleaseTask: p.work.Runtime.ReleaseTask, Version: s.Version, Revision: s.Revision}
	_, err = o.systemd.Backup(ctx, p.ref, cmd, io.Discard, time.Duration(o.limits().NoProgressTimeoutSec)*time.Second)
	return err
}
