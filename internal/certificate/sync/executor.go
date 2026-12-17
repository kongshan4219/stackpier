package certsync

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/kongshan4219/stackpier/internal/apperr"
	"github.com/kongshan4219/stackpier/internal/remote"
	"github.com/kongshan4219/stackpier/internal/server"
	"github.com/kongshan4219/stackpier/internal/task"
)

type syncTaskRecord struct {
	TaskID          string
	TargetID        string
	CertificateID   string
	CertificateName string
	ServerID        string
	ServerName      string
	Directory       string
	Trigger         string
	PublicationID   string
	PublicationSeq  int64
	VersionID       *string
	BeforeVersionID *string
	RetryOf         *string
	Stage           string
	OperationID     string
	WriteStarted    bool
	Evidence        TaskEvidence
}

func readSyncTaskTx(ctx context.Context, q queryer, taskID string) (syncTaskRecord, error) {
	var r syncTaskRecord
	var writeInt int
	var evRaw string
	err := q.QueryRowContext(ctx, `
		SELECT
			task_id, target_id, certificate_id, certificate_name,
			server_id, server_name, directory, trigger,
			publication_id, publication_seq, version_id, before_version_id,
			retry_of, stage, operation_id, write_started, evidence_json
		FROM certificate_sync_tasks
		WHERE task_id=?`, taskID,
	).Scan(
		&r.TaskID, &r.TargetID, &r.CertificateID, &r.CertificateName,
		&r.ServerID, &r.ServerName, &r.Directory, &r.Trigger,
		&r.PublicationID, &r.PublicationSeq, &r.VersionID, &r.BeforeVersionID,
		&r.RetryOf, &r.Stage, &r.OperationID, &writeInt, &evRaw,
	)
	if err != nil {
		return r, err
	}
	r.WriteStarted = writeInt != 0
	if evRaw != "" {
		_ = json.Unmarshal([]byte(evRaw), &r.Evidence)
	}
	return r, nil
}

func safeReason(r string) string {
	switch r {
	case ReasonAuthorizationFrozen, ReasonServerOffline, ReasonIdentityChanged,
		ReasonPermissionDenied, ReasonPathConflict, ReasonSourceInvalid,
		ReasonTransferFailed, ReasonVerificationFailed, ReasonSwitchFailed,
		ReasonRollbackFailed, ReasonOutcomeUnknown:
		return r
	case "busy":
		return ReasonTransferFailed
	default:
		return ReasonOutcomeUnknown
	}
}

func classifyTransportError(err error) string {
	var mismatch *remote.HostKeyMismatchError
	if errors.As(err, &mismatch) {
		return ReasonIdentityChanged
	}
	var authErr *remote.AuthError
	if errors.As(err, &authErr) {
		return ReasonPermissionDenied
	}
	var connErr *remote.ConnectError
	var timeoutErr *remote.TimeoutError
	if errors.As(err, &connErr) || errors.As(err, &timeoutErr) || errors.Is(err, context.DeadlineExceeded) {
		return ReasonServerOffline
	}
	if errors.Is(err, errPermissionDenied) {
		return ReasonPermissionDenied
	}
	return ReasonTransferFailed
}

type taskOutcome struct {
	succeeded         bool
	stage             string
	result            string
	reason            string
	verifiedVersionID *string
	dirIdentity       string
	markNeedsReview   bool
	clearNeedsReview  bool
	notify            bool
	updateTarget      bool
	isReconcile       bool
}

func (s *Service) RunTask(ctx context.Context, exec *task.Execution) (task.ExecutionResult, error) {
	if exec == nil || exec.Task.Action != task.ActionCertificateSync {
		return task.ExecutionResult{}, apperr.New(http.StatusInternalServerError, apperr.CodeInternalError, "invalid certificate sync task", nil)
	}
	rec, err := readSyncTaskTx(ctx, s.db, exec.Task.ID)
	if err != nil {
		return task.ExecutionResult{}, apperr.New(http.StatusInternalServerError, apperr.CodeInternalError, "failed to load certificate sync task", nil)
	}

	opCtx, cancel := context.WithTimeout(ctx, s.opts.SyncTimeout)
	defer cancel()

	var outcome taskOutcome
	if rec.Trigger == TriggerReconcile {
		outcome = s.runReconcile(opCtx, exec, rec)
	} else {
		outcome = s.runSync(opCtx, exec, rec)
	}

	onComplete := func(txCtx context.Context, tx *sql.Tx) error {
		return s.commitTaskOutcomeTx(txCtx, tx, rec, outcome)
	}
	if outcome.succeeded {
		return task.ExecutionResult{
			OnCompleteTx: onComplete,
			OnCompletionFailureTx: func(txCtx context.Context, tx *sql.Tx) error {
				fallback := outcome
				fallback.succeeded = false
				fallback.result = ResultNeedsReview
				fallback.reason = ReasonOutcomeUnknown
				fallback.markNeedsReview = true
				fallback.clearNeedsReview = false
				fallback.notify = true
				return s.commitTaskOutcomeTx(txCtx, tx, rec, fallback)
			},
		}, nil
	}
	errCode := apperr.CodeConflict
	switch outcome.reason {
	case ReasonServerOffline:
		errCode = apperr.CodeSSHConnectFailed
	case ReasonPermissionDenied:
		errCode = apperr.CodeRemotePermissionDenied
	case ReasonIdentityChanged:
		errCode = apperr.CodeSSHHostKeyMismatch
	case ReasonSourceInvalid:
		errCode = apperr.CodeCertificateInvalid
	}
	msg := outcome.reason
	if msg == "" {
		msg = outcome.result
	}
	return task.ExecutionResult{
		OnCompleteTx:          onComplete,
		OnCompletionFailureTx: onComplete,
	}, apperr.New(http.StatusConflict, errCode, msg, map[string]any{"reason": outcome.reason, "result": outcome.result, "stage": outcome.stage})
}

