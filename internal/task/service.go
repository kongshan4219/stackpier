package task

import (
	"bytes"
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

	"github.com/google/uuid"
	"github.com/kongshan4219/stackpier/internal/apperr"
	"github.com/kongshan4219/stackpier/internal/clock"
	"github.com/kongshan4219/stackpier/internal/config"
	"github.com/kongshan4219/stackpier/internal/filegate"
	"modernc.org/sqlite"
)

const (
	defaultFlushInterval = 250 * time.Millisecond
	defaultPollInterval  = 100 * time.Millisecond

	sqliteConstraintUniqueCode = 2067

	interruptedRecoveryMessage = "task interrupted by server restart"
	interruptedShutdownMessage = "task interrupted during graceful shutdown"
)

const taskSelectColumns = `
	id, server_id, workload_id, action, status,
	payload_json, output, error_code, error_message, sync_failure_stage,
	started_at, finished_at, created_at
`

// Option configures a task Service.
type Option func(*Service)

// WithCompletionSignal notifies a scheduler after terminal persistence. A buffered
// channel coalesces notifications while a full refresh is already in progress.
func WithCompletionSignal(ch chan<- struct{}) Option { return func(s *Service) { s.completed = ch } }

// WithMaxConcurrency sets the maximum number of tasks executed concurrently.
// Non-positive values keep the default (config.DefaultTaskMaxConcurrency).
func WithMaxConcurrency(n int) Option {
	return func(s *Service) {
		if n > 0 {
			s.maxConcurrency = n
		}
	}
}

// WithOutputMaxBytes sets the maximum retained tail size for task output logs.
// Non-positive values keep the default (config.DefaultTaskOutputMaxBytes).
func WithOutputMaxBytes(n int) Option {
	return func(s *Service) {
		if n > 0 {
			s.outputMaxBytes = n
		}
	}
}

// WithLogger sets the structured logger used by the task service.
func WithLogger(logger *slog.Logger) Option {
	return func(s *Service) {
		if logger != nil {
			s.logger = logger
		}
	}
}

// WithFlushInterval overrides how frequently running tasks flush redacted tail output
// to SQLite. Non-positive values keep the default.
func WithFlushInterval(d time.Duration) Option {
	return func(s *Service) {
		if d > 0 {
			s.flushInterval = d
		}
	}
}

// WithPollInterval overrides the fallback queue polling interval.
// Non-positive values keep the default.
func WithPollInterval(d time.Duration) Option {
	return func(s *Service) {
		if d > 0 {
			s.pollInterval = d
		}
	}
}

func (s *Service) UseProjectTemplates() { s.projects = true }

// Service manages asynchronous task admission, querying, recovery, and worker execution.
type Service struct {
	projects       bool
	db             *sql.DB
	completed      chan<- struct{}
	maxConcurrency int
	outputMaxBytes int
	flushInterval  time.Duration
	pollInterval   time.Duration
	logger         *slog.Logger

	runnerMu      sync.RWMutex
	runner        Runner
	recoverHooks  []RecoverFunc
	extraComplete []func()

	// Lifecycle coordination for Start/Stop.
	lifeMu sync.Mutex
	pool   *workerPool
	wakeCh chan struct{}

	// Claim serialization and deterministic test controls (Pause/Resume/ClaimGate).
	claimMu   sync.Mutex
	paused    bool
	resumeCh  chan struct{}
	claimGate func(ctx context.Context) error
}

// NewService constructs a task Service backed by db with an optional Runner.
func NewService(db *sql.DB, runner Runner, opts ...Option) *Service {
	s := &Service{
		db:             db,
		runner:         runner,
		maxConcurrency: config.DefaultTaskMaxConcurrency,
		outputMaxBytes: config.DefaultTaskOutputMaxBytes,
		flushInterval:  defaultFlushInterval,
		pollInterval:   defaultPollInterval,
		logger:         slog.Default(),
		wakeCh:         make(chan struct{}, 1),
	}
	for _, opt := range opts {
		if opt != nil {
			opt(s)
		}
	}
	if s.logger == nil {
		s.logger = slog.Default()
	}
	return s
}

