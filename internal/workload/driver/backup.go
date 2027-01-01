package driver

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"path"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/kongshan4219/stackpier/internal/remote"
)

const (
	backupScriptFilename = "backup.sh"
	backupDirName        = "backup"
)

var (
	reBackupRunAs   = regexp.MustCompile(`^[a-z_][a-z0-9_-]{0,31}$`)
	reBackupEnvName = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)
	reBackupUUID    = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)

	forbiddenBackupEnvPrefixes = []string{
		"STACKPIER_",
		"LD_",
		"DOCKER_",
		"COMPOSE_",
		"PYTHON",
		"PERL",
		"RUBY",
	}
	forbiddenBackupEnvNames = []string{
		"PATH",
		"HOME",
		"USER",
		"LOGNAME",
		"ENV",
		"BASH_ENV",
		"SHELL",
		"IFS",
		"CDPATH",
		"TMPDIR",
		"GCONV_PATH",
		"SHELLOPTS",
		"PS4",
		"NODE_OPTIONS",
	}

	allowedBackupFailReasons = []string{
		"export_failed",
		"empty_backup",
		"unsafe_entry",
		"entry_limit",
		"size_limit",
		"timeout",
		"insufficient_space",
		"method_changed",
		"release_changed",
		"unsafe_script",
		"source_changed",
		"missing_output",
	}

	errInvalidBackupRequest = errors.New("invalid backup request")
	errInvalidBackupArchive = errors.New("backup archive verification failed")
)

func isForbiddenBackupEnvName(key string) bool {
	upper := strings.ToUpper(key)
	for _, prefix := range forbiddenBackupEnvPrefixes {
		if strings.HasPrefix(upper, prefix) {
			return true
		}
	}
	return slices.Contains(forbiddenBackupEnvNames, upper)
}

func isBackupHexDigest(value string) bool {
	if len(value) != 64 || strings.ToLower(value) != value {
		return false
	}
	_, err := hex.DecodeString(value)
	return err == nil
}

// BackupSystemdUnitName returns the transient system-level unit name used for
// a single backup export attempt.
func BackupSystemdUnitName(attemptID string) string {
	return "stackpier-bk-" + attemptID + ".service"
}

// BackupExportRequest describes step 1 (Export & Seal) of the pure-Go backup
// protocol executed via SSH + system-level systemd-run.
type BackupExportRequest struct {
	AttemptID       string
	RequestID       string
	Identity        ProjectIdentity
	ApprovalDigest  string
	ReleaseTask     string
	Release         *Release
	EnvSHA          string
	Version         int64
	Revision        int
	BackupScriptSHA string
	RunAs           string
	RequiresRunning bool
	ContainerAccess bool
	ComposeProject  string
	Env             map[string]string
	TimeoutSec        int
	MaxBytes          int64
	MaxEntries        int
	CacheEnabled      bool
	CacheRoot         string
	WorkloadID        string
	Compression       string
	LocalStream       bool
	ArchiveTimeoutSec int
	StreamV4          bool
}

// BackupStatusRequest queries step 2 status without ever carrying environment
// variables or re-running the export script.
type BackupStatusRequest struct {
	AttemptID      string
	RequestID      string
	Identity       ProjectIdentity
	ApprovalDigest string
	ReleaseTask    string
	Version        int64
	Revision       int
	RunAs          string
	MaxBytes       int64
	CacheRoot      string
	WorkloadID     string
}

// BackupFetchRequest streams a sealed archive back to the control plane.
type BackupFetchRequest struct {
	AttemptID      string
	RequestID      string
	Identity       ProjectIdentity
	ApprovalDigest string
	ReleaseTask    string
	Version        int64
	Revision       int
	RunAs          string
	ArchiveSHA     string
	ArchiveSize    int64
	MaxBytes       int64
	CacheRoot      string
	WorkloadID     string
}

// BackupAckRequest performs idempotent step 3 cleanup of the transient unit,
// 0600 EnvironmentFile, and per-attempt staging directory.
type BackupAckRequest struct {
	AttemptID      string
	RequestID      string
	Identity       ProjectIdentity
	ApprovalDigest string
	ReleaseTask    string
	Version        int64
	Revision       int
	BackupID       string
	CacheRoot      string
	WorkloadID     string
}

// BackupStatusResult reports the converged state of a backup attempt.
type BackupStatusResult struct {
	Status           string `json:"status"` // not_started | running | sealed | failed | unknown
	Protocol         string `json:"protocol,omitempty"`
	SourceKind       string `json:"source_kind,omitempty"`
	SourceDir        string `json:"source_dir,omitempty"`
	ManifestSHA      string `json:"manifest_sha256,omitempty"`
	ManifestSize     int64  `json:"manifest_size,omitempty"`
	Reason           string `json:"reason,omitempty"`
	SystemdUnit      string `json:"systemd_unit,omitempty"`
	ArchiveSHA       string `json:"archive_sha256,omitempty"`
	ArchiveSize      int64  `json:"archive_size,omitempty"`
	UncompressedSize int64  `json:"uncompressed_size,omitempty"`
	EntryCount       int    `json:"entry_count,omitempty"`
	ProgressPhase    string `json:"progress_phase,omitempty"`
	ProgressBytes    *int64 `json:"progress_bytes,omitempty"`
}

type backupIntent struct {
	AttemptID      string          `json:"attempt_id"`
	RequestID      string          `json:"request_id"`
	Identity       ProjectIdentity `json:"identity"`
	ApprovalDigest string          `json:"approval_digest"`
	ReleaseTask    string          `json:"release_task"`
	Version        int64           `json:"version"`
	Revision       int             `json:"revision"`
	RunAs          string          `json:"run_as"`
	SystemdUnit    string          `json:"systemd_unit"`
	MaxBytes       int64           `json:"max_bytes"`
	MaxEntries     int             `json:"max_entries"`
}

type backupReceipt struct {
	Status           string `json:"status"`
	Protocol         string `json:"protocol,omitempty"`
	SourceKind       string `json:"source_kind,omitempty"`
	SourceDir        string `json:"source_dir,omitempty"`
	ManifestSHA256   string `json:"manifest_sha256,omitempty"`
	ManifestSize     int64  `json:"manifest_size,omitempty"`
	Reason           string `json:"reason,omitempty"`
	ArchiveSHA256    string `json:"archive_sha256,omitempty"`
	ArchiveSize      int64  `json:"archive_size,omitempty"`
	UncompressedSize int64  `json:"uncompressed_size,omitempty"`
	EntryCount       int    `json:"entry_count,omitempty"`
}

func validateBackupBase(ref WorkloadRef, attemptID, requestID string, id ProjectIdentity, approvalDigest, releaseTask string, version int64, revision int) (string, error) {
	ns, err := ValidateNamespace(ref.ManagedRoot, ref.Slug, "", ref.WorkloadDir)
	if err != nil {
		return "", err
	}
	if ref.Target.HostKeyFingerprint == "" ||
		id.Server == "" || id.Server != ref.Target.ServerID ||
		id.Slug != ref.Slug || id.ID == "" ||
		(id.Template == "") == (id.TemplateID == "") ||
		!reBackupUUID.MatchString(attemptID) ||
		strings.TrimSpace(requestID) == "" ||
		strings.TrimSpace(releaseTask) == "" ||
		version <= 0 || revision <= 0 ||
		!isBackupHexDigest(approvalDigest) {
		return "", errInvalidBackupRequest
	}
	return ns.WorkloadDir, nil
}