func (s *Service) checkAuthorizationAndServer(ctx context.Context, rec syncTaskRecord, expectReview bool) (targetRow, server.Server, certMeta, publicationInfo, string) {
	rows, err := queryTargetRows(ctx, s.db, "WHERE t.id=? AND t.certificate_id=?", rec.TargetID, rec.CertificateID)
	if err != nil || len(rows) == 0 {
		return targetRow{}, server.Server{}, certMeta{}, publicationInfo{}, ReasonIdentityChanged
	}
	r := rows[0]
	if r.Frozen {
		return r, server.Server{}, certMeta{}, publicationInfo{}, ReasonAuthorizationFrozen
	}
	if expectReview && !r.NeedsReview {
		return r, server.Server{}, certMeta{}, publicationInfo{}, ReasonOutcomeUnknown
	}
	if !expectReview && r.NeedsReview {
		return r, server.Server{}, certMeta{}, publicationInfo{}, ReasonOutcomeUnknown
	}
	srv, err := readServerTx(ctx, s.db, r.ServerID)
	if err != nil {
		return r, server.Server{}, certMeta{}, publicationInfo{}, ReasonIdentityChanged
	}
	cert, err := readCertMeta(ctx, s.db, rec.CertificateID)
	if err != nil {
		return r, srv, certMeta{}, publicationInfo{}, ReasonSourceInvalid
	}
	liveIdent, err := buildIdentity(srv, cert.DirectoryName)
	if err != nil || liveIdent != rec.Evidence.Identity || liveIdent != r.Identity || strings.TrimSpace(srv.HostKeyFingerprint) == "" {
		return r, srv, cert, publicationInfo{}, ReasonIdentityChanged
	}
	pub, err := currentPublication(ctx, s.db, rec.CertificateID, cert.Current)
	if err != nil {
		return r, srv, cert, publicationInfo{}, ReasonSourceInvalid
	}
	return r, srv, cert, pub, ""
}

func isSuperseded(rec syncTaskRecord, cert certMeta, pub publicationInfo) bool {
	if cert.Current == nil || *cert.Current == "" {
		return true
	}
	if rec.PublicationSeq > 0 {
		return pub.Seq > rec.PublicationSeq || pub.ID != rec.PublicationID
	}
	if pub.Seq > 0 {
		return true
	}
	return value(rec.VersionID) != *cert.Current
}