// SetRunner attaches or replaces the Runner executed by worker goroutines.
func (s *Service) SetRunner(runner Runner) {
	if s == nil {
		return
	}
	s.runnerMu.Lock()
	s.runner = runner
	s.runnerMu.Unlock()
}

// AddRecoveryHook registers a hook executed transactionally inside RecoverInterrupted.
func (s *Service) AddRecoveryHook(fn RecoverFunc) {
	if s == nil || fn == nil {
		return
	}
	s.runnerMu.Lock()
	s.recoverHooks = append(s.recoverHooks, fn)
	s.runnerMu.Unlock()
}

// AddCompletionListener registers a non-blocking callback invoked after a task
// persists terminal state.
func (s *Service) AddCompletionListener(fn func()) {
	if s == nil || fn == nil {
		return
	}
	s.runnerMu.Lock()
	s.extraComplete = append(s.extraComplete, fn)
	s.runnerMu.Unlock()
}

// NotifyPending wakes an idle worker to claim newly inserted pending tasks.
func (s *Service) NotifyPending() {
	s.notifyPending()
}

func (s *Service) getRunner() Runner {
	if s == nil {
		return nil
	}
	s.runnerMu.RLock()
	r := s.runner
	s.runnerMu.RUnlock()
	return r
}

// Enqueue admits a new pending asynchronous task inside a single SQLite transaction.
// It rejects concurrent active tasks on the same workload with 409 WORKLOAD_BUSY
// (enforced both explicitly and by partial unique index idx_tasks_active_workload),
// runs optional req.PrepareTx to fix config/artifact/env snapshots atomically,
// inserts into tasks and task_executions, and wakes an idle worker after commit.
func (s *Service) Enqueue(ctx context.Context, req EnqueueRequest) (Task, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if s == nil || s.db == nil {
		return Task{}, errors.New("task service db is not configured")
	}
	if !IsValidAction(req.Action) || (req.Action == ActionBackup || req.Action == ActionCertificateSync) && !s.projects {
		return Task{}, validationError("action", "invalid_value", fmt.Sprintf("unsupported task action %q", req.Action))
	}

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return Task{}, fmt.Errorf("begin enqueue task tx: %w", err)
	}
	defer func() {
		_ = tx.Rollback()
	}()

	serverID := strings.TrimSpace(req.ServerID)
	workloadID := strings.TrimSpace(req.WorkloadID)
	payload := req.Payload
	inputJSON := req.InputJSON
	artifactID := strings.TrimSpace(req.ArtifactID)

	if workloadID != "" {
		activeID, err := s.ActiveTaskIDTx(ctx, tx, workloadID)
		if err != nil {
			return Task{}, err
		}
		if activeID != "" {
			return Task{}, workloadBusyError(workloadID, activeID)
		}
	}

	if req.PrepareTx != nil {
		prepared, err := req.PrepareTx(ctx, tx)
		if err != nil {
			return Task{}, err
		}
		if v := strings.TrimSpace(prepared.ServerID); v != "" {
			serverID = v
		}
		if v := strings.TrimSpace(prepared.WorkloadID); v != "" {
			workloadID = v
		}
		if len(bytes.TrimSpace(prepared.Payload)) > 0 {
			payload = prepared.Payload
		}
		if len(bytes.TrimSpace(prepared.InputJSON)) > 0 {
			inputJSON = prepared.InputJSON
		}
		if v := strings.TrimSpace(prepared.ArtifactID); v != "" {
			artifactID = v
		}
	}

	if serverID == "" {
		return Task{}, validationError("server_id", "required", "server_id is required")
	}
	if workloadID == "" && req.Action != ActionCertificateSync {
		return Task{}, validationError("workload_id", "required", "workload_id is required")
	}
	if err := filegate.Check(s.db, serverID, workloadID); err != nil {
		return Task{}, err
	}

	if workloadID != "" && workloadID != strings.TrimSpace(req.WorkloadID) {
		activeID, err := s.ActiveTaskIDTx(ctx, tx, workloadID)
		if err != nil {
			return Task{}, err
		}
		if activeID != "" {
			return Task{}, workloadBusyError(workloadID, activeID)
		}
	}

	if s.projects {
		var owner string
		if workloadID != "" {
			err = tx.QueryRowContext(ctx, `SELECT coalesce((SELECT operation_id FROM backup_claims WHERE workload_id=?),
			(SELECT id FROM server_deletions WHERE server_id=? AND status='running'),'')`, workloadID, serverID).Scan(&owner)
		} else {
			err = tx.QueryRowContext(ctx, `SELECT coalesce((SELECT id FROM server_deletions WHERE server_id=? AND status='running'),'')`, serverID).Scan(&owner)
		}
		if err != nil {
			return Task{}, err
		}
		if owner != "" && (req.Action != ActionBackup || req.ResumeAttemptID != owner) {
			if workloadID != "" {
				return Task{}, workloadBusyError(workloadID, owner)
			}
			return Task{}, apperr.New(http.StatusConflict, apperr.CodeConflict, "server is currently busy", map[string]any{"reason": "busy", "active_task_id": owner})
		}
	}
	normalizedPayload, err := normalizeObjectJSON(payload, "payload")
	if err != nil {
		return Task{}, err
	}
	normalizedInput, err := normalizeRawJSON(inputJSON, "input_json")
	if err != nil {
		return Task{}, err
	}

	now := clock.FormatRFC3339(clock.Now())
	taskID := uuid.NewString()

	var workloadArg any
	if workloadID != "" {
		workloadArg = workloadID
	}
	if _, err := tx.ExecContext(ctx, `
		INSERT INTO tasks (
			id, server_id, workload_id, action, status,
			payload_json, output, error_code, error_message,
			started_at, finished_at, created_at
		) VALUES (?, ?, ?, ?, ?, ?, '', '', '', NULL, NULL, ?)`,
		taskID, serverID, workloadArg, req.Action, StatusPending, string(normalizedPayload), now,
	); err != nil {
		if isUniqueConstraintError(err) && workloadID != "" {
			activeID, _ := s.ActiveTaskIDTx(ctx, tx, workloadID)
			return Task{}, workloadBusyError(workloadID, activeID)
		}
		return Task{}, fmt.Errorf("insert task: %w", err)
	}

	if s.projects {
		if req.BindTx == nil {
			return Task{}, errors.New("missing project task binding")
		}
		if err = req.BindTx(ctx, tx, taskID); err != nil {
			return Task{}, err
		}
		if req.Action != ActionCertificateSync {
			if _, err = tx.ExecContext(ctx, "INSERT INTO task_executions(task_id,workload_id,input_json,created_at) VALUES(?,?,?,?)", taskID, workloadID, string(normalizedInput), now); err != nil {
				return Task{}, err
			}
		}
	} else {
		nullArtifact := sql.NullString{String: artifactID, Valid: artifactID != ""}
		if _, err := tx.ExecContext(ctx, `
		INSERT INTO task_executions (task_id, workload_id, artifact_id, input_json, created_at)
		VALUES (?, ?, ?, ?, ?)`,
			taskID, workloadID, nullArtifact, string(normalizedInput), now,
		); err != nil {
			return Task{}, fmt.Errorf("insert task execution: %w", err)
		}
	}

	if err := tx.Commit(); err != nil {
		return Task{}, fmt.Errorf("commit enqueue task tx: %w", err)
	}

	s.notifyPending()

	var widPtr *string
	if workloadID != "" {
		wid := workloadID
		widPtr = &wid
	}
	created := Task{
		ID:           taskID,
		ServerID:     serverID,
		WorkloadID:   widPtr,
		Action:       req.Action,
		Status:       StatusPending,
		Payload:      normalizedPayload,
		Output:       "",
		ErrorCode:    "",
		ErrorMessage: "",
		StartedAt:    nil,
		FinishedAt:   nil,
		CreatedAt:    now,
	}

	s.logger.Info("task enqueued",
		slog.String("task_id", created.ID),
		slog.String("server_id", created.ServerID),
		slog.String("workload_id", workloadID),
		slog.String("action", created.Action),
	)
	return created, nil
}

