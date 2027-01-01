package server

import (
	"errors"
	"net/http"
	"path"
	"regexp"
	"strings"
	"unicode"

	"github.com/kongshan4219/stackpier/internal/apperr"
	"github.com/kongshan4219/stackpier/internal/remote"
)

var managedRootAllowedPattern = regexp.MustCompile(`^[A-Za-z0-9/_.-]+$`)

var forbiddenSystemRoots = map[string]struct{}{
	"/":      {},
	"/bin":   {},
	"/boot":  {},
	"/dev":   {},
	"/etc":   {},
	"/lib":   {},
	"/lib64": {},
	"/proc":  {},
	"/root":  {},
	"/run":   {},
	"/sbin":  {},
	"/sys":   {},
	"/usr":   {},
	"/var":   {},
}

var forbiddenSystemPrefixes = []string{
	"/dev/",
	"/etc/",
	"/proc/",
	"/sys/",
}

// ValidateManagedRoot validates and normalizes a server managed_root path per
// docs/spec/remote-runtime-spec.md §2.1 (SEC-02).
func ValidateManagedRoot(raw string) (string, error) {
	if raw == "" {
		return "", validationError("managed_root", "must_not_be_empty", "managed_root must not be empty")
	}
	if !strings.HasPrefix(raw, "/") {
		return "", validationError("managed_root", "must_be_absolute", "managed_root must be an absolute path starting with '/'")
	}
	if !managedRootAllowedPattern.MatchString(raw) {
		return "", validationError("managed_root", "invalid_characters", "managed_root contains disallowed characters or whitespace")
	}

	for _, seg := range strings.Split(raw, "/") {
		if seg == ".." || seg == "." {
			return "", validationError("managed_root", "path_traversal", "managed_root must not contain '.' or '..' path segments")
		}
	}

	trimmed := strings.TrimRight(raw, "/")
	if trimmed == "" {
		return "", validationError("managed_root", "forbidden_root", "managed_root must not be '/'")
	}

	cleaned := path.Clean(trimmed)
	if cleaned == "/" || !strings.HasPrefix(cleaned, "/") {
		return "", validationError("managed_root", "forbidden_root", "managed_root must not be '/'")
	}
	if _, forbidden := forbiddenSystemRoots[cleaned]; forbidden {
		return "", validationError("managed_root", "forbidden_system_root", "managed_root must not be a system core root directory")
	}
	for _, prefix := range forbiddenSystemPrefixes {
		if strings.HasPrefix(cleaned, prefix) {
			return "", validationError("managed_root", "forbidden_system_root", "managed_root must not reside under a protected system directory")
		}
	}

	return cleaned, nil
}

// ValidateBackupCacheRoot validates an optional target-host persistent backup
// cache root directory. Empty string disables persistent cache on this host.
func ValidateBackupCacheRoot(raw, managedRoot string) (string, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return "", nil
	}
	cleaned, err := ValidateManagedRoot(trimmed)
	if err != nil {
		var app *apperr.AppError
		if errors.As(err, &app) {
			details, _ := app.Details.(map[string]any)
			reason, _ := details["reason"].(string)
			return "", validationError("backup_cache_root", reason, strings.ReplaceAll(app.Message, "managed_root", "backup_cache_root"))
		}
		return "", validationError("backup_cache_root", "invalid_path", "backup_cache_root is invalid")
	}
	mr := path.Clean(strings.TrimRight(managedRoot, "/"))
	if cleaned == mr || strings.HasPrefix(cleaned, mr+"/") || strings.HasPrefix(mr, cleaned+"/") {
		return "", validationError("backup_cache_root", "path_overlap", "backup_cache_root must not overlap with managed_root")
	}
	return cleaned, nil
}

func validateName(raw string) (string, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return "", validationError("name", "required", "name must not be empty")
	}
	return trimmed, nil
}

func validateHost(raw string) (string, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return "", validationError("host", "required", "host must not be empty")
	}
	if containsWhitespace(trimmed) {
		return "", validationError("host", "invalid_characters", "host must not contain whitespace")
	}
	return trimmed, nil
}

func validatePort(port int) error {
	if port < MinPort || port > MaxPort {
		return validationError("port", "out_of_range", "port must be between 1 and 65535")
	}
	return nil
}

func validateUsername(raw string) (string, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return "", validationError("username", "required", "username must not be empty")
	}
	if trimmed != "root" {
		return "", validationError("username", "root_required", "SSH username must be root")
	}
	return trimmed, nil
}

func validateAuthType(authType string) error {
	if authType != remote.AuthTypePassword && authType != remote.AuthTypePrivateKey {
		return validationError("auth_type", "invalid_value", "auth_type must be 'password' or 'private_key'")
	}
	return nil
}

func validateSSHSecret(authType, secret string) error {
	if authType == remote.AuthTypePrivateKey {
		if strings.TrimSpace(secret) == "" {
			return validationError("ssh_secret", "required", "ssh_secret must not be empty")
		}
		return nil
	}
	if secret == "" {
		return validationError("ssh_secret", "required", "ssh_secret must not be empty")
	}
	return nil
}

func validateMonitorIntervalSec(interval int) error {
	if interval < MinMonitorIntervalSec {
		return validationError("monitor_interval_sec", "out_of_range", "monitor_interval_sec must be at least 5")
	}
	return nil
}

func containsWhitespace(s string) bool {
	for _, r := range s {
		if unicode.IsSpace(r) {
			return true
		}
	}
	return false
}

func validationError(field, reason, message string) *apperr.AppError {
	return apperr.New(
		http.StatusBadRequest,
		apperr.CodeValidationError,
		message,
		map[string]any{
			"field":  field,
			"reason": reason,
		},
	)
}