func (s *Service) runSync(ctx context.Context, exec *task.Execution, rec syncTaskRecord) taskOutcome {
	r, srv, cert, curPub, authErr := s.checkAuthorizationAndServer(ctx, rec, false)
	if authErr != "" {
		_ = exec.AddSecrets(srv.SSHSecret, srv.SSHPassphrase)
		return taskOutcome{
			stage:        StagePreflight,
			result:       ResultFailed,
			reason:       authErr,
			notify:       true,
			updateTarget: true,
		}
	}
	if isSuperseded(rec, cert, curPub) {
		_ = exec.AddSecrets(srv.SSHSecret, srv.SSHPassphrase)
		return taskOutcome{
			stage:        StagePreflight,
			result:       ResultSuperseded,
			notify:       false,
			updateTarget: true,
		}
	}
	bundle, err := s.files.ExportForSync(ctx, rec.CertificateID, value(rec.VersionID))
	if err != nil {
		_ = exec.AddSecrets(srv.SSHSecret, srv.SSHPassphrase)
		return taskOutcome{
			stage:        StagePreflight,
			result:       ResultFailed,
			reason:       ReasonSourceInvalid,
			notify:       true,
			updateTarget: true,
		}
	}
	// Register every secret in one call before writing a single byte of output.
	if err := exec.AddSecrets(srv.SSHSecret, srv.SSHPassphrase, string(bundle.Files["privkey.pem"])); err != nil {
		return taskOutcome{
			stage:        StagePreflight,
			result:       ResultFailed,
			reason:       ReasonSourceInvalid,
			notify:       true,
			updateTarget: true,
		}
	}
	_, _ = fmt.Fprintf(exec.Output, "certificate sync started: certificate=%s server=%s version=%s\n", rec.CertificateName, rec.ServerName, value(rec.VersionID))

	var prevHashes map[string]string
	if rec.BeforeVersionID != nil && *rec.BeforeVersionID != "" {
		if h, e := s.files.VersionHashes(ctx, rec.CertificateID, *rec.BeforeVersionID); e == nil {
			prevHashes = h
		}
	}
	deliveryID := uuid.NewString()
	newDirIdentity := uuid.NewString()
	rec.Evidence.ExpectedHashes = bundle.Hashes
	rec.Evidence.PreviousHashes = prevHashes
	rec.Evidence.DeliveryID = deliveryID
	if r.DirectoryIdentity != "" {
		rec.Evidence.DirectoryIdentity = r.DirectoryIdentity
	}
	_, _ = s.db.ExecContext(ctx, `UPDATE certificate_sync_tasks SET evidence_json=?, updated_at=? WHERE task_id=?`, encode(rec.Evidence), stamp(s.now()), rec.TaskID)

	remoteTarget := remote.Target{
		ServerID:           srv.ID,
		Host:               srv.Host,
		Port:               srv.Port,
		Username:           srv.Username,
		AuthType:           srv.AuthType,
		Secret:             srv.SSHSecret,
		Passphrase:         srv.SSHPassphrase,
		HostKeyFingerprint: srv.HostKeyFingerprint,
		UseSudo:            srv.UseSudo,
		OnHostKeyLearned:   nil,
	}

	var preUploadFailed string
	// The driver calls AuthorizeSwitch only after the candidate is durable,
	// and returns after the switch receipt or the bounded SSH timeout.
	var release func()
	defer func() {
		if release != nil {
			release()
		}
	}()
	res, err := s.driver.Sync(ctx, remoteTarget, RemoteSyncRequest{
		ManagerID:            bundle.ManagerID,
		CertificateID:        rec.CertificateID,
		ServerID:             srv.ID,
		ManagedRoot:          srv.ManagedRoot,
		DirectoryName:        cert.DirectoryName,
		Directory:            rec.Directory,
		DirectoryIdentity:    r.DirectoryIdentity,
		NewDirectoryIdentity: newDirIdentity,
		OperationID:          rec.OperationID,
		DeliveryID:           deliveryID,
		ExpectedHashes:       bundle.Hashes,
		PrepareUpload: func(cbCtx context.Context, firstDelivery bool, previousDeliveryID, dirIdentity string) (map[string][]byte, bool, error) {
			if s.BeforeTransfer != nil {
				if hookErr := s.BeforeTransfer(cbCtx, rec.TaskID, rec.TargetID); hookErr != nil {
					return nil, false, hookErr
				}
			}
			// Re-verify authorization, identity, and latest publication before transmitting private key.
			_, _, latestCert, latestPub, checkReason := s.checkAuthorizationAndServer(cbCtx, rec, false)
			if checkReason != "" {
				preUploadFailed = checkReason
				return nil, false, nil
			}
			if isSuperseded(rec, latestCert, latestPub) {
				return nil, false, nil
			}
			rec.Evidence.PreviousDeliveryID = previousDeliveryID
			if dirIdentity != "" {
				rec.Evidence.DirectoryIdentity = dirIdentity
			}
			if _, dbErr := s.db.ExecContext(cbCtx, `
				UPDATE certificate_sync_tasks
				SET stage=?, write_started=1, evidence_json=?, updated_at=?
				WHERE task_id=?`,
				StageTransfer, encode(rec.Evidence), stamp(s.now()), rec.TaskID,
			); dbErr != nil {
				return nil, false, dbErr
			}
			return bundle.Files, true, nil
		},
		AuthorizeSwitch: func(cbCtx context.Context) (bool, error) {
			if s.BeforeSwitch != nil {
				if err := s.BeforeSwitch(cbCtx, rec.TaskID, rec.TargetID); err != nil {
					return false, err
				}
			}
			unlock, err := s.files.AcquireSwitch(cbCtx, rec.CertificateID)
			if err != nil {
				return false, err
			}
			release = unlock
			_, _, latest, pub, reason := s.checkAuthorizationAndServer(cbCtx, rec, false)
			if reason != "" {
				return false, errors.New("authorization check failed")
			}
			if isSuperseded(rec, latest, pub) {
				return false, nil
			}
			_, err = s.db.ExecContext(cbCtx, "UPDATE certificate_sync_tasks SET stage=? WHERE task_id=?", StageSwitch, rec.TaskID)
			return err == nil, err
		},
	})

	if preUploadFailed != "" {
		_, _ = fmt.Fprintf(exec.Output, "certificate sync aborted before transfer: reason=%s\n", preUploadFailed)
		return taskOutcome{
			stage:        StagePreflight,
			result:       ResultFailed,
			reason:       preUploadFailed,
			notify:       true,
			updateTarget: true,
		}
	}
	if res.Status == ResultSuperseded {
		_, _ = fmt.Fprintf(exec.Output, "certificate sync superseded by newer publication\n")
		return taskOutcome{
			stage:        StagePreflight,
			result:       ResultSuperseded,
			notify:       false,
			updateTarget: true,
		}
	}
	if err != nil {
		if res.UploadSent {
			_, _ = fmt.Fprintf(exec.Output, "certificate sync interrupted after transfer: outcome unknown, reconcile required\n")
			return taskOutcome{
				stage:           StageSwitch,
				result:          ResultNeedsReview,
				reason:          ReasonOutcomeUnknown,
				dirIdentity:     res.DirectoryIdentity,
				markNeedsReview: true,
				notify:          true,
				updateTarget:    true,
			}
		}
		reason := classifyTransportError(err)
		_, _ = fmt.Fprintf(exec.Output, "certificate sync failed before transfer: reason=%s\n", reason)
		return taskOutcome{
			stage:        StagePreflight,
			result:       ResultFailed,
			reason:       reason,
			notify:       true,
			updateTarget: true,
		}
	}
	if res.Error != "" {
		reason := safeReason(res.Error)
		stage := StagePreflight
		if res.UploadSent {
			stage = StageSwitch
		}
		if res.Status == ResultNeedsReview || (res.UploadSent && res.Status != ResultFailed) {
			_, _ = fmt.Fprintf(exec.Output, "certificate sync needs review: reason=%s\n", reason)
			return taskOutcome{
				stage:           stage,
				result:          ResultNeedsReview,
				reason:          reason,
				dirIdentity:     res.DirectoryIdentity,
				markNeedsReview: true,
				notify:          true,
				updateTarget:    true,
			}
		}
		_, _ = fmt.Fprintf(exec.Output, "certificate sync failed: reason=%s\n", reason)
		return taskOutcome{
			stage:        stage,
			result:       ResultFailed,
			reason:       reason,
			notify:       true,
			updateTarget: true,
		}
	}
	switch res.Status {
	case ResultUnchanged:
		_, _ = fmt.Fprintf(exec.Output, "certificate sync verified unchanged (zero upload)\n")
		return taskOutcome{
			succeeded:         true,
			stage:             StageVerify,
			result:            ResultUnchanged,
			verifiedVersionID: rec.VersionID,
			dirIdentity:       res.DirectoryIdentity,
			clearNeedsReview:  true,
			updateTarget:      true,
		}
	case ResultSynced:
		_, _ = fmt.Fprintf(exec.Output, "certificate sync completed and verified\n")
		return taskOutcome{
			succeeded:         true,
			stage:             StageReadback,
			result:            ResultSynced,
			verifiedVersionID: rec.VersionID,
			dirIdentity:       res.DirectoryIdentity,
			clearNeedsReview:  true,
			updateTarget:      true,
		}
	case ResultRolledBack:
		reason := safeReason(res.Reason)
		if res.Reason == "" {
			reason = ReasonVerificationFailed
		}
		_, _ = fmt.Fprintf(exec.Output, "certificate sync rolled back to previous generation: reason=%s\n", reason)
		return taskOutcome{
			stage:        StageRollback,
			result:       ResultRolledBack,
			reason:       reason,
			dirIdentity:  res.DirectoryIdentity,
			notify:       true,
			updateTarget: true,
		}
	case ResultNeedsReview:
		reason := safeReason(res.Reason)
		if res.Reason == "" {
			reason = ReasonOutcomeUnknown
		}
		stage := StageReadback
		if reason == ReasonRollbackFailed {
			stage = StageRollback
		}
		_, _ = fmt.Fprintf(exec.Output, "certificate sync needs review: reason=%s\n", reason)
		return taskOutcome{
			stage:           stage,
			result:          ResultNeedsReview,
			reason:          reason,
			dirIdentity:     res.DirectoryIdentity,
			markNeedsReview: true,
			notify:          true,
			updateTarget:    true,
		}
	default:
		return taskOutcome{
			stage:           StageSwitch,
			result:          ResultNeedsReview,
			reason:          ReasonOutcomeUnknown,
			markNeedsReview: true,
			notify:          true,
			updateTarget:    true,
		}
	}
}

