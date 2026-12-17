package task

import (
	"context"
	"database/sql"
	"encoding/json"
	"io"
)

// Task actions locked by docs/spec/data-model-spec.md §3.6.
const (
	ActionDeploy  = "deploy"
	ActionStart   = "start"
	ActionStop    = "stop"
	ActionRestart = "restart"
	ActionRemove  = "remove"
	ActionTrigger         = "trigger"
	ActionBackup          = "backup"
	ActionCertificateSync = "certificate_sync"
)

// Task lifecycle statuses locked by docs/spec/data-model-spec.md §4.3.
const (
	StatusPending   = "pending"
	StatusRunning   = "running"
	StatusSucceeded = "succeeded"
	StatusFailed    = "failed"
)

// Sync failure stages and per-target execution results locked by docs/spec/data-model-spec.md §4.4.
const (
	SyncFailureStagePrepare        = "prepare"
	SyncFailureStageSync           = "sync"
	SyncFailureStageDeployWorkload = "deploy_workload"

	MappingResultConfirmed  = "confirmed"
	MappingResultUnknown    = "unknown"
	MappingResultNotStarted = "not_started"
)

// MappingResult reports the per-target execution result of a deploy task with data_mappings.
type MappingResult struct {
	TargetPath string `json:"target_path"`
	Kind       string `json:"kind"`
	RawMapping string `json:"raw_mapping"`
	Result     string `json:"result"`
	UpdatedAt  string `json:"updated_at"`
}

// Pagination bounds for task listing.
const (
	DefaultListLimit = 50
	MinListLimit     = 1
	MaxListLimit     = 200
)

// RedactedPlaceholder replaces sensitive values in task output and error messages.
const RedactedPlaceholder = "[REDACTED]"

// IsValidAction reports whether action is a valid task action enum value.
func IsValidAction(action string) bool {
	switch action {
	case ActionDeploy, ActionStart, ActionStop, ActionRestart, ActionRemove, ActionTrigger, ActionBackup, ActionCertificateSync:
		return true
	default:
		return false
	}
}

// CertificateSyncDetail is the sanitized M9 task metadata attached to tasks with
// action="certificate_sync". It never contains private keys, internal checklists,
// or raw SSH output.
type CertificateSyncDetail struct {
	TargetID          string  `json:"target_id"`
	CertificateID     string  `json:"certificate_id"`
	CertificateName   string  `json:"certificate_name"`
	ServerID          string  `json:"server_id"`
	ServerName        string  `json:"server_name"`
	Directory         string  `json:"directory"`
	Trigger           string  `json:"trigger"`
	PublicationID     string  `json:"publication_id,omitempty"`
	VersionID         *string `json:"version_id"`
	BeforeVersionID   *string `json:"before_version_id"`
	VerifiedVersionID *string `json:"verified_version_id"`
	RetryOf           *string `json:"retry_of"`
	Stage             string  `json:"stage"`
	Result            string  `json:"result"`
	Reason            *string `json:"reason"`
	NotificationState string  `json:"notification_state"`
}

// IsValidStatus reports whether status is a valid task status enum value.
func IsValidStatus(status string) bool {
	switch status {
	case StatusPending, StatusRunning, StatusSucceeded, StatusFailed:
		return true
	default:
		return false
	}
}

// Task is the public API DTO and persisted view of an asynchronous task.
// Payload contains only public metadata (such as workload_slug, workload_name,
// config_revision, artifact_id, purge_volumes) and must never hold sensitive
// environment values or SSH credentials.
type Task struct {
	BackupBatchID    string          `json:"backup_batch_id,omitempty"`
	BackupItemID     string          `json:"backup_item_id,omitempty"`
	TemplateID       string          `json:"template_id,omitempty"`
	TemplateName     string          `json:"template_name,omitempty"`
	TargetVersion    *int64          `json:"target_version,omitempty"`
	ConfigRevision   *int            `json:"config_revision,omitempty"`
	ErrorDetails     json.RawMessage `json:"error_details,omitempty"`
	TaskID           string          `json:"task_id,omitempty"` // Acceptance response alias for polling.
	ID               string          `json:"id"`
	ServerID         string          `json:"server_id"`
	WorkloadID       *string         `json:"workload_id"`
	Action           string          `json:"action"`
	Status           string          `json:"status"`
	Payload          json.RawMessage `json:"payload"`
	Output           string          `json:"output"`
	ErrorCode        string          `json:"error_code"`
	ErrorMessage     string          `json:"error_message"`
	SyncFailureStage string                 `json:"sync_failure_stage,omitempty"`
	MappingResults   []MappingResult        `json:"mapping_results,omitempty"`
	CertificateSync  *CertificateSyncDetail `json:"certificate_sync,omitempty"`
	StartedAt        *string                `json:"started_at"`
	FinishedAt       *string         `json:"finished_at"`
	CreatedAt        string          `json:"created_at"`
}

