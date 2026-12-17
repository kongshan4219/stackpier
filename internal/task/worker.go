package task

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/kongshan4219/stackpier/internal/apperr"
	"github.com/kongshan4219/stackpier/internal/clock"
	"modernc.org/sqlite"
	sqlite3 "modernc.org/sqlite/lib"
)

const completionTxTimeout = 5 * time.Second

var (
	errPoolStopped   = errors.New("task worker pool stopped")
	errClaimReleased = errors.New("task is no longer running")
)

type workerPool struct {
	stopClaim context.CancelFunc
	stopRun   context.CancelCauseFunc
	done      chan struct{}
}

type claimedTask struct {
	task       Task
	workloadID string
	artifactID string
	inputJSON  json.RawMessage
}

// Start launches the fixed-size worker pool (maxConcurrency goroutines) to claim
// and execute pending tasks. Calling Start while already running is a no-op.
func (s *Service) Start(ctx context.Context) error {
	if ctx == nil {
		ctx = context.Background()
	}
	if s == nil || s.db == nil {
		return errors.New("task service db is not configured")
	}

	s.lifeMu.Lock()
	defer s.lifeMu.Unlock()

	if s.pool != nil {
		return nil
	}

	claimCtx, claimCancel := context.WithCancel(ctx)
	runCtx, runCancel := context.WithCancelCause(ctx)
	pool := &workerPool{claimCancel, runCancel, make(chan struct{})}
	s.pool = pool

	var wg sync.WaitGroup
	workers := s.maxConcurrency
	if workers <= 0 {
		workers = 1
	}
	wg.Add(workers)
	for i := 0; i < workers; i++ {
		go func(workerIdx int) {
			defer wg.Done()
			s.workerLoop(workerIdx, claimCtx, runCtx)
		}(i)
	}

	go func() {
		wg.Wait()
		claimCancel()
		runCancel(nil)
		s.lifeMu.Lock()
		s.pool = nil
		close(pool.done)
		s.lifeMu.Unlock()
	}()

	s.notifyPending()
	return nil
}

// Stop halts claiming new pending tasks and waits for in-flight tasks to finish
// within ctx's deadline. If ctx expires before in-flight tasks complete, Stop cancels
// their execution context, waits for workers to persist terminal state and exit safely,
// and returns ctx.Err().
func (s *Service) Stop(ctx context.Context) error {
	if ctx == nil {
		ctx = context.Background()
	}
	if s == nil {
		return nil
	}

	s.lifeMu.Lock()
	pool := s.pool
	s.lifeMu.Unlock()
	if pool == nil {
		return nil
	}
	pool.stopClaim()

	select {
	case <-pool.done:
		return nil
	case <-ctx.Done():
		pool.stopRun(errPoolStopped)
		<-pool.done
		return ctx.Err()
	}
}

// Pause prevents workers from claiming any further pending tasks until Resume is called.
// Synchronized with task claiming so tasks enqueued after Pause returns remain pending.
func (s *Service) Pause() {
	if s == nil {
		return
	}
	s.claimMu.Lock()
	if !s.paused {
		s.paused = true
		s.resumeCh = make(chan struct{})
	}
	s.claimMu.Unlock()
}

// Resume unblocks paused workers and immediately notifies them to claim pending tasks.
func (s *Service) Resume() {
	if s == nil {
		return
	}
	s.claimMu.Lock()
	if s.paused {
		s.paused = false
		if s.resumeCh != nil {
			close(s.resumeCh)
			s.resumeCh = nil
		}
	}
	s.claimMu.Unlock()
	s.notifyPending()
}

// SetClaimGate registers an optional hook invoked right before a worker attempts
// to claim a pending task. A blocking gate must observe ctx.Done(). A gate error
// delays the next attempt by the poll interval unless claiming is canceled.
func (s *Service) SetClaimGate(fn func(ctx context.Context) error) {
	if s == nil {
		return
	}
	s.claimMu.Lock()
	s.claimGate = fn
	s.claimMu.Unlock()
}

func (s *Service) notifyPending() {
	if s == nil || s.wakeCh == nil {
		return
	}
	select {
	case s.wakeCh <- struct{}{}:
	default:
	}
}