func (s *Service) runReconcile(ctx context.Context, exec *task.Execution, rec syncTaskRecord) taskOutcome {
	_, srv, cert, _, authErr := s.checkAuthorizationAndServer(ctx, rec, true)
	_ = exec.AddSecrets(srv.SSHSecret, srv.SSHPassphrase)
	if authErr != "" {
		return taskOutcome{
			stage:           StageReconcile,
			result:          ResultNeedsReview,
			reason:          authErr,
			markNeedsReview: true,
			notify:          true,
			updateTarget:    true,
			isReconcile:     true,
		}
	}
	managerID, err := s.files.ManagerID()
	if err != nil {
		return taskOutcome{
			stage:           StageReconcile,
			result:          ResultNeedsReview,
			reason:          ReasonSourceInvalid,
			markNeedsReview: true,
			notify:          true,
			updateTarget:    true,
			isReconcile:     true,
		}
	}
	expectedHashes := rec.Evidence.ExpectedHashes
	if len(expectedHashes) == 0 && rec.VersionID != nil && *rec.VersionID != "" {
		if h, e := s.files.VersionHashes(ctx, rec.CertificateID, *rec.VersionID); e == nil {
			expectedHashes = h
		}
	}
	previousHashes := rec.Evidence.PreviousHashes
	if len(previousHashes) == 0 && rec.BeforeVersionID != nil && *rec.BeforeVersionID != "" {
		if h, e := s.files.VersionHashes(ctx, rec.CertificateID, *rec.BeforeVersionID); e == nil {
			previousHashes = h
		}
	}
	_, _ = fmt.Fprintf(exec.Output, "certificate sync reconcile started: certificate=%s server=%s\n", rec.CertificateName, rec.ServerName)

	remoteTarget := remote.Target{
		ServerID:           srv.ID,
		Host:               srv.Host,
		Port:               srv.Port,
		Username:           srv.Username,
		AuthType:           srv.AuthType,
		Secret:             srv.SSHSecret,
		Passphrase:         srv.SSHPassphrase,
		HostKeyFingerprint: srv.HostKeyFingerprint,
		UseSudo:            srv.UseSudo,
		OnHostKeyLearned:   nil,
	}
	res, err := s.driver.Reconcile(ctx, remoteTarget, RemoteReconcileRequest{
		OperationID: rec.Evidence.ReconcileOpID, DeliveryID: rec.Evidence.DeliveryID, PreviousDeliveryID: rec.Evidence.PreviousDeliveryID,
		ManagerID:         managerID,
		CertificateID:     rec.CertificateID,
		ServerID:          srv.ID,
		ManagedRoot:       srv.ManagedRoot,
		DirectoryName:     cert.DirectoryName,
		Directory:         rec.Directory,
		DirectoryIdentity: rec.Evidence.DirectoryIdentity,
		ExpectedHashes:    expectedHashes,
		PreviousHashes:    previousHashes,
	})
	if err != nil {
		reason := classifyTransportError(err)
		_, _ = fmt.Fprintf(exec.Output, "certificate sync reconcile could not reach target: reason=%s\n", reason)
		return taskOutcome{
			stage:           StageReconcile,
			result:          ResultNeedsReview,
			reason:          reason,
			markNeedsReview: true,
			notify:          true,
			updateTarget:    true,
			isReconcile:     true,
		}
	}
	if res.Error != "" {
		reason := safeReason(res.Error)
		if res.Error == "busy" {
			reason = ReasonOutcomeUnknown
		}
		_, _ = fmt.Fprintf(exec.Output, "certificate sync reconcile blocked: reason=%s\n", reason)
		return taskOutcome{
			stage:           StageReconcile,
			result:          ResultNeedsReview,
			reason:          reason,
			markNeedsReview: true,
			notify:          true,
			updateTarget:    true,
			isReconcile:     true,
		}
	}
	switch res.Status {
	case "matched_expected":
		_, _ = fmt.Fprintf(exec.Output, "certificate sync reconcile confirmed expected version\n")
		return taskOutcome{
			succeeded:         true,
			stage:             StageReconcile,
			result:            ResultSynced,
			verifiedVersionID: rec.VersionID,
			dirIdentity:       res.DirectoryIdentity,
			clearNeedsReview:  true,
			updateTarget:      true,
			isReconcile:       true,
		}
	case "matched_previous":
		_, _ = fmt.Fprintf(exec.Output, "certificate sync reconcile confirmed previous version intact\n")
		return taskOutcome{
			succeeded:         false,
			stage:             StageReconcile,
			result:            ResultRolledBack,
			reason:            ReasonSwitchFailed,
			verifiedVersionID: rec.BeforeVersionID,
			dirIdentity:       res.DirectoryIdentity,
			clearNeedsReview:  true,
			notify:            false,
			updateTarget:      true,
			isReconcile:       true,
		}
	case "not_written":
		if rec.BeforeVersionID == nil || *rec.BeforeVersionID == "" {
			_, _ = fmt.Fprintf(exec.Output, "certificate sync reconcile confirmed target not written\n")
			return taskOutcome{
				succeeded:        false,
				stage:            StageReconcile,
				result:           ResultFailed,
				reason:           ReasonTransferFailed,
				clearNeedsReview: true,
				notify:           false,
				updateTarget:     true,
				isReconcile:      true,
			}
		}
		_, _ = fmt.Fprintf(exec.Output, "certificate sync reconcile found expected managed directory missing\n")
		return taskOutcome{
			stage:           StageReconcile,
			result:          ResultNeedsReview,
			reason:          ReasonPathConflict,
			markNeedsReview: true,
			notify:          true,
			updateTarget:    true,
			isReconcile:     true,
		}
	default:
		_, _ = fmt.Fprintf(exec.Output, "certificate sync reconcile could not confirm remote state\n")
		return taskOutcome{
			stage:           StageReconcile,
			result:          ResultNeedsReview,
			reason:          ReasonOutcomeUnknown,
			dirIdentity:     res.DirectoryIdentity,
			markNeedsReview: true,
			notify:          true,
			updateTarget:    true,
			isReconcile:     true,
		}
	}
}