// Validate checks every security and identity invariant before persisting
// dispatch state or executing remote commands.
func (r BackupExportRequest) Validate(ref WorkloadRef) error {
	if _, err := validateBackupBase(ref, r.AttemptID, r.RequestID, r.Identity, r.ApprovalDigest, r.ReleaseTask, r.Version, r.Revision); err != nil {
		return err
	}
	if r.Release == nil || r.Release.Task != r.ReleaseTask || r.Release.ID != r.Identity.ID || r.Release.Version != r.Version || r.Release.Revision != r.Revision {
		return errInvalidBackupRequest
	}
	if !isBackupHexDigest(r.EnvSHA) || !isBackupHexDigest(r.BackupScriptSHA) {
		return errInvalidBackupRequest
	}
	if !reBackupRunAs.MatchString(r.RunAs) {
		return errInvalidBackupRequest
	}
	if r.TimeoutSec <= 0 || r.MaxBytes <= 0 || r.MaxEntries <= 0 {
		return errInvalidBackupRequest
	}
	if r.ContainerAccess && r.Identity.Type != "docker_compose" {
		return errInvalidBackupRequest
	}
	if r.ComposeProject != "" {
		if r.Identity.Type != "docker_compose" || !r.ContainerAccess || r.ComposeProject != ManagedComposeProjectName(r.Identity.Slug) {
			return errInvalidBackupRequest
		}
	}
	for k, v := range r.Env {
		if !reBackupEnvName.MatchString(k) || isForbiddenBackupEnvName(k) || strings.ContainsAny(v, "\x00\r\n") {
			return errInvalidBackupRequest
		}
	}
	return nil
}

func (r BackupStatusRequest) validate(ref WorkloadRef) (string, error) {
	root, err := validateBackupBase(ref, r.AttemptID, r.RequestID, r.Identity, r.ApprovalDigest, r.ReleaseTask, r.Version, r.Revision)
	if err != nil {
		return "", err
	}
	if !reBackupRunAs.MatchString(r.RunAs) {
		return "", errInvalidBackupRequest
	}
	return root, nil
}

func (r BackupFetchRequest) validate(ref WorkloadRef) (string, error) {
	root, err := validateBackupBase(ref, r.AttemptID, r.RequestID, r.Identity, r.ApprovalDigest, r.ReleaseTask, r.Version, r.Revision)
	if err != nil {
		return "", err
	}
	if !reBackupRunAs.MatchString(r.RunAs) || !isBackupHexDigest(r.ArchiveSHA) || r.ArchiveSize < 0 {
		return "", errInvalidBackupRequest
	}
	if r.MaxBytes > 0 && r.ArchiveSize > r.MaxBytes {
		return "", errInvalidBackupArchive
	}
	return root, nil
}

func (r BackupAckRequest) validate(ref WorkloadRef) (string, error) {
	return validateBackupBase(ref, r.AttemptID, r.RequestID, r.Identity, r.ApprovalDigest, r.ReleaseTask, r.Version, r.Revision)
}

func (d *SystemdDriver) newBackupRunner(ref WorkloadRef) (*systemdProjectRunner, error) {
	if err := remote.RequireRootSSH(ref.Target); err != nil {
		return nil, err
	}
	if d == nil || d.exec == nil {
		return nil, errors.New("remote command channel unavailable")
	}
	return &systemdProjectRunner{
		d:      &d.remoteDriver,
		target: ref.Target,
	}, nil
}

func backupAttemptPaths(root, attemptID string) (backupBase, attemptDir, intentPath, envPath, runnerPath, workDir, exportDir, archivePath, receiptPath string) {
	backupBase = path.Join(root, backupDirName)
	attemptDir = path.Join(backupBase, attemptID)
	intentPath = path.Join(attemptDir, "intent.json")
	envPath = path.Join(attemptDir, "env.file")
	runnerPath = path.Join(attemptDir, "runner.sh")
	workDir = path.Join(attemptDir, "work")
	exportDir = path.Join(workDir, "export")
	archivePath = path.Join(workDir, "archive.tar.gz")
	receiptPath = path.Join(workDir, "receipt.json")
	return
}

