package driver

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"path"
	"strings"

	"github.com/kongshan4219/stackpier/internal/apperr"
	"github.com/kongshan4219/stackpier/internal/remote"
)

const (
	MappingDeleteResultDeleted  = "deleted"
	MappingDeleteResultAbsent   = "absent"
	MappingDeleteResultConflict = "conflict"
	MappingDeleteResultUnknown  = "unknown"
	MappingDeleteResultFailed   = "failed"
)

// DeleteMappingTargetRequest describes a single remote mapping target deletion request.
type DeleteMappingTargetRequest struct {
	Target       remote.Target
	ManagedRoot  string
	WorkloadSlug string
	TargetPath   string
	Kind         string // "file" | "directory"

	// CheckOccupied is an optional server-scoped hook invoked after remote existence,
	// type, alias, and mountpoint checks succeed and before any remote deletion runs.
	// Returning an error aborts deletion with result "conflict".
	CheckOccupied func(ctx context.Context) error
}

// DeleteMappingTargetResult reports the structured outcome of a remote target deletion attempt.
type DeleteMappingTargetResult struct {
	Result string // "deleted" | "absent" | "conflict" | "unknown" | "failed"
}

// DeleteMappingTarget safely inspects and deletes a single remote mapping target under
// <managed_root>/workloads/<slug>/... without ever touching paths outside that boundary.
func (d *remoteDriver) DeleteMappingTarget(ctx context.Context, req DeleteMappingTargetRequest) (DeleteMappingTargetResult, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if d == nil || d.exec == nil {
		return DeleteMappingTargetResult{Result: MappingDeleteResultFailed}, apperr.New(
			http.StatusInternalServerError, apperr.CodeInternalError, "remote executor is not configured", nil,
		)
	}

	// Defense-in-depth boundary assertions before issuing any remote command (SEC-05).
	cleanRoot, err := ValidateManagedRoot(req.ManagedRoot)
	if err != nil {
		return DeleteMappingTargetResult{Result: MappingDeleteResultFailed}, err
	}
	if err := ValidateSlug(req.WorkloadSlug); err != nil {
		return DeleteMappingTargetResult{Result: MappingDeleteResultFailed}, err
	}
	if req.Kind != "file" && req.Kind != "directory" {
		return DeleteMappingTargetResult{Result: MappingDeleteResultFailed}, validationError("kind", "unsupported", "mapping target kind must be file or directory")
	}
	workloadDir := path.Join(cleanRoot, "workloads", req.WorkloadSlug)
	if err := validateMappingTargetPathForDelete(workloadDir, req.TargetPath); err != nil {
		return DeleteMappingTargetResult{Result: MappingDeleteResultFailed}, err
	}

	// Step 1: Probe remote privilege.
	priv, err := d.probeSyncPrivilege(ctx, req.Target, "")
	if err != nil {
		return DeleteMappingTargetResult{Result: MappingDeleteResultFailed}, err
	}

	// Step 2: Inspect target existence, ancestor symlink chain, real type, realpath alias, and mountpoints.
	checkOutcome, err := d.checkMappingTargetBeforeDelete(ctx, req.Target, priv.needSudo, cleanRoot, workloadDir, req.TargetPath, req.Kind)
	if err != nil {
		return DeleteMappingTargetResult{Result: checkOutcome}, err
	}
	if checkOutcome == MappingDeleteResultAbsent {
		return DeleteMappingTargetResult{Result: MappingDeleteResultAbsent}, nil
	}

	// Step 3: Optional Compose Engine occupancy re-check before deleting.
	if req.CheckOccupied != nil {
		if err := req.CheckOccupied(ctx); err != nil {
			return DeleteMappingTargetResult{Result: MappingDeleteResultConflict}, err
		}
	}

	// Recheck the filesystem after the Engine inspection and remove only the confirmed path.
	return d.execMappingTargetDelete(ctx, req.Target, priv.needSudo, workloadDir, req.TargetPath, req.Kind)
}