func (s *Service) waitIfPaused(ctx context.Context) bool {
	for {
		s.claimMu.Lock()
		paused := s.paused
		ch := s.resumeCh
		s.claimMu.Unlock()

		if ctx.Err() != nil {
			return false
		}
		if !paused || ch == nil {
			return true
		}

		select {
		case <-ch:
		case <-ctx.Done():
			return false
		}
	}
}

func (s *Service) getClaimGate() func(ctx context.Context) error {
	s.claimMu.Lock()
	gate := s.claimGate
	s.claimMu.Unlock()
	return gate
}

func (s *Service) workerLoop(workerIdx int, claimCtx, runCtx context.Context) {
	timer := time.NewTimer(s.pollInterval)
	defer timer.Stop()

	for {
		if !s.waitIfPaused(claimCtx) {
			return
		}

		if gate := s.getClaimGate(); gate != nil {
			if err := gate(claimCtx); err != nil {
				select {
				case <-claimCtx.Done():
					return
				case <-time.After(s.pollInterval):
				}
				continue
			}
		}

		claimed, found, err := s.tryClaimNextTask(claimCtx)
		if err != nil {
			if claimCtx.Err() != nil {
				return
			}
			s.logger.Warn("failed to claim pending task",
				slog.Int("worker", workerIdx),
				slog.Any("error", err),
			)
		} else if found {
			// Wake sibling idle workers in case additional pending tasks are waiting.
			s.notifyPending()
			s.executeClaimedTask(runCtx, claimed)
			continue
		}

		if !timer.Stop() {
			select {
			case <-timer.C:
			default:
			}
		}
		timer.Reset(s.pollInterval)

		select {
		case <-claimCtx.Done():
			return
		case <-s.wakeCh:
		case <-timer.C:
		}
	}
}

func (s *Service) tryClaimNextTask(ctx context.Context) (claimedTask, bool, error) {
	// Acquire the scarce SQLite connection before serializing with Pause.
	conn, err := s.db.Conn(ctx)
	if err != nil {
		return claimedTask{}, false, err
	}
	defer conn.Close()
	s.claimMu.Lock()
	defer s.claimMu.Unlock()
	if s.paused || ctx.Err() != nil {
		return claimedTask{}, false, nil
	}

	tx, err := conn.BeginTx(ctx, nil)
	if err != nil {
		return claimedTask{}, false, fmt.Errorf("begin claim task tx: %w", err)
	}
	defer func() {
		_ = tx.Rollback()
	}()

	row := tx.QueryRowContext(ctx, `
		SELECT `+s.columns()+` FROM tasks
		WHERE status = 'pending'
		ORDER BY created_at ASC, rowid ASC
		LIMIT 1`,
	)
	tsk, err := scanTask(row)
	if errors.Is(err, sql.ErrNoRows) {
		return claimedTask{}, false, nil
	}
	if err != nil {
		return claimedTask{}, false, fmt.Errorf("select pending task: %w", err)
	}

	startedAt := clock.FormatRFC3339(clock.Now())
	res, err := tx.ExecContext(ctx, `
		UPDATE tasks
		SET status = ?, started_at = ?
		WHERE id = ? AND status = 'pending'`,
		StatusRunning, startedAt, tsk.ID,
	)
	if err != nil {
		return claimedTask{}, false, fmt.Errorf("claim task %s: %w", tsk.ID, err)
	}
	affected, err := res.RowsAffected()
	if err != nil {
		return claimedTask{}, false, fmt.Errorf("check claimed task rows: %w", err)
	}
	if affected == 0 {
		return claimedTask{}, false, nil
	}

	var (
		execWorkloadID string
		execArtifactID sql.NullString
		execInputStr   string
	)
	artifactField := "artifact_id"
	if s.projects {
		artifactField = "NULL"
	}
	err = tx.QueryRowContext(ctx, `
		SELECT workload_id, `+artifactField+`, input_json
		FROM task_executions
		WHERE task_id = ?`,
		tsk.ID,
	).Scan(&execWorkloadID, &execArtifactID, &execInputStr)
	if errors.Is(err, sql.ErrNoRows) {
		if tsk.WorkloadID != nil {
			execWorkloadID = *tsk.WorkloadID
		}
		execInputStr = "{}"
	} else if err != nil {
		return claimedTask{}, false, fmt.Errorf("load task_execution %s: %w", tsk.ID, err)
	}

	if err := tx.Commit(); err != nil {
		return claimedTask{}, false, fmt.Errorf("commit claim task %s: %w", tsk.ID, err)
	}

	ts := startedAt
	tsk.Status = StatusRunning
	tsk.StartedAt = &ts

	trimmedInput := strings.TrimSpace(execInputStr)
	if trimmedInput == "" {
		trimmedInput = "{}"
	}

	return claimedTask{
		task:       tsk,
		workloadID: execWorkloadID,
		artifactID: execArtifactID.String,
		inputJSON:  json.RawMessage(trimmedInput),
	}, true, nil
}