func renderSystemdEnvFile(projectDir, exportDir, composeProject string, extra map[string]string, cacheDirs ...string) ([]byte, error) {
	var buf bytes.Buffer
	writeKV := func(k, v string) error {
		if !reBackupEnvName.MatchString(k) || strings.ContainsAny(v, "\x00\r\n") {
			return errInvalidBackupRequest
		}
		escaped := strings.ReplaceAll(v, `\`, `\\`)
		escaped = strings.ReplaceAll(escaped, `"`, `\"`)
		fmt.Fprintf(&buf, "%s=\"%s\"\n", k, escaped)
		return nil
	}
	if err := writeKV("STACKPIER_PROJECT_DIR", projectDir); err != nil {
		return nil, err
	}
	if err := writeKV("STACKPIER_BACKUP_DIR", exportDir); err != nil {
		return nil, err
	}
	if len(cacheDirs) > 0 && cacheDirs[0] != "" {
		if err := writeKV("STACKPIER_BACKUP_CACHE_DIR", cacheDirs[0]); err != nil {
			return nil, err
		}
	}
	if composeProject != "" {
		if err := writeKV("STACKPIER_COMPOSE_PROJECT", composeProject); err != nil {
			return nil, err
		}
	}
	keys := make([]string, 0, len(extra))
	for k := range extra {
		if isForbiddenBackupEnvName(k) {
			return nil, errInvalidBackupRequest
		}
		keys = append(keys, k)
	}
	slices.Sort(keys)
	for _, k := range keys {
		if err := writeKV(k, extra[k]); err != nil {
			return nil, err
		}
	}
	return buf.Bytes(), nil
}

func buildBackupRunnerScript(projectDir, workDir, exportDir, archivePath, receiptPath string, maxBytes int64, maxEntries int, cacheDirs ...string) string {
	cacheDataDir := ""
	cacheLockFile := ""
	if len(cacheDirs) > 0 {
		cacheDataDir = cacheDirs[0]
	}
	if len(cacheDirs) > 1 {
		cacheLockFile = cacheDirs[1]
	}
	return fmt.Sprintf(`#!/bin/sh
set -u
export LC_ALL=C

PROJECT_DIR=%s
WORK_DIR=%s
EXPORT_DIR=%s
CACHE_DATA_DIR=%s
CACHE_LOCK_FILE=%s
ARCHIVE_PATH=%s
RECEIPT_PATH=%s
SCRIPT_PATH="$PROJECT_DIR/%s"
MAX_BYTES=%d
MAX_ENTRIES=%d
SRC_DIR="$EXPORT_DIR"
USING_CACHE=0

release_cache_lock() {
  if [ -n "$CACHE_LOCK_FILE" ] && [ "$USING_CACHE" -eq 1 ]; then
    rm -f -- "$CACHE_LOCK_FILE"
  fi
}

# Observation is optional, never used to authorize sealing or cleanup.
mark_phase() {
  marker=$(mktemp "$WORK_DIR/.phase.XXXXXXXX") || return 0
  chmod 600 "$marker" && mv -Tf -- "$marker" "$WORK_DIR/progress.$1" || rm -f -- "$marker"
}
write_fail() {
  reason="$1"
  release_cache_lock
  tmp="$RECEIPT_PATH.tmp.$$"
  umask 077
  printf '{"status":"failed","reason":"%%s"}\n' "$reason" > "$tmp" && mv -Tf -- "$tmp" "$RECEIPT_PATH"
  exit 1
}

mark_phase script
if [ ! -f "$SCRIPT_PATH" ] || [ -L "$SCRIPT_PATH" ]; then
  write_fail "unsafe_script"
fi

if [ -x "$SCRIPT_PATH" ] && [ "$(head -c 2 -- "$SCRIPT_PATH" 2>/dev/null)" = "#!" ]; then
  "$SCRIPT_PATH" >/dev/null 2>&1
  rc=$?
else
  /bin/sh "$SCRIPT_PATH" >/dev/null 2>&1
  rc=$?
fi

if [ "$rc" -ne 0 ]; then
  write_fail "export_failed"
fi

mark_phase validate
# Choose export directory when non-empty; otherwise fall back to sealed persistent cache when enabled.
if [ ! -d "$EXPORT_DIR" ] || [ -L "$EXPORT_DIR" ]; then
  write_fail "unsafe_entry"
fi
export_count=$(find "$EXPORT_DIR" -mindepth 1 2>/dev/null | wc -l | tr -d ' ')
if [ -z "$export_count" ] || [ "$export_count" -eq 0 ]; then
  if [ -n "$CACHE_DATA_DIR" ]; then
    if [ ! -d "$CACHE_DATA_DIR" ] || [ -L "$CACHE_DATA_DIR" ]; then
      write_fail "unsafe_entry"
    fi
    SRC_DIR="$CACHE_DATA_DIR"
    USING_CACHE=1
    if [ -n "$CACHE_LOCK_FILE" ]; then
      umask 077
      if ! (set -C; printf '%%s\n' "$$" > "$CACHE_LOCK_FILE") 2>/dev/null; then
        write_fail "cache_busy"
      fi
    fi
  else
    write_fail "empty_backup"
  fi
fi

# Reject any symlink, device node, FIFO, or socket inside source directory.
if find "$SRC_DIR" -mindepth 1 \( -type l -o -type b -o -type c -o -type p -o -type s \) -print -quit 2>/dev/null | grep -q .; then
  write_fail "unsafe_entry"
fi

# Reject any hard-linked regular file inside source directory.
if find "$SRC_DIR" -mindepth 1 -type f -links +1 -print -quit 2>/dev/null | grep -q .; then
  write_fail "unsafe_entry"
fi

# Reject any entry that is neither a regular file nor a directory.
if find "$SRC_DIR" -mindepth 1 ! -type f ! -type d -print -quit 2>/dev/null | grep -q .; then
  write_fail "unsafe_entry"
fi

entry_count=$(find "$SRC_DIR" -mindepth 1 2>/dev/null | wc -l | tr -d ' ')
if [ -z "$entry_count" ] || [ "$entry_count" -eq 0 ]; then
  write_fail "empty_backup"
fi
if [ "$entry_count" -gt "$MAX_ENTRIES" ]; then
  write_fail "entry_limit"
fi

uncompressed_size=$(find "$SRC_DIR" -mindepth 1 -type f -exec stat -c '%%s' {} + 2>/dev/null | awk '{s+=$1} END {print s+0}')
if [ -z "$uncompressed_size" ] || [ "$uncompressed_size" -gt "$MAX_BYTES" ]; then
  write_fail "size_limit"
fi

tmp_archive="$ARCHIVE_PATH.part"
mark_phase compress
umask 077
if ! (set -C; : > "$tmp_archive") 2>/dev/null; then write_fail "unsafe_entry"; fi
if ! tar -czf "$tmp_archive" -C "$SRC_DIR" -- . >/dev/null 2>&1; then
  rm -f -- "$tmp_archive"
  write_fail "export_failed"
fi

archive_size=$(stat -c '%%s' -- "$tmp_archive" 2>/dev/null || echo "")
if [ -z "$archive_size" ] || [ "$archive_size" -le 0 ]; then
  rm -f -- "$tmp_archive"
  write_fail "empty_backup"
fi
if [ "$archive_size" -gt "$MAX_BYTES" ]; then
  rm -f -- "$tmp_archive"
  write_fail "size_limit"
fi

mark_phase digest
archive_sha=$(sha256sum -- "$tmp_archive" 2>/dev/null | awk '{print $1}')
if [ -z "$archive_sha" ] || [ "${#archive_sha}" -ne 64 ]; then
  rm -f -- "$tmp_archive"
  write_fail "export_failed"
fi

if ! mv -Tf -- "$tmp_archive" "$ARCHIVE_PATH"; then
  rm -f -- "$tmp_archive"
  write_fail "export_failed"
fi

rm -rf -- "$EXPORT_DIR"
release_cache_lock

tmp_receipt="$RECEIPT_PATH.tmp.$$"
printf '{"status":"sealed","archive_sha256":"%%s","archive_size":%%s,"uncompressed_size":%%s,"entry_count":%%s}\n' \
  "$archive_sha" "$archive_size" "$uncompressed_size" "$entry_count" > "$tmp_receipt" && mv -Tf -- "$tmp_receipt" "$RECEIPT_PATH" || {
  rm -f -- "$tmp_receipt"
  exit 1
}
`, ShellQuote(projectDir), ShellQuote(workDir), ShellQuote(exportDir), ShellQuote(cacheDataDir), ShellQuote(cacheLockFile), ShellQuote(archivePath), ShellQuote(receiptPath), backupScriptFilename, maxBytes, maxEntries)
}

// StartBackupExport executes step 1 (Export & Seal) via system-level systemd-run
// under the configured run_as user. It returns immediately once the transient
// unit is launched, or queries the existing attempt idempotently if intent.json
// already matches.
func (d *SystemdDriver) StartBackupExport(ctx context.Context, ref WorkloadRef, req BackupExportRequest) (BackupStatusResult, error) {
	if err := req.Validate(ref); err != nil {
		return BackupStatusResult{}, err
	}
	ns, err := ValidateNamespace(ref.ManagedRoot, ref.Slug, "", ref.WorkloadDir)
	if err != nil {
		return BackupStatusResult{}, err
	}
	root := ns.WorkloadDir
	unitName := BackupSystemdUnitName(req.AttemptID)
	serviceUnit := path.Join("/etc/systemd/system", "stackpier-"+req.Identity.Slug+".service")
	r, err := d.newBackupRunner(ref)
	if err != nil {
		return BackupStatusResult{}, err
	}
	if err := r.checkHost(ctx, root, serviceUnit); err != nil {
		return BackupStatusResult{}, mapRemoteError(err)
	}
	if err := r.verifyBackupIdentity(ctx, root, req.Identity); err != nil {
		return BackupStatusResult{}, mapRemoteError(err)
	}

	backupBase, attemptDir, intentPath, envPath, runnerPath, workDir, exportDir, archivePath, receiptPath := backupAttemptPaths(root, req.AttemptID)

	// Idempotency check: never re-run backup.sh for an existing attempt.
	attemptKind, err := r.pathKind(ctx, attemptDir)
	if err != nil {
		return BackupStatusResult{}, mapRemoteError(err)
	}
	if attemptKind != "" {
		if attemptKind != "directory" {
			return BackupStatusResult{Status: "unknown", Reason: "unsafe_entry", SystemdUnit: unitName}, nil
		}
		if err := r.verifyBackupIntent(ctx, intentPath, req.AttemptID, req.RequestID, req.Identity, req.ApprovalDigest, req.ReleaseTask, req.Version, req.Revision); err != nil {
			return BackupStatusResult{}, err
		}
		return d.QueryBackupStatus(ctx, ref, BackupStatusRequest{
			AttemptID:      req.AttemptID,
			RequestID:      req.RequestID,
			Identity:       req.Identity,
			ApprovalDigest: req.ApprovalDigest,
			ReleaseTask:    req.ReleaseTask,
			Version:        req.Version,
			Revision:       req.Revision,
			RunAs:          req.RunAs,
			MaxBytes:       req.MaxBytes,
			CacheRoot:      req.CacheRoot,
			WorkloadID:     req.WorkloadID,
		})
	}

	// Preflight checks before creating any remote staging directory.
	if reason, err := r.backupPreflight(ctx, root, req); err != nil {
		return BackupStatusResult{}, mapRemoteError(err)
	} else if reason != "" {
		return BackupStatusResult{Status: "not_started", Reason: reason, SystemdUnit: unitName}, nil
	}

	uid, gid, err := r.restoreOwner(ctx, req.RunAs)
	if err != nil {
		return BackupStatusResult{Status: "not_started", Reason: "method_changed", SystemdUnit: unitName}, nil
	}

	// Verify system-level systemd-run exists before creating staging state.
	if res, err := r.execPrivSh(ctx, "command -v systemd-run >/dev/null 2>&1"); err != nil {
		return BackupStatusResult{}, mapRemoteError(err)
	} else if res.ExitCode != 0 {
		return BackupStatusResult{Status: "not_started", Reason: "systemd_unavailable", SystemdUnit: unitName}, nil
	}

	// Ensure backup base and attempt directory exist with strict isolation.
	// Note: 0711 prevents non-root users from enumerating sibling attempts while
	// allowing run_as to traverse into its own work/ subdirectory.
	prepScript := fmt.Sprintf(
		"set -e; "+
			"if [ -L %s ]; then exit 41; fi; "+
			"if [ ! -e %s ]; then mkdir -m 0711 -- %s; chown 0:0 -- %s; fi; "+
			"if [ ! -d %s ] || [ -L %s ]; then exit 41; fi; "+
			"mkdir -m 0711 -- %s && chown 0:0 -- %s; "+
			"mkdir -m 0700 -- %s && chown %d:%d -- %s; "+
			"mkdir -m 0700 -- %s && chown %d:%d -- %s",
		ShellQuote(backupBase),
		ShellQuote(backupBase), ShellQuote(backupBase), ShellQuote(backupBase),
		ShellQuote(backupBase), ShellQuote(backupBase),
		ShellQuote(attemptDir), ShellQuote(attemptDir),
		ShellQuote(workDir), uid, gid, ShellQuote(workDir),
		ShellQuote(exportDir), uid, gid, ShellQuote(exportDir),
	)
	if res, err := r.execPrivSh(ctx, prepScript); err != nil {
		return BackupStatusResult{}, mapRemoteError(err)
	} else if res.ExitCode != 0 {
		r.cleanupBackupAttempt(context.WithoutCancel(ctx), backupBase, attemptDir, envPath, unitName)
		return BackupStatusResult{}, &projectRefused{reason: "permission_denied"}
	}

	cleanupOnFail := func() {
		r.cleanupBackupAttempt(context.WithoutCancel(ctx), backupBase, attemptDir, envPath, unitName)
	}

	intent := backupIntent{
		AttemptID:      req.AttemptID,
		RequestID:      req.RequestID,
		Identity:       req.Identity,
		ApprovalDigest: req.ApprovalDigest,
		ReleaseTask:    req.ReleaseTask,
		Version:        req.Version,
		Revision:       req.Revision,
		RunAs:          req.RunAs,
		SystemdUnit:    unitName,
		MaxBytes:       req.MaxBytes,
		MaxEntries:     req.MaxEntries,
	}
	if err := r.writeJSON(ctx, intentPath, intent, 0o600); err != nil {
		cleanupOnFail()
		return BackupStatusResult{}, mapRemoteError(err)
	}

	cacheDataDir := ""
	if req.CacheEnabled {
		if strings.TrimSpace(req.CacheRoot) == "" {
			cleanupOnFail()
			return BackupStatusResult{Status: "not_started", Reason: "cache_root_unconfigured", SystemdUnit: unitName}, nil
		}
		if req.WorkloadID == "" || strings.ContainsAny(req.WorkloadID, "/\\\x00") || req.WorkloadID == "." || req.WorkloadID == ".." {
			cleanupOnFail()
			return BackupStatusResult{}, errInvalidBackupRequest
		}
		cacheDir := path.Join(req.CacheRoot, req.WorkloadID)
		cacheDataDir = path.Join(cacheDir, "data")
		cachePrep := fmt.Sprintf(
			"set -e; "+
				"if [ -L %s ]; then exit 41; fi; "+
				"if [ ! -e %s ]; then mkdir -m 0711 -- %s; chown 0:0 -- %s; fi; "+
				"if [ ! -d %s ] || [ -L %s ]; then exit 41; fi; "+
				"if [ -e %s ]; then exit 42; fi; "+
				"if [ ! -e %s ]; then mkdir -m 0700 -- %s; chown %d:%d -- %s; fi; "+
				"if [ -L %s ] || [ ! -d %s ]; then exit 41; fi; "+
				"if [ ! -e %s ]; then mkdir -m 0700 -- %s; chown %d:%d -- %s; fi; "+
				"if [ -L %s ] || [ ! -d %s ]; then exit 41; fi",
			ShellQuote(req.CacheRoot),
			ShellQuote(req.CacheRoot), ShellQuote(req.CacheRoot), ShellQuote(req.CacheRoot),
			ShellQuote(req.CacheRoot), ShellQuote(req.CacheRoot),
			ShellQuote(path.Join(cacheDir, ".archive-lock")),
			ShellQuote(cacheDir), ShellQuote(cacheDir), uid, gid, ShellQuote(cacheDir),
			ShellQuote(cacheDir), ShellQuote(cacheDir),
			ShellQuote(cacheDataDir), ShellQuote(cacheDataDir), uid, gid, ShellQuote(cacheDataDir),
			ShellQuote(cacheDataDir), ShellQuote(cacheDataDir),
		)
		if res, err := r.execPrivSh(ctx, cachePrep); err != nil {
			cleanupOnFail()
			return BackupStatusResult{}, mapRemoteError(err)
		} else if res.ExitCode == 42 {
			cleanupOnFail()
			return BackupStatusResult{Status: "not_started", Reason: "cache_busy", SystemdUnit: unitName}, nil
		} else if res.ExitCode != 0 {
			cleanupOnFail()
			return BackupStatusResult{}, &projectRefused{reason: "permission_denied"}
		}
		if req.StreamV4 {
			reason, err := r.backupCacheSpacePreflight(ctx, cacheDataDir, req.MaxBytes)
			if err != nil {
				cleanupOnFail()
				return BackupStatusResult{}, mapRemoteError(err)
			}
			if reason != "" {
				cleanupOnFail()
				return BackupStatusResult{Status: "not_started", Reason: reason, SystemdUnit: unitName}, nil
			}
		}
	}

	projectDir := path.Join(root, "project")
	envBytes, err := renderSystemdEnvFile(projectDir, exportDir, req.ComposeProject, req.Env, cacheDataDir)
	if err != nil {
		cleanupOnFail()
		return BackupStatusResult{}, err
	}
	if err := r.writeFileAtomic(ctx, envPath, envBytes, 0o600); err != nil {
		cleanupOnFail()
		return BackupStatusResult{}, mapRemoteError(err)
	}

	cacheLockFile := ""
	if cacheDataDir != "" {
		cacheLockFile = path.Join(path.Dir(cacheDataDir), ".archive-lock")
	}
	var runnerScript string
	if req.StreamV4 {
		runnerScript = buildBackupRunnerScriptV4(projectDir, workDir, exportDir, receiptPath, req.AttemptID, req.MaxBytes, req.MaxEntries, cacheDataDir, cacheLockFile)
	} else {
		runnerScript = buildBackupRunnerScript(projectDir, workDir, exportDir, archivePath, receiptPath, req.MaxBytes, req.MaxEntries, cacheDataDir, cacheLockFile)
	}
	if err := r.writeFileAtomic(ctx, runnerPath, []byte(runnerScript), 0o755); err != nil {
		cleanupOnFail()
		return BackupStatusResult{}, mapRemoteError(err)
	}

	// Ensure root:root ownership on control files so run_as cannot tamper with them.
	if res, err := r.execPrivSh(ctx, fmt.Sprintf("chown 0:0 -- %s %s %s", ShellQuote(intentPath), ShellQuote(envPath), ShellQuote(runnerPath))); err != nil || res.ExitCode != 0 {
		cleanupOnFail()
		if err != nil {
			return BackupStatusResult{}, mapRemoteError(err)
		}
		return BackupStatusResult{}, &projectRefused{reason: "permission_denied"}
	}

	// Launch system-level transient unit (no --wait so SSH disconnect never kills it).
	// A successful unit may unload before polling. Query its receipt and leave
	// failed units available for status checks until AckBackupCleanup.
	launchCmd := fmt.Sprintf(
		"systemd-run --unit=%s --property=User=%s --property=WorkingDirectory=%s --property=RuntimeMaxSec=%d --property=KillMode=control-group --property=TimeoutStopSec=15 --property=EnvironmentFile=%s -- /bin/sh %s",
		ShellQuote(unitName),
		ShellQuote(req.RunAs),
		ShellQuote(projectDir),
		req.TimeoutSec,
		ShellQuote(envPath),
		ShellQuote(runnerPath),
	)
	res, err := r.execPrivSh(ctx, launchCmd)
	if err != nil {
		// Transport error after sending systemd-run: the transient unit may
		// already be running on the target host. Never delete its staging dir
		// or kill it here; let QueryBackupStatus / ReconcileBackup converge.
		return BackupStatusResult{}, mapRemoteError(err)
	}
	if res.ExitCode != 0 {
		cleanupOnFail()
		return BackupStatusResult{Status: "failed", Reason: "export_failed", SystemdUnit: unitName}, nil
	}
	return BackupStatusResult{Status: "running", SystemdUnit: unitName}, nil
}

func (r *systemdProjectRunner) verifyBackupIdentity(ctx context.Context, root string, expected ProjectIdentity) error {
	stateDir := path.Join(root, "state")
	if k, err := r.pathKind(ctx, stateDir); err != nil {
		return err
	} else if k != "directory" {
		return &projectRefused{reason: "identity_mismatch"}
	}
	var actual ProjectIdentity
	ok, err := r.readJSON(ctx, path.Join(stateDir, "identity.json"), &actual)
	if err != nil {
		return err
	}
	// RestoreID / RestoreBackupID are not stored in identity.json.
	want := expected
	want.RestoreID, want.RestoreBackupID = "", ""
	if !ok || !jsonEqual(actual, want) {
		return &projectRefused{reason: "identity_mismatch"}
	}
	return nil
}

func (r *systemdProjectRunner) verifyBackupIntent(ctx context.Context, intentPath, attemptID, requestID string, id ProjectIdentity, approvalDigest, releaseTask string, version int64, revision int) error {
	var intent backupIntent
	ok, err := r.readJSON(ctx, intentPath, &intent)
	if err != nil {
		return mapRemoteError(err)
	}
	wantID := id
	wantID.RestoreID, wantID.RestoreBackupID = "", ""
	if !ok || intent.AttemptID != attemptID || intent.RequestID != requestID ||
		!jsonEqual(intent.Identity, wantID) || intent.ApprovalDigest != approvalDigest ||
		intent.ReleaseTask != releaseTask || intent.Version != version || intent.Revision != revision {
		return &projectRefused{reason: "request_mismatch"}
	}
	return nil
}

func (r *systemdProjectRunner) backupPreflight(ctx context.Context, root string, req BackupExportRequest) (string, error) {
	stateDir := path.Join(root, "state")
	var rel Release
	ok, err := r.readJSON(ctx, path.Join(stateDir, "release.json"), &rel)
	if err != nil {
		return "", err
	}
	if !ok || rel.ID != req.Identity.ID || rel.Task != req.ReleaseTask || rel.Version != req.Version || rel.Revision != req.Revision {
		return "release_changed", nil
	}

	var ver RemoteVersion
	ok, err = r.readJSON(ctx, path.Join(stateDir, "version.json"), &ver)
	if err != nil {
		return "", err
	}
	if !ok || ver.ID != req.Identity.ID || ver.Version != req.Version {
		return "release_changed", nil
	}

	// Verify backup.sh is a regular non-symlink single-link file, not group/other writable.
	scriptPath := path.Join(root, "project", backupScriptFilename)
	statRes, err := r.execPrivSh(ctx, "stat -c '%F|%h|%a' -- "+ShellQuote(scriptPath))
	if err != nil {
		return "", err
	}
	if statRes.ExitCode != 0 {
		return "unsafe_script", nil
	}
	parts := strings.Split(strings.TrimSpace(statRes.Stdout), "|")
	if len(parts) != 3 || parts[0] != "regular file" || parts[1] != "1" {
		return "unsafe_script", nil
	}
	modeVal, err := strconv.ParseUint(parts[2], 8, 32)
	if err != nil || modeVal&0o022 != 0 {
		return "unsafe_script", nil
	}
	sha, err := r.fileSHA256(ctx, scriptPath)
	if err != nil {
		return "", err
	}
	if sha != req.BackupScriptSHA {
		return "method_changed", nil
	}

	// Enforce requires_running and timer mutual exclusion.
	if req.Identity.Type == "systemd_timer" {
		svcUnit := ManagedUnitPath(req.Identity.Slug)
		state, _, err := r.systemctlStatus(ctx, svcUnit)
		if err != nil {
			return "", err
		}
		if state != "absent" && state != "stopped" && state != "failed" {
			return "timer_running", nil
		}
	}
	if req.RequiresRunning {
		running, err := r.backupWorkloadRunning(ctx, req.Identity)
		if err != nil {
			return "", err
		}
		if !running {
			return "workload_not_running", nil
		}
	}

	// A v4 persistent-cache export writes only control files and a manifest
	// to the workload's staging disk; its payload is stored on the cache disk.
	// Keep the full payload guard for ordinary exports and legacy archives.
	required := req.MaxBytes
	if req.StreamV4 && req.CacheEnabled {
		required = min(required, backupCacheControlReserve)
	}
	free, err := r.diskFreeBytes(ctx, root)
	if err != nil {
		return "", err
	}
	if free < required {
		return "insufficient_space", nil
	}
	return "", nil
}

// Reserve up to 1 GiB for v4 control files and the manifest on the staging
// disk, independent of the payload limit. The remote script still enforces
// the exact payload and entry limits, and the library checks actual archive
// destination capacity.
const backupCacheControlReserve int64 = 1 << 30

// backupCacheSpacePreflight runs after the managed cache data directory has
// been safely created but before launching backup.sh. Existing allocated
// cache bytes can be reused by an incremental export, so only the remaining
// payload budget must be available. Keep headroom for writes even when the
// existing cache already exceeds the configured limit. This is conservative
// capacity admission, not a guarantee against concurrent disk consumption.
func (r *systemdProjectRunner) backupCacheSpacePreflight(ctx context.Context, cacheDataDir string, maxBytes int64) (string, error) {
	free, err := r.diskFreeBytes(ctx, cacheDataDir)
	if err != nil {
		return "", err
	}
	if free < min(maxBytes, backupCacheControlReserve) {
		return "insufficient_space", nil
	}
	if free >= maxBytes {
		return "", nil
	}
	// Use allocated bytes, not apparent file sizes (sparse files do not
	// provide reusable physical capacity); do not traverse other filesystems.
	res, err := r.execPrivSh(ctx, "du -sx -B1 -- "+ShellQuote(cacheDataDir))
	if err != nil {
		return "", err
	}
	fields := strings.Fields(res.Stdout)
	if res.ExitCode != 0 || len(fields) == 0 {
		return "", &projectRefused{reason: "result_unknown"}
	}
	used, err := strconv.ParseInt(fields[0], 10, 64)
	if err != nil || used < 0 {
		return "", &projectRefused{reason: "result_unknown"}
	}
	if used < maxBytes-free {
		return "insufficient_space", nil
	}
	return "", nil
}

func (r *systemdProjectRunner) backupWorkloadRunning(ctx context.Context, id ProjectIdentity) (bool, error) {
	if id.Type == "docker_compose" {
		project := ManagedComposeProjectName(id.Slug)
		res, err := r.execPrivSh(ctx, "docker ps --filter "+ShellQuote("label=com.docker.compose.project="+project)+" --format '{{.ID}}'")
		if err != nil {
			return false, err
		}
		return res.ExitCode == 0 && strings.TrimSpace(res.Stdout) != "", nil
	}
	unit := ManagedUnitPath(id.Slug)
	if id.Type == "systemd_timer" {
		unit = ManagedTimerUnitPath(id.Slug)
	}
	state, _, err := r.systemctlStatus(ctx, unit)
	if err != nil {
		return false, err
	}
	return state == "running" || state == "enabled", nil
}

func backupProgressProbe(workDir, runAs string) string {
	return fmt.Sprintf(`
work=%s
owner=$(id --user -- %s 2>/dev/null) || exit 0
[ "$(stat -c '%%F|%%u|%%a' -- "$work" 2>/dev/null)" = "directory|$owner|700" ] || exit 0
for phase in digest compress validate script; do
  marker=$(stat -c '%%F|%%h|%%u|%%a|%%s' -- "$work/progress.$phase" 2>/dev/null) || continue
  if [ "$marker" = "regular empty file|1|$owner|600|0" ] || [ "$marker" = "regular file|1|$owner|600|0" ]; then
    printf 'BackupPhase=%%s\n' "$phase"
    if [ "$phase" = compress ]; then
      stat -c 'BackupArchive=%%F|%%h|%%u|%%a|%%s' -- "$work/archive.tar.gz.part" 2>/dev/null || :
      printf 'BackupOwner=%%s\n' "$owner"
    fi
    break
  fi
done
:
`, ShellQuote(workDir), ShellQuote(runAs))
}

func parseBackupProgress(output string, maxBytes int64) (string, *int64) {
	var phase, owner, archive string
	for _, line := range strings.Split(output, "\n") {
		k, v, ok := strings.Cut(strings.TrimSpace(line), "=")
		if !ok {
			continue
		}
		switch k {
		case "BackupPhase":
			phase = v
		case "BackupOwner":
			owner = v
		case "BackupArchive":
			archive = v
		}
	}
	switch phase {
	case "script", "validate", "compress", "digest":
	default:
		return "", nil
	}
	if phase == "compress" {
		parts := strings.Split(archive, "|")
		if len(parts) == 5 && (parts[0] == "regular file" || parts[0] == "regular empty file") && parts[1] == "1" && owner != "" && parts[2] == owner && parts[3] == "600" {
			n, err := strconv.ParseInt(parts[4], 10, 64)
			if err == nil && n >= 0 && n <= maxBytes {
				return "remote_" + phase, &n
			}
		}
	}
	return "remote_" + phase, nil
}

func (r *systemdProjectRunner) queryTransientUnit(ctx context.Context, unitName string) (string, string, string, string, error) {
	l, a, s, result, _, _, err := r.queryTransientUnitWithProgress(ctx, unitName, "", "", 0)
	return l, a, s, result, err
}
func (r *systemdProjectRunner) queryTransientUnitWithProgress(ctx context.Context, unitName, workDir, runAs string, maxBytes int64) (loadState, activeState, subState, result, phase string, progressBytes *int64, err error) {
	cmd := "systemctl show --no-pager -p LoadState -p ActiveState -p SubState -p Result -- " + ShellQuote(unitName)
	if workDir != "" {
		cmd += " || exit $?; " + backupProgressProbe(workDir, runAs)
	}
	res, err := r.execPrivSh(ctx, cmd)
	if err != nil {
		return "", "", "", "", "", nil, err
	}
	if res.ExitCode != 0 {
		return "not-found", "inactive", "dead", "", "", nil, nil
	}
	for _, line := range strings.Split(res.Stdout, "\n") {
		k, v, ok := strings.Cut(strings.TrimSpace(line), "=")
		if !ok {
			continue
		}
		switch k {
		case "LoadState":
			loadState = v
		case "ActiveState":
			activeState = v
		case "SubState":
			subState = v
		case "Result":
			result = v
		}
	}
	phase, progressBytes = parseBackupProgress(res.Stdout, maxBytes)
	return loadState, activeState, subState, result, phase, progressBytes, nil
}

func (r *systemdProjectRunner) verifyRunAsRegularFile(ctx context.Context, filePath string, expectedUID int) (int64, bool, error) {
	res, err := r.execPrivSh(ctx, "stat -c '%F|%h|%u|%s' -- "+ShellQuote(filePath))
	if err != nil {
		return 0, false, err
	}
	if res.ExitCode != 0 {
		return 0, false, nil
	}
	parts := strings.Split(strings.TrimSpace(res.Stdout), "|")
	if len(parts) != 4 || parts[0] != "regular file" || parts[1] != "1" {
		return 0, false, nil
	}
	uid, err1 := strconv.Atoi(parts[2])
	sz, err2 := strconv.ParseInt(parts[3], 10, 64)
	if err1 != nil || err2 != nil || uid != expectedUID || sz < 0 {
		return 0, false, nil
	}
	return sz, true, nil
}

// QueryBackupStatus inspects the transient unit and receipt.json without ever
// re-running backup.sh. Once the unit is no longer active, env.file is removed
// immediately.
func (d *SystemdDriver) QueryBackupStatus(ctx context.Context, ref WorkloadRef, req BackupStatusRequest) (BackupStatusResult, error) {
	root, err := req.validate(ref)
	if err != nil {
		return BackupStatusResult{}, err
	}
	r, err := d.newBackupRunner(ref)
	if err != nil {
		return BackupStatusResult{}, err
	}
	unitName := BackupSystemdUnitName(req.AttemptID)
	serviceUnit := path.Join("/etc/systemd/system", "stackpier-"+req.Identity.Slug+".service")
	if err := r.checkHost(ctx, root, serviceUnit); err != nil {
		return BackupStatusResult{}, mapRemoteError(err)
	}
	if err := r.verifyBackupIdentity(ctx, root, req.Identity); err != nil {
		return BackupStatusResult{}, mapRemoteError(err)
	}
	_, attemptDir, intentPath, envPath, _, workDir, _, archivePath, receiptPath := backupAttemptPaths(root, req.AttemptID)
	if k, err := r.pathKind(ctx, attemptDir); err != nil {
		return BackupStatusResult{}, mapRemoteError(err)
	} else if k == "" {
		return BackupStatusResult{Status: "unknown", Reason: "stopped_no_output", SystemdUnit: unitName}, nil
	} else if k != "directory" {
		return BackupStatusResult{Status: "unknown", Reason: "unsafe_entry", SystemdUnit: unitName}, nil
	}
	if err := r.verifyBackupIntent(ctx, intentPath, req.AttemptID, req.RequestID, req.Identity, req.ApprovalDigest, req.ReleaseTask, req.Version, req.Revision); err != nil {
		return BackupStatusResult{}, err
	}

	_, activeState, _, unitResult, phase, progressBytes, err := r.queryTransientUnitWithProgress(ctx, unitName, workDir, req.RunAs, req.MaxBytes)
	if err != nil {
		return BackupStatusResult{}, mapRemoteError(err)
	}
	if activeState == "activating" || activeState == "active" || activeState == "deactivating" {
		return BackupStatusResult{Status: "running", SystemdUnit: unitName, ProgressPhase: phase, ProgressBytes: progressBytes}, nil
	}

	// Unit has stopped: remove the 0600 temporary EnvironmentFile immediately.
	_, _ = r.execPrivSh(ctx, "rm -f -- "+ShellQuote(envPath))

	uid, _, err := r.restoreOwner(ctx, req.RunAs)
	if err != nil {
		return BackupStatusResult{Status: "unknown", Reason: "stopped_no_output", SystemdUnit: unitName}, nil
	}
	if _, ok, err := r.verifyRunAsRegularFile(ctx, receiptPath, uid); err != nil {
		return BackupStatusResult{}, mapRemoteError(err)
	} else if !ok {
		switch {
		case unitResult == "timeout":
			return BackupStatusResult{Status: "failed", Reason: "timeout", SystemdUnit: unitName}, nil
		case activeState == "failed":
			return BackupStatusResult{Status: "failed", Reason: "export_failed", SystemdUnit: unitName}, nil
		default:
			return BackupStatusResult{Status: "unknown", Reason: "stopped_no_output", SystemdUnit: unitName}, nil
		}
	}

	raw, found, err := r.readFile(ctx, receiptPath)
	if err != nil {
		return BackupStatusResult{}, mapRemoteError(err)
	}
	if !found {
		return BackupStatusResult{Status: "unknown", Reason: "stopped_no_output", SystemdUnit: unitName}, nil
	}
	var rec backupReceipt
	if json.Unmarshal(raw, &rec) != nil {
		return BackupStatusResult{Status: "unknown", Reason: "stopped_no_output", SystemdUnit: unitName}, nil
	}
	switch rec.Status {
	case "failed":
		reason := "export_failed"
		if slices.Contains(allowedBackupFailReasons, rec.Reason) {
			reason = rec.Reason
		}
		return BackupStatusResult{Status: "failed", Reason: reason, SystemdUnit: unitName}, nil
	case "sealed":
		if rec.Protocol == BackupProtocolV4Stream {
			if !isBackupHexDigest(rec.ManifestSHA256) || rec.ManifestSize <= 0 || rec.EntryCount <= 0 || rec.UncompressedSize < 0 {
				return BackupStatusResult{Status: "unknown", Reason: "unsafe_entry", SystemdUnit: unitName}, nil
			}
			if req.MaxBytes > 0 && rec.UncompressedSize > req.MaxBytes {
				return BackupStatusResult{Status: "failed", Reason: "size_limit", SystemdUnit: unitName}, nil
			}
			_, _, _, _, _, wd, ed, _, _ := backupAttemptPaths(root, req.AttemptID)
			if !allowedV4SourceDir(ed, req.CacheRoot, req.WorkloadID, rec.SourceDir) {
				return BackupStatusResult{Status: "unknown", Reason: "unsafe_entry", SystemdUnit: unitName}, nil
			}
			mPath := path.Join(wd, BackupManifestFilename)
			actualSize, ok, err := r.verifyRunAsRegularFile(ctx, mPath, uid)
			if err != nil {
				return BackupStatusResult{}, mapRemoteError(err)
			}
			if !ok || actualSize != rec.ManifestSize {
				return BackupStatusResult{Status: "unknown", Reason: "missing_output", SystemdUnit: unitName}, nil
			}
			actualSHA, err := r.fileSHA256(ctx, mPath)
			if err != nil {
				return BackupStatusResult{}, mapRemoteError(err)
			}
			if actualSHA != rec.ManifestSHA256 {
				return BackupStatusResult{Status: "unknown", Reason: "missing_output", SystemdUnit: unitName}, nil
			}
			return BackupStatusResult{
				Status:           "sealed",
				Protocol:         BackupProtocolV4Stream,
				SourceKind:       rec.SourceKind,
				SourceDir:        rec.SourceDir,
				ManifestSHA:      rec.ManifestSHA256,
				ManifestSize:     rec.ManifestSize,
				SystemdUnit:      unitName,
				ArchiveSHA:       rec.ManifestSHA256,
				ArchiveSize:      rec.ManifestSize,
				UncompressedSize: rec.UncompressedSize,
				EntryCount:       rec.EntryCount,
			}, nil
		}
		if !isBackupHexDigest(rec.ArchiveSHA256) || rec.ArchiveSize <= 0 || rec.EntryCount <= 0 || rec.UncompressedSize < 0 {
			return BackupStatusResult{Status: "unknown", Reason: "unsafe_entry", SystemdUnit: unitName}, nil
		}
		if req.MaxBytes > 0 && (rec.ArchiveSize > req.MaxBytes || rec.UncompressedSize > req.MaxBytes) {
			return BackupStatusResult{Status: "failed", Reason: "size_limit", SystemdUnit: unitName}, nil
		}
		actualSize, ok, err := r.verifyRunAsRegularFile(ctx, archivePath, uid)
		if err != nil {
			return BackupStatusResult{}, mapRemoteError(err)
		}
		if !ok || actualSize != rec.ArchiveSize {
			return BackupStatusResult{Status: "unknown", Reason: "missing_output", SystemdUnit: unitName}, nil
		}
		actualSHA, err := r.fileSHA256(ctx, archivePath)
		if err != nil {
			return BackupStatusResult{}, mapRemoteError(err)
		}
		if actualSHA != rec.ArchiveSHA256 {
			return BackupStatusResult{Status: "unknown", Reason: "missing_output", SystemdUnit: unitName}, nil
		}
		return BackupStatusResult{
			Status:           "sealed",
			SystemdUnit:      unitName,
			ArchiveSHA:       rec.ArchiveSHA256,
			ArchiveSize:      rec.ArchiveSize,
			UncompressedSize: rec.UncompressedSize,
			EntryCount:       rec.EntryCount,
		}, nil
	default:
		return BackupStatusResult{Status: "unknown", Reason: "stopped_no_output", SystemdUnit: unitName}, nil
	}
}

type backupProgressWriter struct {
	dst      io.Writer
	timer    *time.Timer
	idle     time.Duration
	progress func(int64)
}

func (w *backupProgressWriter) Write(p []byte) (int, error) {
	n, err := w.dst.Write(p)
	if n > 0 {
		if w.timer != nil {
			w.timer.Reset(w.idle)
		}
		if w.progress != nil {
			w.progress(int64(n))
		}
	}
	return n, err
}

// FetchBackupArchive streams the sealed archive.tar.gz to dst, verifying exact
// byte count, SHA-256 digest, regular-file non-symlink status, and idle timeout.
func (d *SystemdDriver) FetchBackupArchive(ctx context.Context, ref WorkloadRef, req BackupFetchRequest, dst io.Writer, idle time.Duration, onProgress func(int64)) error {
	root, err := req.validate(ref)
	if err != nil {
		return err
	}
	if dst == nil {
		return errInvalidBackupRequest
	}
	r, err := d.newBackupRunner(ref)
	if err != nil {
		return err
	}
	streamExec, ok := d.exec.(remote.SplitStreamExecutor)
	if !ok {
		return errors.New("remote stream channel unavailable")
	}
	serviceUnit := path.Join("/etc/systemd/system", "stackpier-"+req.Identity.Slug+".service")
	if err := r.checkHost(ctx, root, serviceUnit); err != nil {
		return mapRemoteError(err)
	}
	if err := r.verifyBackupIdentity(ctx, root, req.Identity); err != nil {
		return mapRemoteError(err)
	}
	_, _, intentPath, _, _, _, _, archivePath, _ := backupAttemptPaths(root, req.AttemptID)
	if err := r.verifyBackupIntent(ctx, intentPath, req.AttemptID, req.RequestID, req.Identity, req.ApprovalDigest, req.ReleaseTask, req.Version, req.Revision); err != nil {
		return err
	}
	uid, _, err := r.restoreOwner(ctx, req.RunAs)
	if err != nil {
		return errInvalidBackupArchive
	}
	actualSize, ok, err := r.verifyRunAsRegularFile(ctx, archivePath, uid)
	if err != nil {
		return mapRemoteError(err)
	}
	if !ok || actualSize != req.ArchiveSize {
		return errInvalidBackupArchive
	}
	actualSHA, err := r.fileSHA256(ctx, archivePath)
	if err != nil {
		return mapRemoteError(err)
	}
	if actualSHA != req.ArchiveSHA {
		return errInvalidBackupArchive
	}

	var timer *time.Timer
	if idle > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithCancel(ctx)
		defer cancel()
		timer = time.AfterFunc(idle, cancel)
		defer timer.Stop()
	}

	hasher := sha256.New()
	var received int64
	out := &backupProgressWriter{
		dst:   io.MultiWriter(dst, hasher),
		timer: timer,
		idle:  idle,
		progress: func(n int64) {
			received += n
			if onProgress != nil {
				onProgress(n)
			}
		},
	}

	cmd := cLocaleCmd("cat -- " + ShellQuote(archivePath))
	_, exitCode, err := streamExec.ExecStreamSplit(ctx, ref.Target, cmd, out, io.Discard, 4096)
	if err != nil {
		return mapRemoteError(err)
	}
	if exitCode != 0 || received != req.ArchiveSize || hex.EncodeToString(hasher.Sum(nil)) != req.ArchiveSHA {
		return errInvalidBackupArchive
	}
	return nil
}