func validateMappingTargetPathForDelete(workloadDir, targetPath string) error {
	if strings.TrimSpace(targetPath) == "" {
		return validationError("target_path", "required", "mapping target path must not be empty")
	}
	if strings.ContainsAny(targetPath, "\x00\r\n\\") {
		return validationError("target_path", "invalid_characters", "mapping target path contains invalid characters")
	}
	for _, r := range targetPath {
		if r < 0x20 || r == 0x7f {
			return validationError("target_path", "invalid_characters", "mapping target path contains control characters")
		}
	}
	if !strings.HasPrefix(targetPath, "/") || path.Clean(targetPath) != targetPath {
		return validationError("target_path", "invalid_target", "mapping target path must be a canonical absolute POSIX path")
	}
	for _, seg := range strings.Split(strings.TrimPrefix(targetPath, "/"), "/") {
		if seg == "" || seg == "." || seg == ".." {
			return validationError("target_path", "invalid_target", "mapping target path contains invalid path segments")
		}
	}
	prefix := strings.TrimRight(workloadDir, "/") + "/"
	if !strings.HasPrefix(targetPath, prefix) || targetPath == workloadDir {
		return apperr.New(
			http.StatusBadRequest,
			apperr.CodeValidationError,
			"mapping target path escapes managed workload directory",
			map[string]any{
				"field":  "target_path",
				"reason": "path_outside_managed_root",
				"paths":  []string{targetPath},
			},
		)
	}
	return nil
}

const mappingTargetPathChecks = `probe_entry() {
  p=$1
  prev=$2
  if [ ! -x "$prev" ]; then
    printf 'Permission denied: cannot traverse %s\n' "$prev" >&2
    exit 1
  fi
  if err_out=$(stat -c '%F' -- "$p" 2>&1); then
    return 0
  fi
  case "$err_out" in
    *"No such file or directory"*)
      printf 'STACKPIER_MAPPING_ABSENT\n'
      exit 0
      ;;
    *"Permission denied"*)
      printf '%s\n' "$err_out" >&2
      exit 1
      ;;
    *)
      printf 'STACKPIER_MAPPING_CONFLICT|stat_failed|%s\n' "$p" >&2
      exit 1
      ;;
  esac
}

# Verify ancestor chain from root down to dirname(target_path), distinguishing
# confirmed ENOENT from EACCES/stat failures so untraversable dirs never return absent.
parent=$(dirname "$tp")
prev="/"
cur=""
OLDIFS=$IFS
IFS='/'
set -f
for seg in $parent; do
  [ -z "$seg" ] && continue
  cur="$cur/$seg"
  probe_entry "$cur" "$prev"
  if [ -L "$cur" ]; then
    printf 'STACKPIER_MAPPING_CONFLICT|unsafe_ancestor|%s\n' "$cur" >&2
    exit 1
  fi
  if [ ! -d "$cur" ]; then
    printf 'STACKPIER_MAPPING_CONFLICT|unsafe_ancestor|%s\n' "$cur" >&2
    exit 1
  fi
  prev="$cur"
done
set +f
IFS=$OLDIFS

probe_entry "$tp" "$prev"
if [ -L "$tp" ]; then
  printf 'STACKPIER_MAPPING_CONFLICT|symlink_target|%s\n' "$tp" >&2
  exit 1
fi
if [ "$kind" = "file" ]; then
  if [ ! -f "$tp" ]; then
    printf 'STACKPIER_MAPPING_CONFLICT|type_mismatch|%s\n' "$tp" >&2
    exit 1
  fi
elif [ "$kind" = "directory" ]; then
  if [ ! -d "$tp" ]; then
    printf 'STACKPIER_MAPPING_CONFLICT|type_mismatch|%s\n' "$tp" >&2
    exit 1
  fi
else
  printf 'STACKPIER_MAPPING_CONFLICT|invalid_kind|%s\n' "$tp" >&2
  exit 1
fi

real=$(realpath -e -P -- "$tp" 2>/dev/null || true)
if [ -z "$real" ] || [ "$real" != "$tp" ]; then
  printf 'STACKPIER_MAPPING_CONFLICT|path_alias|%s\n' "$tp" >&2
  exit 1
fi

if [ ! -r /proc/self/mountinfo ]; then
  printf 'STACKPIER_MAPPING_CONFLICT|mount_check_failed|%s\n' "$tp" >&2
  exit 1
fi

mp=$(awk -v target="$tp" -v kind="$kind" '
  function unescape(s,    out, i, c, oct) {
    out = ""
    for (i = 1; i <= length(s); i++) {
      c = substr(s, i, 1)
      if (c == "\\" && i + 3 <= length(s)) {
        oct = substr(s, i + 1, 3)
        if (oct == "040") { out = out " "; i += 3; continue }
        if (oct == "011") { out = out "\t"; i += 3; continue }
        if (oct == "012") { out = out "\n"; i += 3; continue }
        if (oct == "134") { out = out "\\"; i += 3; continue }
      }
      out = out c
    }
    return out
  }
  BEGIN { root_seen = 0; bad = 0; hit = "" }
  NF < 10 { bad = 1; exit 2 }
  {
    sep = 0
    for (i = 7; i <= NF; i++) {
      if ($i == "-") { sep = i; break }
    }
    if (sep == 0) { bad = 1; exit 2 }
    mp = unescape($5)
    if (mp == "/") root_seen = 1
    if (mp == target) {
      hit = mp
      exit 10
    }
    if (kind == "directory" && index(mp, target "/") == 1) {
      hit = mp
      exit 10
    }
  }
  END {
    if (hit != "") {
      print hit
      exit 10
    }
    if (bad || !root_seen) {
      exit 2
    }
  }
' /proc/self/mountinfo) && rc=0 || rc=$?

if [ "$rc" -eq 10 ]; then
  printf 'STACKPIER_MAPPING_CONFLICT|mount_point|%s\n' "$mp" >&2
  exit 1
fi
if [ "$rc" -ne 0 ]; then
  printf 'STACKPIER_MAPPING_CONFLICT|mount_check_failed|%s\n' "$tp" >&2
  exit 1
fi
`