func (s *Service) executeClaimedTask(runCtx context.Context, claimed claimedTask) {
	outBuf := NewOutputBuffer(s.outputMaxBytes)
	exec := &Execution{
		Task:       claimed.task,
		WorkloadID: claimed.workloadID,
		ArtifactID: claimed.artifactID,
		InputJSON:  claimed.inputJSON,
		Output:     outBuf,
		addSecrets: outBuf.AddSecrets,
	}

	flushDone := make(chan struct{})
	stopFlush := make(chan struct{})
	go func() {
		defer close(flushDone)
		s.outputFlushLoop(runCtx, claimed.task.ID, outBuf, stopFlush)
	}()

	result, runErr := s.invokeRunnerSafely(runCtx, exec)

	close(stopFlush)
	<-flushDone

	if err := outBuf.Flush(); err != nil {
		runErr = err
		// Never apply success effects, but retain compensation for a runner
		// which already published external state before the flush failed.
		result.OnCompleteTx = result.OnCompletionFailureTx
	}
	finalOutput := outBuf.String()
	secrets := outBuf.Secrets()

	status := StatusSucceeded
	errorCode := ""
	errorMessage := ""
	if runErr != nil {
		status = StatusFailed
		errorCode, errorMessage = s.classifyTaskError(runCtx, runErr, secrets)
	}

	if err := s.completeTask(claimed.task.ID, status, finalOutput, errorCode, errorMessage, result, secrets); err != nil {
		s.logger.Error("failed to persist terminal task state",
			slog.String("task_id", claimed.task.ID),
			slog.String("status", status),
			slog.String("error_code", errorCode),
			slog.String("error", RedactString(err.Error(), secrets...)),
		)
	}
}

func (s *Service) outputFlushLoop(runCtx context.Context, taskID string, outBuf *OutputBuffer, stopCh <-chan struct{}) {
	ticker := time.NewTicker(s.flushInterval)
	defer ticker.Stop()

	var lastVersion uint64
	for {
		select {
		case <-stopCh:
			return
		case <-ticker.C:
			ver := outBuf.Version()
			if ver == lastVersion {
				continue
			}
			snapshot := outBuf.Snapshot()
			flushCtx, cancel := context.WithTimeout(context.WithoutCancel(runCtx), completionTxTimeout)
			_, err := s.db.ExecContext(flushCtx, `
				UPDATE tasks
				SET output = ?
				WHERE id = ? AND status = 'running'`,
				snapshot, taskID,
			)
			cancel()
			if err != nil {
				s.logger.Warn("failed to flush streaming task output",
					slog.String("task_id", taskID),
					slog.Any("error", err),
				)
				continue
			}
			lastVersion = ver
		}
	}
}

func (s *Service) invokeRunnerSafely(ctx context.Context, exec *Execution) (res ExecutionResult, err error) {
	runner := s.getRunner()
	if runner == nil {
		return ExecutionResult{}, apperr.New(http.StatusInternalServerError, apperr.CodeInternalError, "task runner is not configured", nil)
	}

	defer func() {
		if r := recover(); r != nil {
			err = apperr.New(
				http.StatusInternalServerError,
				apperr.CodeInternalError,
				fmt.Sprintf("task runner panicked: %v", r),
				nil,
			)
			res = ExecutionResult{}
		}
	}()

	return runner.Run(ctx, exec)
}