// MarshalJSON preserves the original payload alias alongside the protocol spelling.
func (t Task) MarshalJSON() ([]byte, error) {
	if t.Action == ActionBackup {
		var ids struct {
			Batch string `json:"backup_batch_id"`
			Item  string `json:"backup_item_id"`
		}
		if json.Unmarshal(t.Payload, &ids) == nil {
			t.BackupBatchID, t.BackupItemID = ids.Batch, ids.Item
		}
	}
	type legacy Task
	return json.Marshal(struct {
		legacy
		PayloadJSON json.RawMessage `json:"payload_json"`
	}{legacy(t), t.Payload})
}

// ListFilter narrows and paginates task listing queries.
type ListFilter struct {
	ServerID   string
	WorkloadID string
	Status     string
	Limit      int
	Offset     int
}

// PreparedExecution holds the fixed public and internal execution snapshot produced
// within EnqueueRequest.PrepareTx inside the single task admission transaction.
type PreparedExecution struct {
	ServerID   string
	WorkloadID string
	Payload    json.RawMessage
	InputJSON  json.RawMessage
	ArtifactID string
}

// EnqueueRequest describes a new asynchronous task submission.
// When PrepareTx is provided, it runs inside the single SQLite admission transaction
// (callers must execute all DB queries through the provided tx, not *sql.DB, because
// SQLite uses a single serialized write connection).
type EnqueueRequest struct {
	// Only a directed reconciliation of this exact attempt may reuse its claim.
	ResumeAttemptID string
	// BindTx persists M6 version dependencies with the generated task id.
	BindTx     func(context.Context, *sql.Tx, string) error
	ServerID   string
	WorkloadID string
	Action     string
	Payload    json.RawMessage
	InputJSON  json.RawMessage
	ArtifactID string
	PrepareTx  func(ctx context.Context, tx *sql.Tx) (PreparedExecution, error)
}

// OnCompleteFunc executes inside the single task completion transaction alongside
// deleting task_executions and persisting the task's terminal status.
// Completion may retry after rollback. Confine side effects to the provided tx
// and perform remote operations in Runner.Run.
type OnCompleteFunc func(ctx context.Context, tx *sql.Tx) error

// ExecutionResult captures optional transactional follow-up work executed atomically
// when the task reaches a terminal state (succeeded or failed).
type ExecutionResult struct {
	// SyncFailureStage records the failing stage ("prepare" | "sync" | "deploy_workload")
	// when a deploy task with data_mappings fails. Empty when succeeded or without mappings.
	SyncFailureStage string
	// FallbackSyncFailureStage is used when OnCompleteTx fails and falls back to StatusFailed.
	FallbackSyncFailureStage string
	OnCompleteTx             OnCompleteFunc
	// OnCompletionFailureTx is an optional alternative when OnCompleteTx fails
	// or the succeeded transaction cannot be persisted. It runs only after
	// rollback and commits atomically with failed status and execution cleanup.
	// Like OnCompleteTx it may be retried; it must use only the supplied tx.
	OnCompletionFailureTx OnCompleteFunc
	// FinalizeExternal is a one-shot operation outside SQLite. On failure it
	// compensates before the running claim is released; on committed success it
	// may only discard private recovery material, never change published state.
	FinalizeExternal func(ctx context.Context, committed bool) error
}

// Execution carries the fixed task snapshot and streaming redacted output sink
// passed to Runner.Run.
type Execution struct {
	Task       Task
	WorkloadID string
	ArtifactID string
	InputJSON  json.RawMessage
	Output     io.Writer

	addSecrets func(secrets ...string) error
}

// AddSecrets registers all sensitive values in one call before the first output byte.
// Streaming snapshots may already be public after Write. A late or repeated call
// fails the execution and disables further output, even if the runner ignores the error.
func (e *Execution) AddSecrets(secrets ...string) error {
	if e == nil || e.addSecrets == nil {
		return errSecretRegistration
	}
	return e.addSecrets(secrets...)
}

// Runner executes a claimed asynchronous task.
type Runner interface {
	Run(ctx context.Context, exec *Execution) (ExecutionResult, error)
}

// RunnerFunc adapts a plain function to Runner.
type RunnerFunc func(ctx context.Context, exec *Execution) (ExecutionResult, error)

// Run implements Runner.
func (f RunnerFunc) Run(ctx context.Context, exec *Execution) (ExecutionResult, error) {
	return f(ctx, exec)
}

// RecoverFunc executes inside the single RecoverInterrupted transaction after
// leftover pending/running tasks have been marked TASK_INTERRUPTED, while their
// execution snapshots are still readable. Callers must use the provided tx.
type RecoverFunc func(ctx context.Context, tx *sql.Tx, interrupted []Task) error