// ActiveTaskIDTx returns the ID of the active (pending or running) task for workloadID
// within tx, or empty string when none exists. Matches workload.ActiveTaskCheck.
func (s *Service) ActiveTaskIDTx(ctx context.Context, tx *sql.Tx, workloadID string) (string, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if tx == nil {
		return "", errors.New("transaction must not be nil")
	}

	var activeID string
	err := tx.QueryRowContext(ctx, `
		SELECT id FROM tasks
		WHERE workload_id = ? AND status IN ('pending', 'running')
		ORDER BY created_at ASC, rowid ASC
		LIMIT 1`,
		workloadID,
	).Scan(&activeID)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	if err != nil {
		return "", fmt.Errorf("query active task for workload %s: %w", workloadID, err)
	}
	return activeID, nil
}

// ReferencedWorkloadIDsTx returns the sorted unique list of workload IDs whose active
// task executions currently reference artifactID, queried within tx.
func (s *Service) ReferencedWorkloadIDsTx(ctx context.Context, tx *sql.Tx, artifactID string) ([]string, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if tx == nil {
		return nil, errors.New("transaction must not be nil")
	}

	rows, err := tx.QueryContext(ctx, `
		SELECT DISTINCT workload_id FROM task_executions
		WHERE artifact_id = ?
		ORDER BY workload_id ASC`,
		artifactID,
	)
	if err != nil {
		return nil, fmt.Errorf("query active task artifact references: %w", err)
	}
	defer func() {
		_ = rows.Close()
	}()

	ids := make([]string, 0)
	for rows.Next() {
		var wid string
		if err := rows.Scan(&wid); err != nil {
			return nil, fmt.Errorf("scan task artifact reference: %w", err)
		}
		ids = append(ids, wid)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate task artifact references: %w", err)
	}
	return ids, nil
}

