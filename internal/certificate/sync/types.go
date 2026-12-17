// Package certsync owns M9 server certificate synchronization: relationships,
// preview/confirmation, idempotent admission, task dispatch, controlled SSH
// delivery/reconciliation, and failure notifications.
package certsync

import (
	"context"
	"encoding/json"
	"time"

	"github.com/kongshan4219/stackpier/internal/apperr"
)

const (
	StateNeedsReview = "needs_review"
	StateSyncing     = "syncing"
	StateWaiting     = "waiting"
	StateFailed      = "failed"
	StateSynced      = "synced"
	StatePending     = "pending"

	TriggerPublish   = "publish"
	TriggerManual    = "manual"
	TriggerRetry     = "retry"
	TriggerReconcile = "reconcile"

	StagePreflight = "preflight"
	StageTransfer  = "transfer"
	StageVerify    = "verify"
	StageSwitch    = "switch"
	StageReadback  = "readback"
	StageRollback  = "rollback"
	StageReconcile = "reconcile"

	ResultSynced      = "synced"
	ResultUnchanged   = "unchanged"
	ResultFailed      = "failed"
	ResultRolledBack  = "rolled_back"
	ResultNeedsReview = "needs_review"
	ResultSuperseded  = "superseded"

	ReasonAuthorizationFrozen = "authorization_frozen"
	ReasonServerOffline       = "server_offline"
	ReasonIdentityChanged     = "identity_changed"
	ReasonPermissionDenied    = "permission_denied"
	ReasonPathConflict        = "path_conflict"
	ReasonSourceInvalid       = "source_invalid"
	ReasonTransferFailed      = "transfer_failed"
	ReasonVerificationFailed  = "verification_failed"
	ReasonSwitchFailed        = "switch_failed"
	ReasonRollbackFailed      = "rollback_failed"
	ReasonOutcomeUnknown      = "outcome_unknown"
)

type Options struct {
	Now        func() time.Time
	WebhookIDs []string
	Send       func(context.Context, string, string) string
	Enter      func() (func(), bool)
	SyncTimeout time.Duration
	// RemoteHook is an optional test seam allowing deterministic remote
	// transport substitution without bypassing service orchestration.
	RemoteHook RemoteDriver
}

type Reply struct {
	Status int
	Data   json.RawMessage
}

type IdentitySnapshot struct {
	ServerID           string `json:"server_id"`
	Host               string `json:"host"`
	Port               int    `json:"port"`
	Username           string `json:"username"`
	HostKeyFingerprint string `json:"host_key_fingerprint"`
	UseSudo            bool   `json:"use_sudo"`
	ManagedRoot        string `json:"managed_root"`
	DirectoryName      string `json:"directory_name"`
	Directory          string `json:"directory"`
}

type Target struct {
	ID                string     `json:"id"`
	Revision          int        `json:"revision"`
	CertificateID     string     `json:"certificate_id"`
	CertificateName   string     `json:"certificate_name"`
	ServerID          string     `json:"server_id"`
	ServerName        string     `json:"server_name"`
	Directory         string     `json:"directory"`
	AutoSync          bool       `json:"auto_sync"`
	CurrentVersionID  *string    `json:"current_version_id"`
	NotAfter          *time.Time `json:"not_after"`
	VerifiedVersionID *string    `json:"verified_version_id"`
	VerifiedAt        *time.Time `json:"verified_at"`
	State             string     `json:"state"`
	LastTaskID        *string    `json:"last_task_id"`
	LastAttemptAt     *time.Time `json:"last_attempt_at"`
	Reason            *string    `json:"reason"`
}

type PreviewTarget struct {
	TargetID           string `json:"target_id,omitempty"`
	ServerID           string `json:"server_id"`
	ServerName         string `json:"server_name"`
	HostKeyFingerprint string `json:"host_key_fingerprint"`
	Directory          string `json:"directory"`
	AutoSync           bool   `json:"auto_sync"`
	Reason             string `json:"reason,omitempty"`
}