func (s *Service) classifyTaskError(runCtx context.Context, err error, secrets []string) (string, string) {
	var appErr *apperr.AppError
	if errors.As(err, &appErr) && appErr != nil {
		code := appErr.Code
		if code == "" {
			code = apperr.CodeInternalError
		}
		return code, RedactString(formatAppErrorMessage(appErr), secrets...)
	}

	if errors.Is(err, context.Canceled) && errors.Is(context.Cause(runCtx), errPoolStopped) {
		return apperr.CodeTaskInterrupted, interruptedShutdownMessage
	}

	return apperr.CodeInternalError, RedactString(err.Error(), secrets...)
}

func formatAppErrorMessage(appErr *apperr.AppError) string {
	msg := appErr.Message
	if msg == "" {
		msg = appErr.Error()
	}
	details, ok := appErr.Details.(map[string]any)
	if !ok || len(details) == 0 {
		return msg
	}
	var parts []string
	if reason, ok := details["reason"].(string); ok {
		if reason = strings.TrimSpace(reason); reason != "" {
			parts = append(parts, "reason="+reason)
		}
	}
	var paths []string
	switch raw := details["paths"].(type) {
	case []string:
		for _, p := range raw {
			if p = strings.TrimSpace(p); p != "" {
				paths = append(paths, p)
			}
		}
	case []any:
		for _, item := range raw {
			if p, ok := item.(string); ok {
				if p = strings.TrimSpace(p); p != "" {
					paths = append(paths, p)
				}
			}
		}
	}
	if len(paths) > 0 {
		const maxDiagnosticPaths = 32
		if len(paths) > maxDiagnosticPaths {
			omitted := len(paths) - maxDiagnosticPaths
			parts = append(parts, fmt.Sprintf("paths=%s (+%d more)", strings.Join(paths[:maxDiagnosticPaths], ", "), omitted))
		} else {
			parts = append(parts, "paths="+strings.Join(paths, ", "))
		}
	}
	if len(parts) == 0 {
		return msg
	}
	return fmt.Sprintf("%s (%s)", msg, strings.Join(parts, "; "))
}

func (s *Service) completeTask(
	taskID, status, output, errorCode, errorMessage string,
	result ExecutionResult,
	secrets []string,
) error {
	finish := func(committed bool) {
		if result.FinalizeExternal == nil {
			return
		}
		err := s.finalizeExternal(taskID, committed, result.FinalizeExternal)
		if err != nil {
			message := RedactString(err.Error(), secrets...)
			s.logger.Error("external task finalization failed", "task_id", taskID, "committed", committed, "error", message)
			if !committed {
				errorMessage += "; " + message
			}
		}
	}
	syncFailureStage := ""
	if status == StatusFailed {
		syncFailureStage = result.SyncFailureStage
		finish(false) // Run itself can fail after publication.
	}
	err := s.persistCompletion(taskID, status, output, errorCode, errorMessage, syncFailureStage, result.OnCompleteTx, false)
	if err != nil && err != errClaimReleased {
		_, callbackFailed := err.(*completionCallbackError)
		if status != StatusSucceeded && !callbackFailed {
			return err
		}
		if status == StatusSucceeded || errorCode == "" {
			errorCode, errorMessage = s.classifyTaskError(context.Background(), err, secrets)
		}
		if status == StatusSucceeded {
			if result.FallbackSyncFailureStage != "" {
				syncFailureStage = result.FallbackSyncFailureStage
			}
			finish(false) // No further success attempts; no open transaction.
		}
		status = StatusFailed
		err = s.persistCompletion(taskID, status, output, errorCode, errorMessage, syncFailureStage, result.OnCompletionFailureTx, true)
	}
	if err == errClaimReleased {
		if result.FinalizeExternal != nil {
			s.logger.Warn("claim released during completion; not modifying external publication", "task_id", taskID)
		}
		return nil // Recovery or another worker already finalized this task.
	}
	if err != nil {
		return fmt.Errorf("persist failed fallback (%s: %s): %w", errorCode, errorMessage, err)
	}
	if status == StatusSucceeded {
		finish(true)
	}
	s.logger.Info("task completed", "task_id", taskID, "status", status, "error_code", errorCode)
	select {
	case s.completed <- struct{}{}:
	default:
	}
	s.runnerMu.RLock()
	listeners := append([]func(){}, s.extraComplete...)
	s.runnerMu.RUnlock()
	for _, fn := range listeners {
		fn()
	}
	return nil
}