// ArtifactReferenceCheck returns a transactional reference check compatible with
// artifact.ReferenceCheck that blocks deleting any artifact referenced by active tasks.
func (s *Service) ArtifactReferenceCheck() func(context.Context, *sql.Tx, string) error {
	return func(ctx context.Context, tx *sql.Tx, artifactID string) error {
		ids, err := s.ReferencedWorkloadIDsTx(ctx, tx, artifactID)
		if err != nil {
			return err
		}
		if len(ids) > 0 {
			return apperr.New(
				http.StatusConflict,
				apperr.CodeArtifactInUse,
				"artifact is referenced by one or more active tasks",
				map[string]any{
					"artifact_id":  artifactID,
					"workload_ids": ids,
				},
			)
		}
		return nil
	}
}

// Get retrieves a single task by ID, returning 404 NOT_FOUND if absent.
func (s *Service) Get(ctx context.Context, id string) (Task, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if s == nil || s.db == nil {
		return Task{}, errors.New("task service db is not configured")
	}

	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return Task{}, fmt.Errorf("begin get task tx: %w", err)
	}
	defer func() {
		_ = tx.Rollback()
	}()

	row := tx.QueryRowContext(ctx, `SELECT `+s.columns()+` FROM tasks WHERE id = ?`, id)
	t, err := scanTask(row)
	if errors.Is(err, sql.ErrNoRows) {
		return Task{}, taskNotFoundError(id)
	}
	if err != nil {
		return Task{}, fmt.Errorf("query task %s: %w", id, err)
	}
	if s.projects {
		if t.Action == ActionCertificateSync {
			details, err := loadCertificateSyncDetailsTx(ctx, tx, []string{t.ID})
			if err != nil {
				return Task{}, err
			}
			if d, ok := details[t.ID]; ok {
				t.CertificateSync = d
			}
		}
		return t, nil
	}
	resultsByTask, err := loadTaskMappingResultsTx(ctx, tx, []string{t.ID})
	if err != nil {
		return Task{}, err
	}
	if results := resultsByTask[t.ID]; len(results) > 0 {
		t.MappingResults = results
	}
	return t, nil
}