type PreviewScope struct {
	CertificateID string          `json:"certificate_id"`
	VersionID     *string         `json:"version_id"`
	Targets       []PreviewTarget `json:"targets"`
}

type Preview struct {
	Scope        PreviewScope `json:"scope"`
	Warnings     []string     `json:"warnings"`
	Blockers     []string     `json:"blockers"`
	ExpiresAt    time.Time    `json:"expires_at"`
	ConfirmToken string       `json:"confirm_token,omitempty"`
}

type BatchItem struct {
	ServerID string `json:"server_id"`
	TargetID string `json:"target_id"`
	TaskID   string `json:"task_id,omitempty"`
	Reason   string `json:"reason,omitempty"`
}

type AddResult struct {
	Targets []Target    `json:"targets"`
	Items   []BatchItem `json:"items"`
}

type SyncAllResult struct {
	Items []BatchItem `json:"items"`
}

type TaskReceipt struct {
	TaskID string `json:"task_id"`
}

type RequestReceipt struct {
	Status int             `json:"status"`
	Data   json.RawMessage `json:"data,omitempty"`
}

type AddInput struct {
	Revision     int      `json:"revision"`
	ServerIDs    []string `json:"server_ids"`
	AutoSync     *bool    `json:"auto_sync"`
	SyncNow      *bool    `json:"sync_now"`
	ConfirmToken string   `json:"confirm_token,omitempty"`
}

type PatchInput struct {
	Revision     int    `json:"revision"`
	AutoSync     *bool  `json:"auto_sync"`
	ConfirmToken string `json:"confirm_token,omitempty"`
}

type SyncInput struct {
	Revision  int    `json:"revision"`
	VersionID string `json:"version_id"`
	RetryOf   string `json:"retry_of,omitempty"`
}

type SyncAllInput struct {
	Revision     int    `json:"revision"`
	VersionID    string `json:"version_id"`
	ConfirmToken string `json:"confirm_token,omitempty"`
}

type ReconcileInput struct {
	Revision int `json:"revision"`
}

type TaskEvidence struct {
	TargetRevision     int               `json:"target_revision"`
	Identity           IdentitySnapshot  `json:"identity"`
	DirectoryIdentity  string            `json:"directory_identity,omitempty"`
	ExpectedHashes     map[string]string `json:"expected_hashes,omitempty"`
	PreviousHashes     map[string]string `json:"previous_hashes,omitempty"`
	PreviousDeliveryID string            `json:"previous_delivery_id,omitempty"`
	DeliveryID         string            `json:"delivery_id,omitempty"`
	ReconcileTaskID    string            `json:"reconcile_task_id,omitempty"`
	ReconcileOpID      string            `json:"reconcile_operation_id,omitempty"`
}

func invalid(field string) error {
	return apperr.New(400, apperr.CodeValidationError, "请检查输入字段", map[string]any{"field": field})
}

func conflict(reason string) error {
	return apperr.New(409, apperr.CodeConflict, "操作范围或状态已变化，请重新核对", map[string]any{"reason": reason})
}

func conflictDetails(reason, message string, extra map[string]any) error {
	d := map[string]any{"reason": reason}
	for k, v := range extra {
		d[k] = v
	}
	if message == "" {
		message = "操作范围或状态已变化，请重新核对"
	}
	return apperr.New(409, apperr.CodeConflict, message, d)
}

func busy(activeTaskID string) error {
	d := map[string]any{"reason": "busy"}
	if activeTaskID != "" {
		d["active_task_id"] = activeTaskID
	}
	return apperr.New(409, apperr.CodeConflict, "该同步关系已有进行中的任务", d)
}

func missing(kind, id string) error {
	return apperr.New(404, apperr.CodeNotFound, "资源不存在", map[string]any{"resource": kind, "id": id})
}

func unavailable(reason string) error {
	return apperr.New(503, apperr.CodeCertificateUnavailable, "证书同步服务暂不可用", map[string]any{"reason": reason})
}