func (s *Service) commitTaskOutcomeTx(ctx context.Context, tx *sql.Tx, rec syncTaskRecord, out taskOutcome) error {
	nowStr := stamp(s.now())
	notifyState := "not_required"
	if out.notify {
		enqueued, err := s.enqueueSyncNotificationsTx(ctx, tx, rec, out, nowStr)
		if err != nil {
			return err
		}
		if enqueued {
			notifyState = "pending"
		}
	}
	if _, err := tx.ExecContext(ctx, `
		UPDATE certificate_sync_tasks
		SET active=0, stage=?, result=?, reason=?, verified_version_id=?, notification_state=?, updated_at=?
		WHERE task_id=?`,
		out.stage, out.result, out.reason, out.verifiedVersionID, notifyState, nowStr, rec.TaskID,
	); err != nil {
		return err
	}
	if !out.updateTarget {
		return nil
	}
	var exists bool
	if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM certificate_sync_targets WHERE id=?)`, rec.TargetID).Scan(&exists); err != nil || !exists {
		return err
	}
	if out.markNeedsReview {
		if _, err := tx.ExecContext(ctx, `DELETE FROM certificate_sync_pending WHERE target_id=?`, rec.TargetID); err != nil {
			return err
		}
		_, err := tx.ExecContext(ctx, `
			UPDATE certificate_sync_targets
			SET needs_review=1,
				directory_identity=CASE WHEN ?<>'' THEN ? ELSE directory_identity END,
				last_task_id=?, last_attempt_at=?, last_publication_id=?, last_result=?, reason=?, updated_at=?
			WHERE id=?`,
			out.dirIdentity, out.dirIdentity,
			rec.TaskID, nowStr, rec.PublicationID, out.result, out.reason, nowStr, rec.TargetID,
		)
		return err
	}
	if out.succeeded {
		_, err := tx.ExecContext(ctx, `
			UPDATE certificate_sync_targets
			SET needs_review=CASE WHEN frozen=1 THEN 1 ELSE 0 END,
				directory_identity=CASE WHEN ?<>'' THEN ? ELSE directory_identity END,
				verified_version_id=?, verified_at=?, verified_publication_id=?,
				last_task_id=?, last_attempt_at=?, last_publication_id=?, last_result=?, reason=CASE WHEN frozen=1 THEN reason ELSE '' END, updated_at=?
			WHERE id=?`,
			out.dirIdentity, out.dirIdentity,
			out.verifiedVersionID, nowStr, rec.PublicationID,
			rec.TaskID, nowStr, rec.PublicationID, out.result, nowStr, rec.TargetID,
		)
		return err
	}
	if out.result == ResultSuperseded {
		_, err := tx.ExecContext(ctx, `
			UPDATE certificate_sync_targets
			SET last_task_id=?, last_attempt_at=?, last_result=?, updated_at=?
			WHERE id=?`,
			rec.TaskID, nowStr, ResultSuperseded, nowStr, rec.TargetID,
		)
		return err
	}
	// Failed or rolled_back (or reconcile resolved to failed/rolled_back): preserve verified_version_id and verified_at.
	clearReview := 0
	if out.clearNeedsReview {
		clearReview = 1
	}
	_, err := tx.ExecContext(ctx, `
		UPDATE certificate_sync_targets
		SET needs_review=CASE WHEN frozen=1 THEN 1 WHEN ?=1 THEN 0 ELSE needs_review END,
			directory_identity=CASE WHEN ?<>'' THEN ? ELSE directory_identity END,
			last_task_id=?, last_attempt_at=?, last_publication_id=?, last_result=?, reason=CASE WHEN frozen=1 THEN reason ELSE ? END, updated_at=?
		WHERE id=?`,
		clearReview, out.dirIdentity, out.dirIdentity,
		rec.TaskID, nowStr, rec.PublicationID, out.result, out.reason, nowStr, rec.TargetID,
	)
	return err
}

// RecoverTasks runs inside task.Service.RecoverInterrupted's single transaction.
func (s *Service) RecoverTasks(ctx context.Context, tx *sql.Tx, interrupted []task.Task) error {
	nowStr := stamp(s.now())
	for _, item := range interrupted {
		if item.Action != task.ActionCertificateSync {
			continue
		}
		rec, err := readSyncTaskTx(ctx, tx, item.ID)
		if errors.Is(err, sql.ErrNoRows) {
			continue
		}
		if err != nil {
			return err
		}
		if rec.WriteStarted || rec.Trigger == TriggerReconcile ||
			rec.Stage == StageTransfer || rec.Stage == StageVerify || rec.Stage == StageSwitch ||
			rec.Stage == StageReadback || rec.Stage == StageRollback {
			if _, err := tx.ExecContext(ctx, `
				UPDATE certificate_sync_tasks
				SET active=0, result=?, reason=?, updated_at=?
				WHERE task_id=?`,
				ResultNeedsReview, ReasonOutcomeUnknown, nowStr, item.ID,
			); err != nil {
				return err
			}
			if _, err := tx.ExecContext(ctx, `DELETE FROM certificate_sync_pending WHERE target_id=?`, rec.TargetID); err != nil {
				return err
			}
			if _, err := tx.ExecContext(ctx, `
				UPDATE certificate_sync_targets
				SET needs_review=1, last_task_id=?, last_attempt_at=?, last_publication_id=?, last_result=?, reason=?, updated_at=?
				WHERE id=?`,
				item.ID, nowStr, rec.PublicationID, ResultNeedsReview, ReasonOutcomeUnknown, nowStr, rec.TargetID,
			); err != nil {
				return err
			}
			continue
		}
		// Never started remote write: mark interrupted task failed, and if it was
		// a publish-triggered task whose intent is still valid, preserve it in pending.
		if _, err := tx.ExecContext(ctx, `
			UPDATE certificate_sync_tasks
			SET active=0, result=?, reason=?, updated_at=?
			WHERE task_id=?`,
			ResultFailed, ReasonTransferFailed, nowStr, item.ID,
		); err != nil {
			return err
		}
		if rec.Trigger == TriggerPublish && rec.PublicationID != "" && rec.VersionID != nil {
			var autoInt, frozenInt, reviewInt, rev int
			err := tx.QueryRowContext(ctx, `SELECT auto_sync, frozen, needs_review, revision FROM certificate_sync_targets WHERE id=?`, rec.TargetID).Scan(&autoInt, &frozenInt, &reviewInt, &rev)
			if err != nil && !errors.Is(err, sql.ErrNoRows) {
				return err
			}
			if err == nil && autoInt != 0 && frozenInt == 0 && reviewInt == 0 && rev == rec.Evidence.TargetRevision {
				if _, err := tx.ExecContext(ctx, `
					INSERT INTO certificate_sync_pending(target_id, certificate_id, publication_id, publication_seq, version_id, target_revision, created_at, updated_at)
					VALUES(?, ?, ?, ?, ?, ?, ?, ?)
					ON CONFLICT(target_id) DO UPDATE SET
						publication_id=excluded.publication_id,
						publication_seq=excluded.publication_seq,
						version_id=excluded.version_id,
						target_revision=excluded.target_revision,
						updated_at=excluded.updated_at
					WHERE excluded.publication_seq > certificate_sync_pending.publication_seq`,
					rec.TargetID, rec.CertificateID, rec.PublicationID, rec.PublicationSeq, *rec.VersionID, rev, nowStr, nowStr,
				); err != nil {
					return err
				}
			}
		}
	}
	return nil
}

// DispatchPending atomically claims ready certificate_sync_pending rows and
// enqueues server certificate sync tasks into the shared task queue.
func (s *Service) DispatchPending(ctx context.Context) (int, error) {
	s.gate.RLock()
	stopped := s.stopped
	s.gate.RUnlock()
	if stopped {
		return 0, nil
	}
	rows, err := s.db.QueryContext(ctx, `
		SELECT p.target_id, p.certificate_id, p.publication_id, p.publication_seq, p.version_id, p.target_revision
		FROM certificate_sync_pending p
		JOIN certificate_sync_targets t ON t.id = p.target_id
		WHERE t.auto_sync=1 AND t.frozen=0 AND t.needs_review=0
		  AND NOT EXISTS(SELECT 1 FROM certificate_sync_tasks st WHERE st.target_id=t.id AND st.active=1)
		  AND NOT EXISTS(SELECT 1 FROM server_deletions sd WHERE sd.server_id=t.server_id AND sd.status='running')
		ORDER BY p.publication_seq ASC, p.target_id ASC`)
	if err != nil {
		return 0, err
	}
	type pendingRow struct {
		targetID, certID, pubID, versionID string
		pubSeq                             int64
		targetRev                          int
	}
	var pending []pendingRow
	for rows.Next() {
		var p pendingRow
		if err := rows.Scan(&p.targetID, &p.certID, &p.pubID, &p.pubSeq, &p.versionID, &p.targetRev); err != nil {
			rows.Close()
			return 0, err
		}
		pending = append(pending, p)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return 0, err
	}

	dispatched := 0
	for _, p := range pending {
		created, err := s.claimOnePending(ctx, p.targetID, p.certID, p.pubID, p.pubSeq, p.versionID, p.targetRev)
		if err != nil {
			continue
		}
		if created {
			dispatched++
		}
	}
	if dispatched > 0 && s.tasks != nil {
		s.tasks.NotifyPending()
	}
	return dispatched, nil
}

func (s *Service) claimOnePending(ctx context.Context, targetID, certID, pubID string, pubSeq int64, versionID string, revision int) (bool, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return false, err
	}
	defer tx.Rollback()

	var curPubID, curVerID string
	var curPubSeq int64
	err = tx.QueryRowContext(ctx, `SELECT publication_id, publication_seq, version_id FROM certificate_sync_pending WHERE target_id=?`, targetID).Scan(&curPubID, &curPubSeq, &curVerID)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if curPubID != pubID || curPubSeq != pubSeq || curVerID != versionID {
		return false, nil
	}
	tRows, err := queryTargetRows(ctx, tx, "WHERE t.id=? AND t.certificate_id=?", targetID, certID)
	if err != nil {
		return false, err
	}
	if len(tRows) == 0 {
		_, _ = tx.ExecContext(ctx, `DELETE FROM certificate_sync_pending WHERE target_id=?`, targetID)
		_ = tx.Commit()
		return false, nil
	}
	r := tRows[0]
	if r.Revision != revision {
		if _, err := tx.ExecContext(ctx, "DELETE FROM certificate_sync_pending WHERE target_id=? AND target_revision=?", targetID, revision); err != nil {
			return false, err
		}
		return false, tx.Commit()
	}
	if !r.AutoSync || r.Frozen || r.NeedsReview || r.ActiveTaskID != "" {
		if !r.AutoSync || r.Frozen || r.NeedsReview {
			_, _ = tx.ExecContext(ctx, `DELETE FROM certificate_sync_pending WHERE target_id=?`, targetID)
			_ = tx.Commit()
		}
		return false, nil
	}
	var deleting bool
	if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM server_deletions WHERE server_id=? AND status='running')`, r.ServerID).Scan(&deleting); err != nil || deleting {
		return false, err
	}
	cert, err := readCertMeta(ctx, tx, certID)
	if err != nil {
		return false, err
	}
	if cert.Current == nil {
		_, _ = tx.ExecContext(ctx, `DELETE FROM certificate_sync_pending WHERE target_id=?`, targetID)
		_ = tx.Commit()
		return false, nil
	}
	livePub, err := currentPublication(ctx, tx, certID, cert.Current)
	if err != nil {
		return false, err
	}
	if livePub.Seq > pubSeq {
		// Stale pending superseded by a newer publication; skip and wait for latest.
		return false, nil
	}
	srv, err := readServerTx(ctx, tx, r.ServerID)
	if err != nil {
		return false, err
	}
	// Resume the same interrupted task only when no remote write started.
	// A completed publication remains deduplicated, including after replay.
	nowStr := stamp(s.now())
	var taskID string
	var resumable bool
	err = tx.QueryRowContext(ctx, `SELECT st.task_id,
        t.status='failed' AND t.error_code=? AND st.write_started=0 AND st.stage='preflight'
        FROM certificate_sync_tasks st JOIN tasks t ON st.task_id=t.id
        WHERE st.target_id=? AND st.publication_id=? AND st.trigger='publish'`,
		apperr.CodeTaskInterrupted, targetID, pubID).Scan(&taskID, &resumable)
	switch {
	case errors.Is(err, sql.ErrNoRows):
		vid := versionID
		taskID, err = insertSyncTaskTx(ctx, tx, newSyncTaskSpec{
			targetID:        r.ID,
			targetRevision:  r.Revision,
			cert:            cert,
			srv:             srv,
			identity:        r.Identity,
			dirIdentity:     r.DirectoryIdentity,
			trigger:         TriggerPublish,
			pub:             publicationInfo{ID: pubID, Seq: pubSeq, VersionID: versionID},
			versionID:       &vid,
			beforeVersionID: r.VerifiedVersionID,
			now:             nowStr,
		})
		if err != nil {
			return false, err
		}

	case err != nil:
		return false, err
	case resumable:
		if _, err = tx.ExecContext(ctx, `UPDATE tasks SET status='pending', started_at=NULL,finished_at=NULL,error_code='',error_message='' WHERE id=?`, taskID); err != nil {
			return false, err
		}
		if _, err = tx.ExecContext(ctx, `UPDATE certificate_sync_tasks SET active=1,result='',reason='',updated_at=? WHERE task_id=?`, nowStr, taskID); err != nil {
			return false, err
		}
	default:
		if _, err = tx.ExecContext(ctx, `DELETE FROM certificate_sync_pending WHERE target_id=? AND publication_seq=?`, targetID, pubSeq); err != nil {
			return false, err
		}
		return false, tx.Commit()
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM certificate_sync_pending WHERE target_id=? AND publication_seq=?`, targetID, pubSeq); err != nil {
		return false, err
	}
	if _, err := tx.ExecContext(ctx, `UPDATE certificate_sync_targets SET last_task_id=?, updated_at=? WHERE id=?`, taskID, nowStr, targetID); err != nil {
		return false, err
	}
	if err := tx.Commit(); err != nil {
		return false, err
	}
	return true, nil
}

type notifyDelivery struct {
	Body  string `json:"body"`
	Tries int    `json:"tries"`
}

func (s *Service) enqueueSyncNotificationsTx(ctx context.Context, tx *sql.Tx, rec syncTaskRecord, out taskOutcome, nowStr string) (bool, error) {
	var raw string
	if err := tx.QueryRowContext(ctx, `SELECT webhook_ids FROM certificate_settings WHERE id=1`).Scan(&raw); err != nil {
		return false, err
	}
	var dests []string
	if err := json.Unmarshal([]byte(raw), &dests); err != nil || len(dests) == 0 {
		return false, err
	}
	event := "certificate_sync_failed"
	if out.result == ResultNeedsReview {
		event = "certificate_sync_needs_review"
	}
	body := encode(map[string]any{
		"event":            event,
		"level":            "error",
		"certificate_id":   rec.CertificateID,
		"certificate_name": rec.CertificateName,
		"server_id":        rec.ServerID,
		"server_name":      rec.ServerName,
		"version_id":       rec.VersionID,
		"stage":            out.stage,
		"result":           out.result,
		"reason":           out.reason,
		"task_id":          rec.TaskID,
	})
	anyInserted := false
	for _, dest := range dests {
		id := uuid.NewSHA1(uuid.NameSpaceOID, []byte(encode([]any{"cert_sync_notify", rec.TaskID, dest}))).String()
		res, err := tx.ExecContext(ctx, `
			INSERT INTO certificate_sync_notifications(id, task_id, certificate_id, server_id, destination_id, status, next_retry_at, data_json, created_at, updated_at)
			VALUES(?, ?, ?, ?, ?, 'pending', ?, ?, ?, ?)
			ON CONFLICT(task_id, destination_id) DO NOTHING`,
			id, rec.TaskID, rec.CertificateID, rec.ServerID, dest, nowStr, encode(notifyDelivery{Body: body}), nowStr, nowStr,
		)
		if err != nil {
			return false, err
		}
		if n, _ := res.RowsAffected(); n > 0 {
			anyInserted = true
		}
	}
	return anyInserted, nil
}

// DeliverNotification sends one due certificate sync webhook notification.
// Retries never re-transmit certificates or create new sync tasks.
func (s *Service) DeliverNotification(ctx context.Context) error {
	now := s.now()
	var id, taskID, dest, raw string
	err := s.db.QueryRowContext(ctx, `
		SELECT n.id, n.task_id, n.destination_id, n.data_json
		FROM certificate_sync_notifications n
		JOIN tasks t ON t.id = n.task_id
		WHERE n.status='pending' AND n.next_retry_at<=? AND t.status NOT IN ('pending','running')
		ORDER BY n.next_retry_at ASC, n.rowid ASC
		LIMIT 1`, stamp(now),
	).Scan(&id, &taskID, &dest, &raw)
	if err != nil {
		return err
	}
	var d notifyDelivery
	if err := json.Unmarshal([]byte(raw), &d); err != nil {
		return err
	}
	var webhookRaw string
	if err := s.db.QueryRowContext(ctx, `SELECT webhook_ids FROM certificate_settings WHERE id=1`).Scan(&webhookRaw); err != nil {
		return err
	}
	var configured []string
	_ = json.Unmarshal([]byte(webhookRaw), &configured)

	d.Tries++
	state := "sent"
	var next *string
	if s.opts.Send == nil || !slices.Contains(configured, dest) || s.opts.Send(ctx, dest, d.Body) != "" {
		state = "failed"
		if d.Tries <= 3 {
			state = "pending"
			next = optional(stamp(now.Add(time.Minute * time.Duration(d.Tries))))
		}
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	nowStr := stamp(s.now())
	res, err := tx.ExecContext(ctx, `
		UPDATE certificate_sync_notifications
		SET status=?, next_retry_at=?, data_json=?, updated_at=?
		WHERE id=? AND status='pending'`,
		state, next, encode(d), nowStr, id,
	)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return nil
	}
	var aggState string
	if err := tx.QueryRowContext(ctx, `
		SELECT CASE
			WHEN sum(status='pending')>0 THEN 'pending'
			WHEN sum(status='failed')>0 THEN 'failed'
			ELSE 'sent'
		END
		FROM certificate_sync_notifications
		WHERE task_id=?`, taskID,
	).Scan(&aggState); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `UPDATE certificate_sync_tasks SET notification_state=?, updated_at=? WHERE task_id=?`, aggState, nowStr, taskID); err != nil {
		return err
	}
	return tx.Commit()
}

// Run dispatches pending automatic sync intents and delivers failure webhook
// notifications until ctx is canceled.
func (s *Service) Run(ctx context.Context) {
	tick := time.NewTicker(time.Second)
	defer tick.Stop()
	for {
		if leave, ok := s.enter(); ok {
			_, _ = s.DispatchPending(ctx)
			for s.DeliverNotification(ctx) == nil {
			}
			leave()
		}
		select {
		case <-ctx.Done():
			return
		case <-s.wake:
		case <-tick.C:
		}
	}
}