// List returns tasks matching filter ordered by created_at DESC along with the total
// count of matching tasks across all pages.
func (s *Service) List(ctx context.Context, filter ListFilter) ([]Task, int, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if s == nil || s.db == nil {
		return nil, 0, errors.New("task service db is not configured")
	}

	if filter.Status != "" && !IsValidStatus(filter.Status) {
		return nil, 0, validationError("status", "invalid_value", fmt.Sprintf("unsupported task status %q", filter.Status))
	}

	limit := filter.Limit
	if limit == 0 {
		limit = DefaultListLimit
	}
	if limit < MinListLimit || limit > MaxListLimit {
		return nil, 0, validationError("limit", "out_of_range", fmt.Sprintf("limit must be between %d and %d", MinListLimit, MaxListLimit))
	}
	if filter.Offset < 0 {
		return nil, 0, validationError("offset", "out_of_range", "offset must be >= 0")
	}

	var (
		clauses []string
		args    []any
	)
	if filter.ServerID != "" {
		clauses = append(clauses, "server_id = ?")
		args = append(args, filter.ServerID)
	}
	if filter.WorkloadID != "" {
		clauses = append(clauses, "workload_id = ?")
		args = append(args, filter.WorkloadID)
	}
	if filter.Status != "" {
		clauses = append(clauses, "status = ?")
		args = append(args, filter.Status)
	}

	whereSQL := ""
	if len(clauses) > 0 {
		whereSQL = " WHERE " + strings.Join(clauses, " AND ")
	}

	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return nil, 0, fmt.Errorf("begin list tasks tx: %w", err)
	}
	defer func() {
		_ = tx.Rollback()
	}()

	var total int
	if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM tasks`+whereSQL, args...).Scan(&total); err != nil {
		return nil, 0, fmt.Errorf("count tasks: %w", err)
	}

	pageArgs := append(append([]any{}, args...), limit, filter.Offset)
	rows, err := tx.QueryContext(
		ctx,
		`SELECT `+s.columns()+` FROM tasks`+whereSQL+` ORDER BY created_at DESC, rowid DESC LIMIT ? OFFSET ?`,
		pageArgs...,
	)
	if err != nil {
		return nil, 0, fmt.Errorf("list tasks: %w", err)
	}
	defer func() {
		_ = rows.Close()
	}()

	items := make([]Task, 0)
	for rows.Next() {
		item, err := scanTask(rows)
		if err != nil {
			return nil, 0, fmt.Errorf("scan task row: %w", err)
		}
		items = append(items, item)
	}
	if err := rows.Err(); err != nil {
		return nil, 0, fmt.Errorf("iterate task rows: %w", err)
	}
	if len(items) > 0 && s.projects {
		var syncIDs []string
		for i := range items {
			if items[i].Action == ActionCertificateSync {
				syncIDs = append(syncIDs, items[i].ID)
			}
		}
		if len(syncIDs) > 0 {
			details, err := loadCertificateSyncDetailsTx(ctx, tx, syncIDs)
			if err != nil {
				return nil, 0, err
			}
			for i := range items {
				if d, ok := details[items[i].ID]; ok {
					items[i].CertificateSync = d
				}
			}
		}
	}
	if len(items) > 0 && !s.projects {
		taskIDs := make([]string, len(items))
		for i := range items {
			taskIDs[i] = items[i].ID
		}
		resultsByTask, err := loadTaskMappingResultsTx(ctx, tx, taskIDs)
		if err != nil {
			return nil, 0, err
		}
		for i := range items {
			if results := resultsByTask[items[i].ID]; len(results) > 0 {
				items[i].MappingResults = results
			}
		}
	}
	return items, total, nil
}

// RecoverInterrupted transitions all leftover pending/running tasks to failed with
// error_code = TASK_INTERRUPTED, deletes their task_executions rows to release active
// artifact references and sensitive snapshots, and invokes any optional recovery hooks
// within a single SQLite transaction.
func (s *Service) RecoverInterrupted(ctx context.Context, onRecoverTx ...RecoverFunc) (int, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if s == nil || s.db == nil {
		return 0, errors.New("task service db is not configured")
	}

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return 0, fmt.Errorf("begin recover interrupted tasks tx: %w", err)
	}
	defer func() {
		_ = tx.Rollback()
	}()

	rows, err := tx.QueryContext(ctx, `
		SELECT `+s.columns()+` FROM tasks
		WHERE status IN ('pending', 'running')
		ORDER BY created_at ASC, rowid ASC`,
	)
	if err != nil {
		return 0, fmt.Errorf("query interrupted tasks: %w", err)
	}

	interrupted := make([]Task, 0)
	for rows.Next() {
		item, err := scanTask(rows)
		if err != nil {
			_ = rows.Close()
			return 0, fmt.Errorf("scan interrupted task: %w", err)
		}
		interrupted = append(interrupted, item)
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return 0, fmt.Errorf("iterate interrupted tasks: %w", err)
	}
	if err := rows.Close(); err != nil {
		return 0, fmt.Errorf("close interrupted tasks rows: %w", err)
	}

	if len(interrupted) == 0 {
		return 0, nil
	}

	finishedAt := clock.FormatRFC3339(clock.Now())
	for i := range interrupted {
		id := interrupted[i].ID
		if _, err := tx.ExecContext(ctx, `
			UPDATE tasks
			SET status = ?,
				error_code = ?,
				error_message = ?,
				finished_at = ?
			WHERE id = ?`,
			StatusFailed,
			apperr.CodeTaskInterrupted,
			interruptedRecoveryMessage,
			finishedAt,
			id,
		); err != nil {
			return 0, fmt.Errorf("mark interrupted task %s failed: %w", id, err)
		}
		ts := finishedAt
		interrupted[i].Status = StatusFailed
		interrupted[i].ErrorCode = apperr.CodeTaskInterrupted
		interrupted[i].ErrorMessage = interruptedRecoveryMessage
		interrupted[i].FinishedAt = &ts
	}

	s.runnerMu.RLock()
	hooks := append([]RecoverFunc(nil), s.recoverHooks...)
	s.runnerMu.RUnlock()
	for _, cb := range append(onRecoverTx, hooks...) {
		if cb == nil {
			continue
		}
		if err := cb(ctx, tx, interrupted); err != nil {
			return 0, err
		}
	}

	for _, item := range interrupted {
		if s.projects {
			if err := finishProjectRefs(ctx, tx, item.ID); err != nil {
				return 0, err
			}
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM task_executions WHERE task_id = ?`, item.ID); err != nil {
			return 0, fmt.Errorf("delete interrupted task_execution %s: %w", item.ID, err)
		}
	}
	if err := tx.Commit(); err != nil {
		return 0, fmt.Errorf("commit recover interrupted tasks tx: %w", err)
	}

	s.logger.Info("recovered interrupted tasks", slog.Int("count", len(interrupted)))
	return len(interrupted), nil
}