func (d *remoteDriver) checkMappingTargetBeforeDelete(
	ctx context.Context,
	target remote.Target,
	useSudo bool,
	managedRoot string,
	workloadDir string,
	targetPath string,
	kind string,
) (string, error) {
	script := `set -eu
# STACKPIER_CHECK_MAPPING_TARGET
mroot=$1
wd=$2
tp=$3
kind=$4

` + mappingTargetPathChecks + `
printf 'STACKPIER_MAPPING_READY\n'
`
	cmd := cLocaleCompoundCmd(
		sudoPrefix(useSudo) + "sh -c " + ShellQuote(script) + " sh " +
			ShellQuote(managedRoot) + " " +
			ShellQuote(workloadDir) + " " +
			ShellQuote(targetPath) + " " +
			ShellQuote(kind),
	)
	res, err := d.exec.Exec(ctx, target, cmd)
	if err != nil {
		return MappingDeleteResultFailed, mapRemoteError(err)
	}
	if res.ExitCode != 0 {
		combined := res.Stderr + "\n" + res.Stdout
		if reason, conflictPath, ok := parseMappingDeleteConflict(combined); ok {
			return MappingDeleteResultConflict, mappingDeleteConflictError(reason, conflictPath)
		}
		if isHostPermissionDeniedOutput(combined) {
			return MappingDeleteResultFailed, permissionDeniedError("root_or_passwordless_sudo", "remote permission denied while inspecting mapping target")
		}
		return MappingDeleteResultFailed, commandFailedError("inspect mapping target", res.ExitCode, combined)
	}

	for _, rawLine := range strings.Split(res.Stdout, "\n") {
		line := strings.TrimSuffix(rawLine, "\r")
		if line == "STACKPIER_MAPPING_ABSENT" {
			return MappingDeleteResultAbsent, nil
		}
		if line == "STACKPIER_MAPPING_READY" {
			return "", nil
		}
	}
	return MappingDeleteResultFailed, commandFailedError("inspect mapping target", 1, "unconfirmed mapping target inspection response")
}

func (d *remoteDriver) execMappingTargetDelete(
	ctx context.Context,
	target remote.Target,
	useSudo bool,
	workloadDir string,
	targetPath string,
	kind string,
) (DeleteMappingTargetResult, error) {
	script := `set -eu
# STACKPIER_DELETE_MAPPING_TARGET
wd=$1
tp=$2
kind=$3

` + mappingTargetPathChecks + `
if [ "$kind" = file ]; then
  rm -f -- "$tp"
else
  rm -rf -- "$tp"
fi

if rm_chk=$(stat -c '%F' -- "$tp" 2>&1); then
  printf 'STACKPIER_DELETE_FAILED|%s\n' "$tp" >&2
  exit 1
fi
case "$rm_chk" in
  *"No such file or directory"*) ;;
  *)
    printf 'STACKPIER_DELETE_FAILED|%s\n' "$tp" >&2
    exit 1
    ;;
esac

printf 'STACKPIER_MAPPING_DELETED\n'
`
	cmd := cLocaleCompoundCmd(
		sudoPrefix(useSudo) + "sh -c " + ShellQuote(script) + " sh " +
			ShellQuote(workloadDir) + " " +
			ShellQuote(targetPath) + " " +
			ShellQuote(kind),
	)
	res, err := d.exec.Exec(ctx, target, cmd)
	if err != nil {
		// Transport failure or timeout after issuing remote delete: outcome is uncertain, never auto-retry.
		return DeleteMappingTargetResult{Result: MappingDeleteResultUnknown}, mapRemoteError(err)
	}
	if res.ExitCode != 0 {
		combined := res.Stderr + "\n" + res.Stdout
		if reason, conflictPath, ok := parseMappingDeleteConflict(combined); ok {
			return DeleteMappingTargetResult{Result: MappingDeleteResultConflict}, mappingDeleteConflictError(reason, conflictPath)
		}
		if isHostPermissionDeniedOutput(combined) {
			return DeleteMappingTargetResult{Result: MappingDeleteResultFailed}, permissionDeniedError("root_or_passwordless_sudo", "remote permission denied while deleting mapping target")
		}
		return DeleteMappingTargetResult{Result: MappingDeleteResultFailed}, commandFailedError("delete mapping target", res.ExitCode, combined)
	}

	for _, rawLine := range strings.Split(res.Stdout, "\n") {
		line := strings.TrimSuffix(rawLine, "\r")
		switch line {
		case "STACKPIER_MAPPING_DELETED":
			return DeleteMappingTargetResult{Result: MappingDeleteResultDeleted}, nil
		case "STACKPIER_MAPPING_ABSENT":
			return DeleteMappingTargetResult{Result: MappingDeleteResultAbsent}, nil
		}
	}
	// Exit code 0 without explicit confirmation marker is treated conservatively as unknown.
	return DeleteMappingTargetResult{Result: MappingDeleteResultUnknown}, commandFailedError("delete mapping target", 0, "unconfirmed mapping target delete acknowledgement")
}

