package apperr

// Standard API error codes defined in docs/spec/api-protocol-spec.md §3.3.
const (
	CodeCertificateInvalid        = "CERTIFICATE_INVALID"
	CodeCertificateUnavailable    = "CERTIFICATE_UNAVAILABLE"
	CodeCertificateProviderFailed = "CERTIFICATE_PROVIDER_FAILED"
	CodeCloudflareAPIFailed       = "CLOUDFLARE_API_FAILED"
	CodeRateLimited               = "RATE_LIMITED"

	CodeUpdateUnavailable      = "UPDATE_UNAVAILABLE"
	CodeUpdateCheckFailed      = "UPDATE_CHECK_FAILED"
	CodeValidationError        = "VALIDATION_ERROR"
	CodeUnauthorized           = "UNAUTHORIZED"
	CodeNotFound               = "NOT_FOUND"
	CodeConflict               = "CONFLICT"
	CodeServerHasWorkloads     = "SERVER_HAS_WORKLOADS"
	CodeArtifactInUse          = "ARTIFACT_IN_USE"
	CodeWorkloadBusy           = "WORKLOAD_BUSY"
	CodeWorkloadRemoteActive   = "WORKLOAD_REMOTE_ACTIVE"
	CodeSSHHostKeyMismatch     = "SSH_HOSTKEY_MISMATCH"
	CodePayloadTooLarge        = "PAYLOAD_TOO_LARGE"
	CodeRemotePermissionDenied = "REMOTE_PERMISSION_DENIED"
	CodeDockerUnavailable      = "DOCKER_UNAVAILABLE"
	CodeSSHAuthFailed          = "SSH_AUTH_FAILED"
	CodeSSHConnectFailed       = "SSH_CONNECT_FAILED"
	CodeSSHTimeout             = "SSH_TIMEOUT"
	CodeTaskInterrupted        = "TASK_INTERRUPTED"
	CodeInternalError          = "INTERNAL_ERROR"
)

// AppError represents a structured application error mapped to an HTTP JSON error envelope.
type AppError struct {
	Status  int    `json:"-"`
	Code    string `json:"code"`
	Message string `json:"message"`
	Details any    `json:"details,omitempty"`
}

// New constructs a new structured AppError.
func New(status int, code, message string, details any) *AppError {
	return &AppError{
		Status:  status,
		Code:    code,
		Message: message,
		Details: details,
	}
}

// Error implements the error interface.
func (e *AppError) Error() string {
	if e == nil {
		return ""
	}
	if e.Message == "" {
		return e.Code
	}
	if e.Code == "" {
		return e.Message
	}
	return e.Code + ": " + e.Message
}