// Retain the dependencies of an interrupted write independently of task
// lifetime. In particular a queued task that never ran creates no new hold.
func finishProjectRefs(ctx context.Context, tx *sql.Tx, id string) error {
	_, err := tx.ExecContext(ctx, `INSERT OR IGNORE INTO recovery_version_refs(workload_id,template_id,version)
 SELECT w.id,r.template_id,r.version FROM task_version_refs r JOIN tasks t ON t.id=r.task_id
 JOIN workloads w ON w.id=t.workload_id
 WHERE t.id=? AND (json_extract(w.runtime_json,'$.StepTask')=t.id OR json_extract(w.runtime_json,'$.Intent')=t.id OR json_extract(w.runtime_json,'$.PublishTask')=t.id
 OR (json_extract(w.runtime_json,'$.SyncTask')=t.id AND (json_extract(w.runtime_json,'$.Incomplete') OR json_extract(w.runtime_json,'$.Unverified'))))`, id)
	if err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, "DELETE FROM task_version_refs WHERE task_id=?", id)
	return err
}

type rowScanner interface {
	Scan(dest ...any) error
}

func (s *Service) columns() string {
	if s.projects {
		return taskSelectColumns + ",coalesce(template_name,''),coalesce(template_id,''),target_version,config_revision,coalesce(error_details,'')"
	}
	return taskSelectColumns + ",'','',NULL,NULL,''"
}