func (r *systemdProjectRunner) cleanupBackupAttempt(ctx context.Context, backupBase, attemptDir, envPath, unitName string) error {
	script := fmt.Sprintf(`systemctl stop -- %[1]s >/dev/null 2>&1 || true
systemctl reset-failed -- %[1]s >/dev/null 2>&1 || true
attempt=%[2]s
[ ! -L "$attempt" ] || exit 1
rm -f -- %[3]s || exit 1
if [ -d "$attempt" ]; then rm -rf -- "$attempt" || exit 1; fi
rmdir -- %[4]s >/dev/null 2>&1 || true
[ ! -e "$attempt" ] && [ ! -L "$attempt" ]`,
		ShellQuote(unitName), ShellQuote(attemptDir), ShellQuote(envPath), ShellQuote(backupBase))
	res, err := r.execPrivSh(ctx, script)
	if err != nil {
		return err
	}
	if res.ExitCode != 0 {
		return &projectRefused{reason: "cleanup_failed"}
	}
	return nil
}

// AckBackupCleanup executes idempotent step 3 cleanup: stops and resets the
// transient systemd unit, removes env.file, deletes the exact
// per-attempt staging directory (never wildcard/prefix matching), and removes
// backup/ if empty.
func (d *SystemdDriver) AckBackupCleanup(ctx context.Context, ref WorkloadRef, req BackupAckRequest) error {
	root, err := req.validate(ref)
	if err != nil {
		return err
	}
	r, err := d.newBackupRunner(ref)
	if err != nil {
		return err
	}
	unitName := BackupSystemdUnitName(req.AttemptID)
	serviceUnit := path.Join("/etc/systemd/system", "stackpier-"+req.Identity.Slug+".service")
	if err := r.checkHost(ctx, root, serviceUnit); err != nil {
		return mapRemoteError(err)
	}
	if err := r.verifyBackupIdentity(ctx, root, req.Identity); err != nil {
		return mapRemoteError(err)
	}
	backupBase, attemptDir, intentPath, envPath, _, _, _, _, _ := backupAttemptPaths(root, req.AttemptID)
	k, err := r.pathKind(ctx, attemptDir)
	if err != nil {
		return mapRemoteError(err)
	}
	if k == "directory" {
		if hasIntent, err := r.pathKind(ctx, intentPath); err == nil && hasIntent == "file" {
			if err := r.verifyBackupIntent(ctx, intentPath, req.AttemptID, req.RequestID, req.Identity, req.ApprovalDigest, req.ReleaseTask, req.Version, req.Revision); err != nil {
				return err
			}
		}
	} else if k != "" {
		return &projectRefused{reason: "unsafe_entry"}
	}
	if err := r.cleanupBackupAttempt(ctx, backupBase, attemptDir, envPath, unitName); err != nil {
		return mapRemoteError(err)
	}
	if req.CacheRoot != "" && req.WorkloadID != "" && !strings.ContainsAny(req.WorkloadID, "/\\\x00") {
		lockFile := path.Join(req.CacheRoot, req.WorkloadID, ".archive-lock")
		releaseCmd := fmt.Sprintf(`if [ -f %[1]s ] && [ ! -L %[1]s ]; then cur=$(cat -- %[1]s 2>/dev/null || echo ""); if [ "$cur" = %[2]s ]; then rm -f -- %[1]s; fi; fi`,
			ShellQuote(lockFile), ShellQuote(req.AttemptID))
		_, _ = r.execPrivSh(context.WithoutCancel(ctx), releaseCmd)
	}
	return nil
}