func (s *Service) finalizeExternal(taskID string, committed bool, finish func(context.Context, bool) error) (err error) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if !committed {
		// Do not compensate on an ambiguous commit or a claim lost to recovery.
		var running bool
		if err := s.db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM tasks WHERE id=? AND status='running')`, taskID).Scan(&running); err != nil || !running {
			return errors.New("external restoration skipped: cannot confirm running task claim")
		}
	}
	defer func() {
		if recover() != nil {
			err = errors.New("external task finalizer panicked")
		}
	}()
	return finish(ctx, committed)
}

func (s *Service) persistCompletion(taskID, status, output, errorCode, errorMessage, syncFailureStage string, callback OnCompleteFunc, fallback bool) error {
	ctx, cancel := context.WithTimeout(context.Background(), completionTxTimeout)
	defer cancel()
	for retry := false; ; retry = true {
		err := s.runCompleteTx(ctx, taskID, status, output, errorCode, errorMessage, syncFailureStage, callback)
		if err == nil || err == errClaimReleased {
			return err
		}
		if _, callbackFailed := err.(*completionCallbackError); callbackFailed && !fallback {
			return err
		}
		if !retry {
			// The first attempt may have spent its entire budget awaiting the DB.
			cancel()
			ctx, cancel = context.WithTimeout(context.Background(), completionTxTimeout)
			defer cancel()
			continue
		}
		// Retry a rejected success once (a trigger/effect may have rolled back).
		// Sustained rejection isn't lock contention: switch to the failed tx.
		if status == StatusSucceeded && (sqlitePrimaryCode(err) == sqlite3.SQLITE_CONSTRAINT || errors.Is(err, sql.ErrNoRows)) {
			return err
		}
		select {
		case <-ctx.Done():
			return err
		case <-time.After(50 * time.Millisecond):
		}
	}
}

type completionCallbackError struct{ error }

func (e *completionCallbackError) Unwrap() error { return e.error }

func sqlitePrimaryCode(err error) int {
	var dbErr *sqlite.Error
	if errors.As(err, &dbErr) {
		return dbErr.Code() & 0xff
	}
	return 0
}

func invokeCompletion(ctx context.Context, tx *sql.Tx, callback OnCompleteFunc) (err error) {
	defer func() {
		if recover() != nil {
			err = errors.New("task completion callback panicked")
		}
	}()
	return callback(ctx, tx)
}

func (s *Service) runCompleteTx(
	ctx context.Context,
	taskID, status, output, errorCode, errorMessage, syncFailureStage string,
	onComplete OnCompleteFunc,
) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin complete task tx: %w", err)
	}
	defer func() {
		_ = tx.Rollback()
	}()

	// Recovery releases the unique active-workload claim. Fence every attempt
	// in the same transaction as its callback, including failure fallbacks.
	var running bool
	if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM tasks WHERE id=? AND status='running')`, taskID).Scan(&running); err != nil {
		return err
	}
	if !running {
		return errClaimReleased
	}

	if onComplete != nil {
		if err := invokeCompletion(ctx, tx, onComplete); err != nil {
			switch sqlitePrimaryCode(err) {
			case sqlite3.SQLITE_BUSY, sqlite3.SQLITE_LOCKED:
				return err
			}
			return &completionCallbackError{err}
		}
	}

	if s.projects {
		if err := finishProjectRefs(ctx, tx, taskID); err != nil {
			return err
		}
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM task_executions WHERE task_id = ?`, taskID); err != nil {
		return fmt.Errorf("delete task_execution %s: %w", taskID, err)
	}

	finishedAt := clock.FormatRFC3339(clock.Now())
	res, err := tx.ExecContext(ctx, `
		UPDATE tasks
		SET status = ?,
			output = ?,
			error_code = ?,
			error_message = ?,
			sync_failure_stage = ?,
			finished_at = ?
		WHERE id = ? AND status = 'running'`,
		status, output, errorCode, errorMessage, syncFailureStage, finishedAt, taskID,
	)
	if err != nil {
		return fmt.Errorf("update completed task %s: %w", taskID, err)
	}
	if n, err := res.RowsAffected(); err != nil {
		return err
	} else if n == 0 { // A trigger may IGNORE rather than abort the update.
		return fmt.Errorf("update completed task %s: %w", taskID, sql.ErrNoRows)
	}

	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit complete task %s: %w", taskID, err)
	}
	return nil
}