func scanTask(scanner rowScanner) (Task, error) {
	var (
		t          Task
		workloadID sql.NullString
		payloadStr string
		startedAt  sql.NullString
		finishedAt sql.NullString
	)
	var details string
	err := scanner.Scan(
		&t.ID,
		&t.ServerID,
		&workloadID,
		&t.Action,
		&t.Status,
		&payloadStr,
		&t.Output,
		&t.ErrorCode,
		&t.ErrorMessage,
		&t.SyncFailureStage,
		&startedAt,
		&finishedAt,
		&t.CreatedAt, &t.TemplateName, &t.TemplateID, &t.TargetVersion, &t.ConfigRevision, &details,
	)
	if details != "" {
		t.ErrorDetails = json.RawMessage(details)
	}
	if err != nil {
		return Task{}, err
	}

	if workloadID.Valid {
		wid := workloadID.String
		t.WorkloadID = &wid
	}
	if startedAt.Valid {
		ts := startedAt.String
		t.StartedAt = &ts
	}
	if finishedAt.Valid {
		ts := finishedAt.String
		t.FinishedAt = &ts
	}

	trimmed := strings.TrimSpace(payloadStr)
	if trimmed == "" {
		trimmed = "{}"
	}
	t.Payload = json.RawMessage(trimmed)
	return t, nil
}

func loadTaskMappingResultsTx(ctx context.Context, tx *sql.Tx, taskIDs []string) (map[string][]MappingResult, error) {
	out := make(map[string][]MappingResult, len(taskIDs))
	if len(taskIDs) == 0 {
		return out, nil
	}
	placeholders := strings.Repeat("?,", len(taskIDs))
	placeholders = placeholders[:len(placeholders)-1]
	args := make([]any, len(taskIDs))
	for i, id := range taskIDs {
		args[i] = id
	}
	rows, err := tx.QueryContext(ctx, `
		SELECT task_id, target_path, kind, raw_mapping, result, updated_at
		FROM task_mapping_results
		WHERE task_id IN (`+placeholders+`)
		ORDER BY task_id ASC, seq ASC, target_path ASC`,
		args...,
	)
	if err != nil {
		return nil, fmt.Errorf("query task mapping results: %w", err)
	}
	defer func() {
		_ = rows.Close()
	}()
	for rows.Next() {
		var (
			taskID string
			item   MappingResult
		)
		if err := rows.Scan(&taskID, &item.TargetPath, &item.Kind, &item.RawMapping, &item.Result, &item.UpdatedAt); err != nil {
			return nil, fmt.Errorf("scan task mapping result: %w", err)
		}
		out[taskID] = append(out[taskID], item)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate task mapping results: %w", err)
	}
	return out, nil
}