func parseMappingDeleteConflict(output string) (reason, conflictPath string, ok bool) {
	for _, rawLine := range strings.Split(output, "\n") {
		line := strings.TrimSpace(strings.TrimSuffix(rawLine, "\r"))
		rest, found := strings.CutPrefix(line, "STACKPIER_MAPPING_CONFLICT|")
		if !found {
			continue
		}
		parts := strings.SplitN(rest, "|", 2)
		if len(parts) == 2 {
			return parts[0], parts[1], true
		}
		return rest, "", true
	}
	return "", "", false
}

func mappingDeleteConflictError(reason, conflictPath string) error {
	details := map[string]any{
		"reason": reason,
	}
	if conflictPath != "" {
		details["paths"] = []string{conflictPath}
	}
	return apperr.New(
		http.StatusConflict,
		apperr.CodeConflict,
		fmt.Sprintf("remote mapping target check rejected deletion (%s)", reason),
		details,
	)
}

// CheckPathsNotOccupiedByEngine verifies on a bound Docker Engine that no container bind
// or local volume backing path references any of the target paths.
func (d *DockerComposeDriver) CheckPathsNotOccupiedByEngine(
	ctx context.Context,
	target remote.Target,
	managedRoot string,
	engine ComposeEngine,
	observedVolumes []string,
	paths []string,
) error {
	if len(paths) == 0 {
		return nil
	}
	if err := d.requireExec(); err != nil {
		return err
	}
	if engine.Endpoint == "" || engine.ID == "" {
		return apperr.New(
			http.StatusConflict,
			apperr.CodeConflict,
			"cannot verify Docker Engine occupancy without a bound Engine identity",
			map[string]any{
				"reason": "mapping_target_check_unconfirmed",
				"paths":  paths,
			},
		)
	}
	ref := WorkloadRef{
		Target:        target,
		ManagedRoot:   managedRoot,
		ComposeEngine: &engine,
	}
	priv, err := d.probeDocker(ctx, ref)
	if err != nil {
		return apperr.New(
			http.StatusConflict,
			apperr.CodeConflict,
			fmt.Sprintf("cannot verify Docker Engine occupancy before deleting mapping target: %v", err),
			map[string]any{
				"reason": "mapping_target_check_unconfirmed",
				"paths":  paths,
			},
		)
	}
	volSet := make(map[string]bool, len(observedVolumes))
	for _, name := range observedVolumes {
		if name != "" {
			volSet[name] = true
		}
	}
	if err := d.checkGlobalDirectoryInventoryForPaths(ctx, target, priv, paths, volSet); err != nil {
		reason := "mapping_target_check_unconfirmed"
		var appErr *apperr.AppError
		if errors.As(err, &appErr) {
			if details, ok := appErr.Details.(map[string]any); ok && details["reason"] == "directory_referenced" {
				reason = "mapping_target_occupied"
			}
		}
		return apperr.New(
			http.StatusConflict,
			apperr.CodeConflict,
			fmt.Sprintf("mapping target cannot be deleted while referenced or unconfirmed on Docker Engine: %v", err),
			map[string]any{
				"reason": reason,
				"paths":  paths,
			},
		)
	}
	return nil
}