func loadCertificateSyncDetailsTx(ctx context.Context, tx *sql.Tx, taskIDs []string) (map[string]*CertificateSyncDetail, error) {
	out := make(map[string]*CertificateSyncDetail, len(taskIDs))
	if len(taskIDs) == 0 {
		return out, nil
	}
	placeholders := strings.Repeat("?,", len(taskIDs))
	placeholders = placeholders[:len(placeholders)-1]
	args := make([]any, len(taskIDs))
	for i, id := range taskIDs {
		args[i] = id
	}
	rows, err := tx.QueryContext(ctx, `
		SELECT task_id, target_id, certificate_id, certificate_name, server_id, server_name,
			directory, trigger, publication_id, version_id, before_version_id, verified_version_id,
			retry_of, stage, result, reason, notification_state
		FROM certificate_sync_tasks
		WHERE task_id IN (`+placeholders+`)`,
		args...,
	)
	if err != nil {
		return nil, fmt.Errorf("query certificate sync task details: %w", err)
	}
	defer func() {
		_ = rows.Close()
	}()
	for rows.Next() {
		var (
			taskID string
			d      CertificateSyncDetail
			reason string
		)
		if err := rows.Scan(
			&taskID, &d.TargetID, &d.CertificateID, &d.CertificateName, &d.ServerID, &d.ServerName,
			&d.Directory, &d.Trigger, &d.PublicationID, &d.VersionID, &d.BeforeVersionID, &d.VerifiedVersionID,
			&d.RetryOf, &d.Stage, &d.Result, &reason, &d.NotificationState,
		); err != nil {
			return nil, fmt.Errorf("scan certificate sync task detail: %w", err)
		}
		if reason != "" {
			r := reason
			d.Reason = &r
		}
		copyDetail := d
		out[taskID] = &copyDetail
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate certificate sync task details: %w", err)
	}
	return out, nil
}

func normalizeObjectJSON(raw json.RawMessage, field string) (json.RawMessage, error) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return json.RawMessage(`{}`), nil
	}
	if !json.Valid(trimmed) {
		return nil, validationError(field, "invalid_json", field+" must be valid JSON")
	}
	if trimmed[0] != '{' {
		return nil, validationError(field, "invalid_type", field+" must be a JSON object")
	}
	var compact bytes.Buffer
	if err := json.Compact(&compact, trimmed); err != nil {
		return nil, validationError(field, "invalid_json", field+" must be valid JSON")
	}
	return json.RawMessage(compact.Bytes()), nil
}

func normalizeRawJSON(raw json.RawMessage, field string) (json.RawMessage, error) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return json.RawMessage(`{}`), nil
	}
	if !json.Valid(trimmed) {
		return nil, validationError(field, "invalid_json", field+" must be valid JSON")
	}
	var compact bytes.Buffer
	if err := json.Compact(&compact, trimmed); err != nil {
		return nil, validationError(field, "invalid_json", field+" must be valid JSON")
	}
	return json.RawMessage(compact.Bytes()), nil
}

func validationError(field, reason, message string) *apperr.AppError {
	details := map[string]any{"reason": reason}
	if field != "" {
		details["field"] = field
	}
	return apperr.New(http.StatusBadRequest, apperr.CodeValidationError, message, details)
}

func taskNotFoundError(id string) *apperr.AppError {
	return apperr.New(
		http.StatusNotFound,
		apperr.CodeNotFound,
		"task not found",
		map[string]any{
			"resource": "task",
			"id":       id,
		},
	)
}

func workloadBusyError(workloadID, activeTaskID string) *apperr.AppError {
	details := map[string]any{
		"workload_id": workloadID,
	}
	if activeTaskID != "" {
		details["active_task_id"] = activeTaskID
	}
	return apperr.New(
		http.StatusConflict,
		apperr.CodeWorkloadBusy,
		"workload already has an active task in progress",
		details,
	)
}

func isUniqueConstraintError(err error) bool {
	if err == nil {
		return false
	}
	var sqliteErr *sqlite.Error
	if errors.As(err, &sqliteErr) && sqliteErr.Code() == sqliteConstraintUniqueCode {
		return true
	}
	return strings.Contains(strings.ToLower(err.Error()), "unique constraint failed")
}
