package driver

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"

	"github.com/kongshan4219/stackpier/internal/apperr"
	"github.com/kongshan4219/stackpier/internal/remote"
)

const (
	mappingStagePrepare = "prepare"
	mappingStageSync    = "sync"

	mappingResultConfirmed  = "confirmed"
	mappingResultUnknown    = "unknown"
	mappingResultNotStarted = "not_started"
)

// DataMappingItem describes one validated deploy-time file or directory mapping entry.
type DataMappingItem struct {
	Kind          string // "file" | "directory"
	RawMapping    string // "<local_source>:<remote_relative_target>"
	LocalSource   string // POSIX path (relative to SourceRoot or absolute)
	RemoteRelPath string // POSIX path relative to WorkloadDir
	RemoteAbsPath string // <WorkloadDir>/<RemoteRelPath>
}

// SyncDataMappingsRequest holds parameters for two-phase workload data mapping sync.
type SyncDataMappingsRequest struct {
	Target      remote.Target
	ManagedRoot string
	Slug        string
	WorkloadDir string
	TaskID      string
	RunUser     string
	SourceRoot  string
	Mappings    []DataMappingItem
	Output      io.Writer

	// OnEnteringApply runs after Stage 1 passes and before any official remote target
	// is mutated. Callers use it to atomically set remote_touched = 1 and initialize
	// task_mapping_results rows.
	OnEnteringApply func(ctx context.Context) error

	// OnTargetState runs immediately before writing a target ("unknown") and
	// immediately after receiving explicit remote confirmation ("confirmed").
	OnTargetState func(ctx context.Context, targetPath string, state string) error
}

// SyncDataMappingsResult reports the failing stage (empty on success) and per-target results.
type SyncDataMappingsResult struct {
	Stage   string            // "" | "prepare" | "sync"
	Results map[string]string // targetPath -> "confirmed" | "unknown" | "not_started"
}

type stagedFile struct {
	StageName  string // flat name inside stageDir, e.g. "f0"
	LocalPath  string // backend host path opened for streaming upload
	RelPath    string // relative path inside directory target (empty for file target)
	TargetPath string // validated remote absolute target path for error reporting
	Mode       string // 4-digit octal POSIX permission string, e.g. "0640"
	SHA256     string
	Size       int64
}

type stagedDir struct {
	RelPath string // relative path inside directory target (empty for target root itself)
	Mode    string // 4-digit octal POSIX permission string, e.g. "0755"
}

type stagedTargetPlan struct {
	Seq      int
	Item     DataMappingItem
	RootMode string       // directory root mode when Kind == "directory"
	Dirs     []stagedDir  // sorted shallow-to-deep relative subdirs (includes empty dirs)
	Files    []stagedFile // regular files to place (1 entry for Kind == "file")
}

type syncPrivilege struct {
	loginUID  int
	loginUser string
	needSudo  bool
}

// SyncDataMappings executes the two-phase data mapping synchronization contract defined
// in docs/spec/remote-runtime-spec.md §3.5.
func (d *remoteDriver) SyncDataMappings(ctx context.Context, req SyncDataMappingsRequest) (SyncDataMappingsResult, error) {
	result := SyncDataMappingsResult{
		Results: make(map[string]string, len(req.Mappings)),
	}
	for _, m := range req.Mappings {
		if m.RemoteAbsPath != "" {
			result.Results[m.RemoteAbsPath] = mappingResultNotStarted
		}
	}
	if len(req.Mappings) == 0 {
		return result, nil
	}

	if ctx == nil {
		ctx = context.Background()
	}
	if err := d.requireExecAndUploaderCommon(); err != nil {
		result.Stage = mappingStagePrepare
		return result, err
	}

	ns, err := ValidateNamespace(req.ManagedRoot, req.Slug, "", req.WorkloadDir)
	if err != nil {
		result.Stage = mappingStagePrepare
		return result, err
	}
	taskID, err := validateTaskID(req.TaskID)
	if err != nil {
		result.Stage = mappingStagePrepare
		return result, err
	}
	runUser, err := validateRunUser(req.RunUser)
	if err != nil {
		result.Stage = mappingStagePrepare
		return result, err
	}

	// Defense-in-depth validation of every mapping target before reading local disk or contacting remote host.
	for i, item := range req.Mappings {
		if err := validateDriverMappingItem(item, ns.WorkloadDir, i); err != nil {
			result.Stage = mappingStagePrepare
			return result, err
		}
	}

	// Stage 1A: Scan all backend local sources completely (following symlinks, blocking cycles/dangling/special files).
	writeOutputLine(req.Output, fmt.Sprintf("[sync] preparing %d data mapping target(s)", len(req.Mappings)))
	sourceRoot, err := resolveSourceRoot(req.SourceRoot)
	if err != nil {
		result.Stage = mappingStagePrepare
		return result, err
	}
	plans, allFiles, err := scanLocalMappingSources(sourceRoot, req.Mappings)
	if err != nil {
		result.Stage = mappingStagePrepare
		return result, err
	}

	// Stage 1B: Probe remote privileges and verify /tmp trust BEFORE creating staging dir or uploading any sensitive data.
	priv, err := d.probeSyncPrivilegeWithOptions(ctx, req.Target, runUser, true)
	if err != nil {
		result.Stage = mappingStagePrepare
		return result, err
	}

	stageDir, err := d.newStageDir(taskID)
	if err != nil {
		result.Stage = mappingStagePrepare
		return result, err
	}
	if err := d.createMappingStageDir(ctx, req.Target, stageDir, req.Output); err != nil {
		result.Stage = mappingStagePrepare
		return result, err
	}
	defer d.cleanupStageDir(ctx, req.Target, stageDir, req.Output)

	// Stage 1C: Stream all local files and manifests into the private remote staging directory.
	writeOutputLine(req.Output, fmt.Sprintf("[sync] uploading %d file(s) to remote staging area", len(allFiles)))
	manifestDigest, err := d.uploadStagedBatch(ctx, req.Target, stageDir, plans, allFiles)
	if err != nil {
		result.Stage = mappingStagePrepare
		return result, err
	}

	// Stage 1D: Run single remote Stage 1 verification script (checksums, run_user, path safety, mountinfo).
	writeOutputLine(req.Output, "[sync] verifying staged checksums and remote target paths")
	if err := d.verifyRemoteStage1(ctx, req.Target, priv, ns.WorkloadDir, stageDir, runUser, manifestDigest, plans); err != nil {
		result.Stage = mappingStagePrepare
		return result, err
	}

	// Transition boundary: Stage 1 succeeded completely; inform caller before modifying any official target.
	if req.OnEnteringApply != nil {
		if err := req.OnEnteringApply(ctx); err != nil {
			result.Stage = mappingStagePrepare
			return result, err
		}
	}

	// Stage 2: Apply each official target sequentially with explicit per-target state transitions.
	for _, plan := range plans {
		targetPath := plan.Item.RemoteAbsPath
		result.Results[targetPath] = mappingResultUnknown
		if req.OnTargetState != nil {
			if err := req.OnTargetState(ctx, targetPath, mappingResultUnknown); err != nil {
				result.Stage = mappingStageSync
				return result, err
			}
		}

		writeOutputLine(req.Output, fmt.Sprintf("[sync] applying %s target %s", plan.Item.Kind, targetPath))
		if err := d.applyRemoteTarget(ctx, req.Target, priv, ns.WorkloadDir, stageDir, runUser, plan); err != nil {
			result.Stage = mappingStageSync
			return result, err
		}

		result.Results[targetPath] = mappingResultConfirmed
		if req.OnTargetState != nil {
			if err := req.OnTargetState(ctx, targetPath, mappingResultConfirmed); err != nil {
				result.Stage = mappingStageSync
				return result, err
			}
		}
	}

	writeOutputLine(req.Output, fmt.Sprintf("[sync] confirmed %d data mapping target(s)", len(plans)))
	return result, nil
}

// CheckWorkloadDirEmpty verifies that workloadDir does not exist or is completely empty
// before a fresh first-time deploy enters remote mutation. If any residual files/directories
// exist, it returns 409 CONFLICT with details.reason = "namespace_residuals_exist" and paths[].
func (d *remoteDriver) CheckWorkloadDirEmpty(
	ctx context.Context,
	target remote.Target,
	managedRoot string,
	slug string,
	workloadDir string,
) error {
	if ctx == nil {
		ctx = context.Background()
	}
	if d == nil || d.exec == nil {
		return apperr.New(http.StatusInternalServerError, apperr.CodeInternalError, "remote executor is not configured", nil)
	}
	ns, err := ValidateNamespace(managedRoot, slug, "", workloadDir)
	if err != nil {
		return err
	}

	needSudo := target.UseSudo && target.Username != "root"
	// Never pipe find into sort in POSIX sh (which hides find's non-zero exit code);
	// verify ancestor traversal first so EACCES cannot make [ ! -e "$wd" ] look absent.
	script := `set -eu
# STACKPIER_CHECK_DIR_EMPTY
wd=$1
cur=""
parent=${wd%/*}
if [ -n "$parent" ]; then
  if [ "${IFS+set}" = set ]; then OLDIFS=$IFS; else unset OLDIFS; fi
  set -f
  IFS=/
  for seg in ${parent#/}; do
    cur="$cur/$seg"
    if [ -L "$cur" ]; then
      printf 'STACKPIER_DIR_RESIDUAL|%s\n' "$wd"
      exit 0
    fi
    if [ -e "$cur" ]; then
      [ -d "$cur" ] || { printf 'not a directory: %s\n' "$cur" >&2; exit 1; }
      [ -x "$cur" ] || { printf 'permission denied: %s\n' "$cur" >&2; exit 1; }
    else
      break
    fi
  done
  if [ "${OLDIFS+set}" = set ]; then IFS=$OLDIFS; else unset IFS; fi
  set +f
fi
if [ ! -e "$wd" ] && [ ! -L "$wd" ]; then
  printf 'STACKPIER_DIR_EMPTY\n'
  exit 0
fi
if [ -L "$wd" ] || [ ! -d "$wd" ]; then
  printf 'STACKPIER_DIR_RESIDUAL|%s\n' "$wd"
  exit 0
fi
list=$(find -P "$wd" -mindepth 1 -maxdepth 1 -exec sh -c '
  wd=$1
  shift
  for entry do
    case "$entry" in
      *[[:cntrl:]]*) printf "STACKPIER_DIR_RESIDUAL|%s\n" "$wd" ;;
      *) printf "STACKPIER_DIR_RESIDUAL|%s\n" "$entry" ;;
    esac
  done
' sh "$wd" {} +)
if [ -z "$list" ]; then
  printf 'STACKPIER_DIR_EMPTY\n'
  exit 0
fi
printf '%s\n' "$list"
`
	cmd := cLocaleCompoundCmd(sudoPrefix(needSudo) + "sh -c " + ShellQuote(script) + " sh " + ShellQuote(ns.WorkloadDir))
	res, err := d.exec.Exec(ctx, target, cmd)
	if err != nil {
		return mappingRemoteError(err)
	}
	if res.ExitCode != 0 {
		combined := res.Stderr + "\n" + res.Stdout
		if isHostPermissionDeniedOutput(combined) {
			return permissionDeniedError("root_or_passwordless_sudo", "remote permission denied while checking workload directory residuals")
		}
		return commandFailedError("check workload directory empty", res.ExitCode, "")
	}

	if hasExactReceipt(res.Stdout, "STACKPIER_DIR_EMPTY") {
		return nil
	}

	var residuals []string
	for _, rawLine := range strings.Split(res.Stdout, "\n") {
		line := strings.TrimSuffix(rawLine, "\r")
		if line == "" {
			continue
		}
		p, ok := strings.CutPrefix(line, "STACKPIER_DIR_RESIDUAL|")
		if !ok {
			return commandFailedError("check workload directory empty", 1, "")
		}
		if p == "" || containsControlChar(p) || path.Clean(p) != p || (p != ns.WorkloadDir && path.Dir(p) != ns.WorkloadDir) {
			p = ns.WorkloadDir
		}
		residuals = append(residuals, p)
	}
	if len(residuals) > 0 {
		sort.Strings(residuals)
		residuals = slices.Compact(residuals)
		return apperr.New(
			http.StatusConflict,
			apperr.CodeConflict,
			"remote workload directory is not empty; clean residual files before first deploy",
			map[string]any{
				"reason": "namespace_residuals_exist",
				"paths":  residuals,
			},
		)
	}
	return commandFailedError("check workload directory empty", 1, "")
}

func (d *remoteDriver) requireExecAndUploaderCommon() error {
	if d == nil || d.exec == nil {
		return apperr.New(http.StatusInternalServerError, apperr.CodeInternalError, "remote executor is not configured", nil)
	}
	if d.uploader == nil {
		return apperr.New(http.StatusInternalServerError, apperr.CodeInternalError, "remote uploader is not configured", nil)
	}
	return nil
}

func validateDriverMappingItem(item DataMappingItem, workloadDir string, idx int) error {
	field := fmt.Sprintf("data_mappings[%d]", idx)
	if item.Kind != "file" && item.Kind != "directory" {
		return validationError(field, "invalid_kind", "mapping kind must be file or directory")
	}
	if item.LocalSource == "" || containsControlChar(item.LocalSource) || strings.ContainsRune(item.LocalSource, '\\') {
		return validationError(field, "invalid_source", "mapping local source path is invalid")
	}
	if item.RemoteRelPath == "" || strings.HasPrefix(item.RemoteRelPath, "/") || containsControlChar(item.RemoteRelPath) || strings.ContainsRune(item.RemoteRelPath, '\\') {
		return validationError(field, "invalid_target", "mapping remote relative target path is invalid")
	}
	for _, seg := range strings.Split(item.RemoteRelPath, "/") {
		if seg == "" || seg == "." || seg == ".." {
			return validationError(field, "path_traversal", "mapping remote target contains invalid path segment")
		}
	}
	wantAbs := path.Join(workloadDir, item.RemoteRelPath)
	if item.RemoteAbsPath != wantAbs || !strings.HasPrefix(wantAbs, workloadDir+"/") {
		return validationError(field, "path_traversal", "mapping remote target escapes managed workload directory")
	}
	return nil
}

func resolveSourceRoot(override string) (string, error) {
	if strings.TrimSpace(override) != "" {
		return filepath.Clean(override), nil
	}
	exe, err := os.Executable()
	if err != nil {
		return "", apperr.New(http.StatusInternalServerError, apperr.CodeInternalError, "failed to resolve executable directory for data mappings", nil)
	}
	return filepath.Dir(exe), nil
}

func resolveLocalSourcePath(sourceRoot, localSource string) string {
	if strings.HasPrefix(localSource, "/") {
		return filepath.FromSlash(localSource)
	}
	return filepath.Join(sourceRoot, filepath.FromSlash(localSource))
}

func scanLocalMappingSources(sourceRoot string, items []DataMappingItem) ([]stagedTargetPlan, []stagedFile, error) {
	plans := make([]stagedTargetPlan, 0, len(items))
	var allFiles []stagedFile
	nextFileIdx := 0

	for seq, item := range items {
		localPath := resolveLocalSourcePath(sourceRoot, item.LocalSource)
		info, err := os.Stat(localPath)
		if err != nil {
			return nil, nil, mappingPrepareError("source_unavailable", item.RemoteAbsPath, fmt.Sprintf("local source for %q is unavailable or broken symlink", item.RemoteAbsPath))
		}

		plan := stagedTargetPlan{
			Seq:  seq,
			Item: item,
		}

		switch item.Kind {
		case "file":
			if !info.Mode().IsRegular() {
				return nil, nil, mappingPrepareError("invalid_source_type", item.RemoteAbsPath, fmt.Sprintf("local source for file mapping %q is not a regular file", item.RemoteAbsPath))
			}
			digest, size, err := hashLocalRegularFile(localPath)
			if err != nil {
				return nil, nil, mappingPrepareError("source_unreadable", item.RemoteAbsPath, fmt.Sprintf("local source for file mapping %q cannot be read", item.RemoteAbsPath))
			}
			sf := stagedFile{
				StageName:  fmt.Sprintf("f%d", nextFileIdx),
				LocalPath:  localPath,
				TargetPath: item.RemoteAbsPath,
				Mode:       formatPOSIXMode(info.Mode().Perm()),
				SHA256:     digest,
				Size:       size,
			}
			nextFileIdx++
			plan.Files = []stagedFile{sf}
			allFiles = append(allFiles, sf)

		case "directory":
			if !info.IsDir() {
				return nil, nil, mappingPrepareError("invalid_source_type", item.RemoteAbsPath, fmt.Sprintf("local source for directory mapping %q is not a directory", item.RemoteAbsPath))
			}
			plan.RootMode = formatPOSIXMode(info.Mode().Perm())
			ancestors := []os.FileInfo{info}
			if err := scanLocalDirectoryTree(localPath, "", ancestors, &plan, &allFiles, &nextFileIdx); err != nil {
				return nil, nil, err
			}
		}

		plans = append(plans, plan)
	}

	return plans, allFiles, nil
}

func scanLocalDirectoryTree(
	absDir string,
	relPrefix string,
	ancestors []os.FileInfo,
	plan *stagedTargetPlan,
	allFiles *[]stagedFile,
	nextFileIdx *int,
) error {
	entries, err := os.ReadDir(absDir)
	if err != nil {
		return mappingPrepareError("source_unreadable", plan.Item.RemoteAbsPath, fmt.Sprintf("local directory source for %q could not be read completely", plan.Item.RemoteAbsPath))
	}
	sort.Slice(entries, func(i, j int) bool {
		return entries[i].Name() < entries[j].Name()
	})

	for _, entry := range entries {
		name := entry.Name()
		if name == "" || name == "." || name == ".." || containsControlChar(name) || strings.ContainsRune(name, '/') {
			return mappingPrepareError("invalid_source_name", plan.Item.RemoteAbsPath, fmt.Sprintf("local directory source for %q contains unsupported filename characters", plan.Item.RemoteAbsPath))
		}
		childAbs := filepath.Join(absDir, name)
		childRel := name
		if relPrefix != "" {
			childRel = relPrefix + "/" + name
		}

		// os.Stat follows symlinks; dangling symlinks and OS-level ELOOP fail here.
		childInfo, err := os.Stat(childAbs)
		if err != nil {
			return mappingPrepareError("source_unavailable", plan.Item.RemoteAbsPath, fmt.Sprintf("local source entry %q under %q is unreadable or a broken symlink", childRel, plan.Item.RemoteAbsPath))
		}

		switch {
		case childInfo.IsDir():
			for _, anc := range ancestors {
				if os.SameFile(anc, childInfo) {
					return mappingPrepareError("symlink_loop", plan.Item.RemoteAbsPath, fmt.Sprintf("cyclic symlink detected in local directory source for %q at %q", plan.Item.RemoteAbsPath, childRel))
				}
			}
			plan.Dirs = append(plan.Dirs, stagedDir{
				RelPath: childRel,
				Mode:    formatPOSIXMode(childInfo.Mode().Perm()),
			})
			if err := scanLocalDirectoryTree(childAbs, childRel, append(ancestors, childInfo), plan, allFiles, nextFileIdx); err != nil {
				return err
			}

		case childInfo.Mode().IsRegular():
			digest, size, err := hashLocalRegularFile(childAbs)
			if err != nil {
				return mappingPrepareError("source_unreadable", plan.Item.RemoteAbsPath, fmt.Sprintf("local source file %q under %q cannot be read", childRel, plan.Item.RemoteAbsPath))
			}
			sf := stagedFile{
				StageName:  fmt.Sprintf("f%d", *nextFileIdx),
				LocalPath:  childAbs,
				RelPath:    childRel,
				TargetPath: plan.Item.RemoteAbsPath,
				Mode:       formatPOSIXMode(childInfo.Mode().Perm()),
				SHA256:     digest,
				Size:       size,
			}
			*nextFileIdx++
			plan.Files = append(plan.Files, sf)
			*allFiles = append(*allFiles, sf)

		default:
			return mappingPrepareError("unsupported_file_type", plan.Item.RemoteAbsPath, fmt.Sprintf("local source entry %q under %q is a special file (FIFO/socket/device) and cannot be synced", childRel, plan.Item.RemoteAbsPath))
		}
	}

	return nil
}

func hashLocalRegularFile(localPath string) (string, int64, error) {
	f, err := os.Open(localPath)
	if err != nil {
		return "", 0, err
	}
	defer func() {
		_ = f.Close()
	}()
	h := sha256.New()
	n, err := io.Copy(h, f)
	if err != nil {
		return "", 0, err
	}
	return hex.EncodeToString(h.Sum(nil)), n, nil
}

func formatPOSIXMode(perm os.FileMode) string {
	return fmt.Sprintf("%04o", perm&0o777)
}

func mappingPrepareError(reason, targetPath, message string) *apperr.AppError {
	details := map[string]any{
		"reason": reason,
		"stage":  mappingStagePrepare,
	}
	if targetPath != "" {
		details["paths"] = []string{targetPath}
	}
	return apperr.New(http.StatusBadRequest, apperr.CodeValidationError, message, details)
}

func (d *remoteDriver) probeSyncPrivilege(ctx context.Context, target remote.Target, runUser string) (syncPrivilege, error) {
	return d.probeSyncPrivilegeWithOptions(ctx, target, runUser, false)
}

func (d *remoteDriver) probeSyncPrivilegeWithOptions(ctx context.Context, target remote.Target, runUser string, checkTmp bool) (syncPrivilege, error) {
	script := "set -eu\n# STACKPIER_SYNC_PROBE\n"
	if checkTmp {
		script += `[ ! -L /tmp ] && [ -d /tmp ] && [ -k /tmp ] || { printf 'STACKPIER_STAGE1_ERR|unsafe_tmp|/tmp\n'; exit 1; }
tmp_uid=$(stat -c %u -- /tmp) || { printf 'STACKPIER_STAGE1_ERR|stat_failed|/tmp\n'; exit 1; }
[ "$tmp_uid" = 0 ] || { printf 'STACKPIER_STAGE1_ERR|unsafe_tmp|/tmp\n'; exit 1; }
`
	}
	script += "printf 'UID=%s\\nUSER=%s\\n' \"$(id -u)\" \"$(id -un)\"\n"
	if target.UseSudo {
		script += `if [ "$(id -u)" != 0 ]; then
  if sudo -n true 2>/dev/null; then
    printf 'SUDO_OK=true\n'
  else
    printf 'SUDO_OK=false\n'
  fi
else
  printf 'SUDO_OK=true\n'
fi
`
	} else {
		script += `printf 'SUDO_OK=false\n'
`
	}

	res, err := d.exec.Exec(ctx, target, cLocaleCompoundCmd("sh -c "+ShellQuote(script)))
	if err != nil {
		return syncPrivilege{}, mappingRemoteError(err)
	}
	if res.ExitCode != 0 {
		if isHostPermissionDeniedOutput(res.Stderr) {
			return syncPrivilege{}, permissionDeniedError("root_or_passwordless_sudo", "remote permission denied while probing sync privileges")
		}
		if checkTmp {
			if appErr := parseStage1RemoteError(res.Stdout, "", "", "", nil); appErr != nil {
				return syncPrivilege{}, appErr
			}
		}
		combined := res.Stderr + "\n" + res.Stdout
		if isHostPermissionDeniedOutput(combined) {
			return syncPrivilege{}, permissionDeniedError("root_or_passwordless_sudo", "remote permission denied while probing sync privileges")
		}
		return syncPrivilege{}, commandFailedError("probe remote sync privileges", res.ExitCode, "")
	}

	priv := syncPrivilege{loginUID: -1}
	sudoOK := false
	for _, rawLine := range strings.Split(res.Stdout, "\n") {
		line := strings.TrimSuffix(rawLine, "\r")
		k, v, ok := strings.Cut(line, "=")
		if !ok {
			continue
		}
		switch k {
		case "UID":
			if parsed, convErr := strconv.Atoi(strings.TrimSpace(v)); convErr == nil {
				priv.loginUID = parsed
			}
		case "USER":
			priv.loginUser = strings.TrimSpace(v)
		case "SUDO_OK":
			sudoOK = strings.TrimSpace(v) == "true"
		}
	}
	if priv.loginUID < 0 {
		return syncPrivilege{}, commandFailedError("probe remote sync privileges", 1, "")
	}

	if priv.loginUID == 0 {
		priv.needSudo = false
		return priv, nil
	}
	if target.UseSudo {
		if !sudoOK {
			return syncPrivilege{}, permissionDeniedError("root_or_passwordless_sudo", "passwordless sudo (-n) is required for data mapping sync")
		}
		priv.needSudo = true
		return priv, nil
	}
	if runUser != "" && runUser != priv.loginUser {
		return syncPrivilege{}, permissionDeniedError("root_or_passwordless_sudo", "changing data mapping ownership to run_user requires root or passwordless sudo")
	}
	return priv, nil
}

func (d *remoteDriver) createMappingStageDir(ctx context.Context, target remote.Target, stageDir string, output io.Writer) error {
	const tmpCheck = `[ ! -L /tmp ] && [ -d /tmp ] && [ -k /tmp ] && [ "$(stat -c %u -- /tmp)" = 0 ] || { printf 'STACKPIER_STAGE1_ERR|unsafe_tmp|/tmp\n'; exit 1; }; `
	var unsafeTmp bool
	err := d.createStageDirUsing(ctx, target, stageDir, output, func(cmd string) (string, int, error) {
		checkedCmd := tmpCheck + cmd
		if rest, ok := strings.CutPrefix(cmd, "export LC_ALL=C; "); ok {
			checkedCmd = "export LC_ALL=C; " + tmpCheck + rest
		}
		res, execErr := d.exec.Exec(ctx, target, checkedCmd)
		if execErr != nil {
			return "", 0, mappingRemoteError(execErr)
		}
		if res.ExitCode != 0 && !isHostPermissionDeniedOutput(res.Stderr) && strings.Contains(res.Stdout, "STACKPIER_STAGE1_ERR|unsafe_tmp|/tmp") {
			unsafeTmp = true
		}
		return res.Stderr + "\n" + res.Stdout, res.ExitCode, nil
	})
	if err != nil {
		if unsafeTmp {
			return mappingPrepareError("unsafe_tmp", "/tmp", `data mapping Stage 1 check rejected "/tmp" (unsafe_tmp)`)
		}
		return err
	}
	return nil
}

func (d *remoteDriver) uploadMappingFile(ctx context.Context, target remote.Target, remotePath string, src io.Reader) error {
	if err := d.uploader.Upload(ctx, target, remotePath, src); err != nil {
		if isHostPermissionDeniedOutput(err.Error()) {
			return permissionDeniedError("root_or_passwordless_sudo", "remote permission denied while uploading staged mapping data")
		}
		return mappingRemoteError(err)
	}
	return nil
}

func (d *remoteDriver) uploadStagedBatch(
	ctx context.Context,
	target remote.Target,
	stageDir string,
	plans []stagedTargetPlan,
	allFiles []stagedFile,
) (string, error) {
	var shaManifest strings.Builder
	for _, sf := range allFiles {
		if err := d.uploadLocalFileVerified(ctx, target, path.Join(stageDir, sf.StageName), sf); err != nil {
			return "", err
		}
		fmt.Fprintf(&shaManifest, "%s  %s\n", sf.SHA256, sf.StageName)
	}

	putManifest := func(name, content string) error {
		sum := sha256.Sum256([]byte(content))
		fmt.Fprintf(&shaManifest, "%x  %s\n", sum, name)
		return d.uploadMappingFile(ctx, target, path.Join(stageDir, name), strings.NewReader(content))
	}

	// Upload per-directory manifests so Stage 2 script size stays O(1) regardless of entry count
	// and every manifest (including empty-directory batches with zero regular files) is covered by sha256sums.
	for _, plan := range plans {
		if plan.Item.Kind != "directory" {
			continue
		}
		var keepDirs, keepFiles, dirModes, filesPlan strings.Builder
		for _, dir := range plan.Dirs {
			keepDirs.WriteString(dir.RelPath)
			keepDirs.WriteByte('\n')
		}
		for i := len(plan.Dirs) - 1; i >= 0; i-- {
			fmt.Fprintf(&dirModes, "%s\t%s\n", plan.Dirs[i].Mode, plan.Dirs[i].RelPath)
		}
		for _, f := range plan.Files {
			keepFiles.WriteString(f.RelPath)
			keepFiles.WriteByte('\n')
			fmt.Fprintf(&filesPlan, "%s\t%s\t%s\n", f.StageName, f.Mode, f.RelPath)
		}
		if err := putManifest(fmt.Sprintf("keep-dirs-%d", plan.Seq), keepDirs.String()); err != nil {
			return "", err
		}
		if err := putManifest(fmt.Sprintf("keep-files-%d", plan.Seq), keepFiles.String()); err != nil {
			return "", err
		}
		if err := putManifest(fmt.Sprintf("dir-modes-%d", plan.Seq), dirModes.String()); err != nil {
			return "", err
		}
		if err := putManifest(fmt.Sprintf("files-plan-%d", plan.Seq), filesPlan.String()); err != nil {
			return "", err
		}
	}

	manifestContent := shaManifest.String()
	if err := d.uploadMappingFile(ctx, target, path.Join(stageDir, "sha256sums"), strings.NewReader(manifestContent)); err != nil {
		return "", err
	}
	manifestSum := sha256.Sum256([]byte(manifestContent))
	return hex.EncodeToString(manifestSum[:]), nil
}

func (d *remoteDriver) uploadLocalFileVerified(ctx context.Context, target remote.Target, remotePath string, sf stagedFile) error {
	f, err := os.Open(sf.LocalPath)
	if err != nil {
		return mappingPrepareError("source_unreadable", sf.TargetPath, "local source file became unreadable during upload")
	}
	defer func() {
		_ = f.Close()
	}()

	h := sha256.New()
	cw := &countingWriter{}
	reader := io.TeeReader(f, io.MultiWriter(h, cw))
	if err := d.uploadMappingFile(ctx, target, remotePath, reader); err != nil {
		return err
	}
	if cw.n != sf.Size || hex.EncodeToString(h.Sum(nil)) != sf.SHA256 {
		return mappingPrepareError("source_changed", sf.TargetPath, "local source file changed while staging; aborting before remote apply")
	}
	return nil
}

type countingWriter struct{ n int64 }

func (c *countingWriter) Write(p []byte) (int, error) {
	c.n += int64(len(p))
	return len(p), nil
}

// mountinfoCheckAwk checks whether any mount point in /proc/self/mountinfo equals target
// or (when checkSubtree=1) sits underneath target/. Octal escapes (\040, \134) are decoded.
const mountinfoCheckAwk = `function unesc(s,    out, i, c, oct) {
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
NF < 10 || $5 !~ /^\// || $0 !~ / - / { exit 2 }
{
  mp = unesc($5)
  if (mp == dir || (subtree == 1 && index(mp, dir "/") == 1)) { exit 3 }
}
END { if (!NR) exit 2 }`

func (d *remoteDriver) verifyRemoteStage1(
	ctx context.Context,
	target remote.Target,
	priv syncPrivilege,
	workloadDir string,
	stageDir string,
	runUser string,
	manifestDigest string,
	plans []stagedTargetPlan,
) error {
	var script strings.Builder
	script.WriteString("set -eu\n# STACKPIER_STAGE1_CHECK\n")
	fmt.Fprintf(&script, "LOGIN_UID=%d\n", priv.loginUID)
	fmt.Fprintf(&script, "WD=%s\n", ShellQuote(workloadDir))
	fmt.Fprintf(&script, "STAGE=%s\n", ShellQuote(stageDir))
	fmt.Fprintf(&script, "RUN_USER=%s\n", ShellQuote(runUser))
	fmt.Fprintf(&script, "MANIFEST_SHA256=%s\n", ShellQuote(manifestDigest))
	script.WriteString(`fail() {
  printf 'STACKPIER_STAGE1_ERR|%s|%s\n' "$1" "$2"
  exit 1
}
check_ancestor_dir() {
  if [ "$1" != / ]; then
    parent=${1%/*}
    check_ancestor_dir "${parent:-/}"
  fi
  [ ! -L "$1" ] || fail unsafe_symlink "$1"
  if [ -e "$1" ]; then
    [ -d "$1" ] || fail not_a_directory "$1"
    meta=$(stat -c '%u:%a' -- "$1") || fail stat_failed "$1"
    owner=${meta%%:*}
    mode=${meta#*:}
    { [ "$owner" = 0 ] || [ "$owner" = "$LOGIN_UID" ]; } || fail unsafe_owner "$1"
    [ $((0$mode & 022)) -eq 0 ] || fail unsafe_permissions "$1"
  fi
}
check_rel_parents() {
  case "$1" in
    */*)
      (
        cur=$WD
        rest=${1%/*}
        set -f
        IFS=/
        for seg in $rest; do
          cur="$cur/$seg"
          [ ! -L "$cur" ] || fail unsafe_symlink "$cur"
          if [ -e "$cur" ]; then
            [ -d "$cur" ] || fail not_a_directory "$cur"
          fi
        done
      )
      ;;
  esac
}
check_mount_path() {
  target_p=$1
  subtree=$2
  set +e
  awk -v dir="$target_p" -v subtree="$subtree" ` + ShellQuote(mountinfoCheckAwk) + ` /proc/self/mountinfo
  rc=$?
  set -e
  if [ "$rc" -eq 3 ]; then
    fail unsafe_mount "$target_p"
  elif [ "$rc" -ne 0 ]; then
    fail mountinfo_unverifiable "$target_p"
  fi
}
# 1. Verify /tmp, private stage directory ownership/mode, and full manifest + payload checksums
[ ! -L /tmp ] && [ -d /tmp ] && [ -k /tmp ] || fail unsafe_tmp /tmp
tmp_uid=$(stat -c %u -- /tmp) || fail stat_failed /tmp
[ "$tmp_uid" = 0 ] || fail unsafe_tmp /tmp
[ ! -L "$STAGE" ] && [ -d "$STAGE" ] || fail invalid_stage "$STAGE"
stage_meta=$(stat -c '%u:%a' -- "$STAGE") || fail stat_failed "$STAGE"
stage_owner=${stage_meta%%:*}
stage_mode=${stage_meta#*:}
[ "$stage_owner" = "$LOGIN_UID" ] && [ $((0$stage_mode)) -eq $((0700)) ] || fail invalid_stage "$STAGE"
[ ! -L "$STAGE/sha256sums" ] && [ -f "$STAGE/sha256sums" ] || fail checksum_mismatch "$STAGE"
got_manifest=$(cd "$STAGE" && sha256sum sha256sums) || fail checksum_mismatch "$STAGE"
[ "${got_manifest%% *}" = "$MANIFEST_SHA256" ] || fail checksum_mismatch "$STAGE"
(cd "$STAGE" && sha256sum -c sha256sums >/dev/null 2>&1) || fail checksum_mismatch "$STAGE"
# 2. Verify run_user exists when configured
if [ -n "$RUN_USER" ]; then
  id -u -- "$RUN_USER" >/dev/null 2>&1 || fail unknown_run_user "$RUN_USER"
fi
# 3. Verify ancestor trust chain through workload directory
check_ancestor_dir "$WD"
`)

	for _, plan := range plans {
		dst := ShellQuote(plan.Item.RemoteAbsPath)
		rel := ShellQuote(plan.Item.RemoteRelPath)
		fmt.Fprintf(&script, "check_rel_parents %s\n", rel)
		if plan.Item.Kind == "file" {
			fmt.Fprintf(&script, `dst=%s
[ ! -L "$dst" ] || fail unsafe_symlink "$dst"
if [ -e "$dst" ]; then
  [ -f "$dst" ] || fail target_type_mismatch "$dst"
  links=$(stat -c %%h -- "$dst") || fail stat_failed "$dst"
  [ "$links" = 1 ] || fail unsafe_hardlink "$dst"
  if [ -e "$WD/.env" ] && [ "$dst" -ef "$WD/.env" ]; then fail managed_path_conflict "$dst"; fi
  if [ -e "$WD/compose.yaml" ] && [ "$dst" -ef "$WD/compose.yaml" ]; then fail managed_path_conflict "$dst"; fi
fi
check_mount_path "$dst" 0
`, dst)
		} else {
			fmt.Fprintf(&script, `dst=%s
[ ! -L "$dst" ] || fail unsafe_symlink "$dst"
if [ -e "$dst" ]; then
  [ -d "$dst" ] || fail target_type_mismatch "$dst"
  check_mount_path "$dst" 1
  bad=$(find -P "$dst" \( -type l -o -type p -o -type s -o -type b -o -type c \) -print -quit) || fail remote_scan_failed "$dst"
  if [ -n "$bad" ]; then
    fail unsafe_remote_entry "$dst"
  fi
else
  check_mount_path "$dst" 1
fi
`, dst)
		}
	}
	script.WriteString("printf 'STACKPIER_STAGE1_OK\\n'\n")

	cmd := cLocaleCompoundCmd(sudoPrefix(priv.needSudo) + "sh -c " + ShellQuote(script.String()))
	res, err := d.exec.Exec(ctx, target, cmd)
	if err != nil {
		return mappingRemoteError(err)
	}
	if res.ExitCode != 0 {
		if isHostPermissionDeniedOutput(res.Stderr) {
			return permissionDeniedError("root_or_passwordless_sudo", "remote permission denied during data mapping verification")
		}
		if appErr := parseStage1RemoteError(res.Stdout, workloadDir, stageDir, runUser, plans); appErr != nil {
			return appErr
		}
		combined := res.Stderr + "\n" + res.Stdout
		if isHostPermissionDeniedOutput(combined) {
			return permissionDeniedError("root_or_passwordless_sudo", "remote permission denied during data mapping verification")
		}
		return commandFailedError("verify remote data mapping targets", res.ExitCode, "")
	}
	if !hasExactReceipt(res.Stdout, "STACKPIER_STAGE1_OK") {
		return commandFailedError("verify remote data mapping targets", 1, "")
	}
	return nil
}

var allowedStage1Reasons = map[string]struct{}{
	"unsafe_tmp":             {},
	"invalid_stage":          {},
	"checksum_mismatch":      {},
	"unknown_run_user":       {},
	"unsafe_symlink":         {},
	"symlink_target":         {},
	"not_a_directory":        {},
	"stat_failed":            {},
	"unsafe_owner":           {},
	"unsafe_permissions":     {},
	"target_type_mismatch":   {},
	"unsafe_hardlink":        {},
	"managed_path_conflict":  {},
	"unsafe_mount":           {},
	"mountinfo_unverifiable": {},
	"remote_scan_failed":     {},
	"unsafe_remote_entry":    {},
}

func buildStage1AllowedPaths(workloadDir, stageDir, runUser string, plans []stagedTargetPlan) map[string]struct{} {
	allowed := map[string]struct{}{
		"/tmp": {},
	}
	if stageDir != "" {
		allowed[stageDir] = struct{}{}
	}
	if runUser != "" {
		allowed[runUser] = struct{}{}
	}
	for cur := workloadDir; cur != ""; {
		allowed[cur] = struct{}{}
		if cur == "/" {
			break
		}
		next := path.Dir(cur)
		if next == cur {
			break
		}
		cur = next
	}
	for _, plan := range plans {
		for cur := plan.Item.RemoteAbsPath; cur != ""; {
			allowed[cur] = struct{}{}
			if cur == workloadDir || cur == "/" {
				break
			}
			next := path.Dir(cur)
			if next == cur {
				break
			}
			cur = next
		}
	}
	return allowed
}

func parseStage1RemoteError(stdout, workloadDir, stageDir, runUser string, plans []stagedTargetPlan) *apperr.AppError {
	allowedPaths := buildStage1AllowedPaths(workloadDir, stageDir, runUser, plans)
	for _, rawLine := range strings.Split(stdout, "\n") {
		line := strings.TrimSuffix(rawLine, "\r")
		rest, ok := strings.CutPrefix(line, "STACKPIER_STAGE1_ERR|")
		if !ok {
			continue
		}
		reason, errPath, _ := strings.Cut(rest, "|")
		if _, ok := allowedStage1Reasons[reason]; !ok {
			reason = "remote_preflight_failed"
		}
		if _, ok := allowedPaths[errPath]; !ok {
			return mappingPrepareError(reason, "", fmt.Sprintf("data mapping Stage 1 check failed (%s)", reason))
		}
		return mappingPrepareError(reason, errPath, fmt.Sprintf("data mapping Stage 1 check rejected %q (%s)", errPath, reason))
	}
	return nil
}

// dirPruneHelper runs under find -P "$DST" -mindepth 1 -depth -exec sh -c ... {} +.
// Passing paths as OS argv elements prevents newline/whitespace splitting, and every
// grep lookup explicitly distinguishes not-found (1) from read/IO errors (>=2) so a
// missing or unreadable manifest aborts immediately without deleting remote entries.
const dirPruneHelper = `set -eu
dst=$1
keep_dirs=$2
keep_files=$3
abort_file=$4
shift 4
[ ! -e "$abort_file" ] || exit 1
[ ! -L "$keep_dirs" ] && [ -f "$keep_dirs" ] && [ -r "$keep_dirs" ] || { : > "$abort_file" 2>/dev/null || true; exit 2; }
[ ! -L "$keep_files" ] && [ -f "$keep_files" ] && [ -r "$keep_files" ] || { : > "$abort_file" 2>/dev/null || true; exit 2; }
NL='
'
lookup_manifest() {
  case "$1" in
    *"$NL"*) return 1 ;;
  esac
  set +e
  grep -Fxq -e "$1" -- "$2"
  rc=$?
  set -e
  if [ "$rc" -eq 0 ]; then
    return 0
  elif [ "$rc" -eq 1 ]; then
    return 1
  else
    : > "$abort_file" 2>/dev/null || true
    exit "$rc"
  fi
}
for full do
  [ ! -e "$abort_file" ] || exit 1
  case "$full" in
    "$dst"/*) rel=${full#"$dst"/} ;;
    *) : > "$abort_file" 2>/dev/null || true; exit 1 ;;
  esac
  [ -n "$rel" ] || { : > "$abort_file" 2>/dev/null || true; exit 1; }
  if [ -L "$full" ]; then
    : > "$abort_file" 2>/dev/null || true
    exit 1
  fi
  if [ -d "$full" ]; then
    if ! lookup_manifest "$rel" "$keep_dirs"; then
      rmdir -- "$full" || { : > "$abort_file" 2>/dev/null || true; exit 1; }
    fi
  else
    if ! lookup_manifest "$rel" "$keep_files"; then
      rm -f -- "$full" || { : > "$abort_file" 2>/dev/null || true; exit 1; }
    fi
  fi
done
`

func (d *remoteDriver) applyRemoteTarget(
	ctx context.Context,
	target remote.Target,
	priv syncPrivilege,
	workloadDir string,
	stageDir string,
	runUser string,
	plan stagedTargetPlan,
) error {
	randTok, err := d.randHex(8)
	if err != nil {
		return apperr.New(http.StatusInternalServerError, apperr.CodeInternalError, "failed to generate temporary sync token", nil)
	}

	var script strings.Builder
	script.WriteString("set -eu\n# STACKPIER_APPLY_TARGET\n")
	fmt.Fprintf(&script, "WD=%s\n", ShellQuote(workloadDir))
	fmt.Fprintf(&script, "STAGE=%s\n", ShellQuote(stageDir))
	fmt.Fprintf(&script, "DST=%s\n", ShellQuote(plan.Item.RemoteAbsPath))
	fmt.Fprintf(&script, "RUN_USER=%s\n", ShellQuote(runUser))
	fmt.Fprintf(&script, "TMP_TOK=%s\n", ShellQuote(randTok))
	script.WriteString(`RUN_GID=""
if [ -n "$RUN_USER" ]; then
  RUN_GID=$(id -g -- "$RUN_USER")
fi
ensure_parent_dir() {
  [ ! -L "$1" ] || exit 1
  if [ -d "$1" ]; then
    return 0
  fi
  if [ "$1" != / ]; then
    parent_d=${1%/*}
    ensure_parent_dir "${parent_d:-/}"
  fi
  mkdir -- "$1"
  chmod 0755 -- "$1"
}
ensure_parent_dir "$WD"
install_staged_file() {
  src_f=$1
  dst_f=$2
  mode=$3
  [ ! -L "$src_f" ] && [ -f "$src_f" ] || exit 1
  parent_f=${dst_f%/*}
  ensure_parent_dir "$parent_f"
  tmp_f="$parent_f/.stackpier-sync-${TMP_TOK}"
  [ ! -e "$tmp_f" ] && [ ! -L "$tmp_f" ] || exit 1
  trap 'rm -f -- "$tmp_f"' EXIT
  (umask 077 && cp -- "$src_f" "$tmp_f")
  if [ -n "$RUN_USER" ]; then
    chown -- "${RUN_USER}:${RUN_GID}" "$tmp_f"
  fi
  chmod "$mode" -- "$tmp_f"
  mv -Tf -- "$tmp_f" "$dst_f"
  trap - EXIT
}
`)

	if plan.Item.Kind == "file" {
		sf := plan.Files[0]
		fmt.Fprintf(&script, "install_staged_file %s \"$DST\" %s\n",
			ShellQuote(path.Join(stageDir, sf.StageName)),
			ShellQuote(sf.Mode),
		)
	} else {
		keepDirs := ShellQuote(path.Join(stageDir, fmt.Sprintf("keep-dirs-%d", plan.Seq)))
		keepFiles := ShellQuote(path.Join(stageDir, fmt.Sprintf("keep-files-%d", plan.Seq)))
		dirModes := ShellQuote(path.Join(stageDir, fmt.Sprintf("dir-modes-%d", plan.Seq)))
		filesPlan := ShellQuote(path.Join(stageDir, fmt.Sprintf("files-plan-%d", plan.Seq)))
		abortFile := ShellQuote(path.Join(stageDir, ".prune-abort-"+randTok))
		fmt.Fprintf(&script, "KEEP_DIRS=%s\nKEEP_FILES=%s\nDIR_MODES=%s\nFILES_PLAN=%s\nABORT_FILE=%s\nROOT_MODE=%s\nPRUNE_HELPER=%s\n",
			keepDirs, keepFiles, dirModes, filesPlan, abortFile, ShellQuote(plan.RootMode), ShellQuote(dirPruneHelper))
		script.WriteString(`for mf in "$KEEP_DIRS" "$KEEP_FILES" "$DIR_MODES" "$FILES_PLAN"; do
  [ ! -L "$mf" ] && [ -f "$mf" ] && [ -r "$mf" ] || exit 1
done
ensure_parent_dir "$DST"
chmod u+rwx -- "$DST"
find -P "$DST" -type d -exec chmod u+rwx -- {} ';'
find -P "$DST" -mindepth 1 -depth -exec sh -c "$PRUNE_HELPER" sh "$DST" "$KEEP_DIRS" "$KEEP_FILES" "$ABORT_FILE" {} +
[ ! -e "$ABORT_FILE" ] || exit 1
TAB=$(printf '\t')
while IFS= read -r rel; do
  [ -n "$rel" ] || continue
  case "$rel" in
    /*|..|../*|*/..|*/../*) exit 1 ;;
  esac
  ensure_parent_dir "$DST/$rel"
done < "$KEEP_DIRS"
while IFS= read -r line; do
  [ -n "$line" ] || continue
  stage_name=${line%%"$TAB"*}
  rest=${line#*"$TAB"}
  mode=${rest%%"$TAB"*}
  rel=${rest#*"$TAB"}
  [ -n "$stage_name" ] && [ -n "$mode" ] && [ -n "$rel" ] && [ "$line" != "$rest" ] && [ "$rest" != "$rel" ] || exit 1
  case "$stage_name" in
    f[0-9]*)
      case "${stage_name#f}" in
        *[!0-9]*) exit 1 ;;
      esac
      ;;
    *) exit 1 ;;
  esac
  case "$mode" in [0-7][0-7][0-7][0-7]) ;; *) exit 1 ;; esac
  case "$rel" in /*|..|../*|*/..|*/../*) exit 1 ;; esac
  install_staged_file "$STAGE/$stage_name" "$DST/$rel" "$mode"
done < "$FILES_PLAN"
while IFS= read -r line; do
  [ -n "$line" ] || continue
  mode=${line%%"$TAB"*}
  rel=${line#*"$TAB"}
  [ -n "$mode" ] && [ -n "$rel" ] && [ "$line" != "$rel" ] || exit 1
  case "$mode" in [0-7][0-7][0-7][0-7]) ;; *) exit 1 ;; esac
  case "$rel" in /*|..|../*|*/..|*/../*) exit 1 ;; esac
  if [ -n "$RUN_USER" ]; then
    chown -- "${RUN_USER}:${RUN_GID}" "$DST/$rel"
  fi
  chmod "$mode" -- "$DST/$rel"
done < "$DIR_MODES"
if [ -n "$RUN_USER" ]; then
  chown -- "${RUN_USER}:${RUN_GID}" "$DST"
fi
chmod "$ROOT_MODE" -- "$DST"
`)
	}

	script.WriteString("printf 'STACKPIER_TARGET_OK\\n'\n")

	cmd := cLocaleCompoundCmd(sudoPrefix(priv.needSudo) + "sh -c " + ShellQuote(script.String()))
	res, err := d.exec.Exec(ctx, target, cmd)
	if err != nil {
		return mappingRemoteError(err)
	}
	if res.ExitCode != 0 {
		combined := res.Stderr + "\n" + res.Stdout
		if isHostPermissionDeniedOutput(combined) {
			return permissionDeniedError("root_or_passwordless_sudo", "remote permission denied while applying data mapping target")
		}
		return commandFailedError("apply data mapping target "+plan.Item.RemoteAbsPath, res.ExitCode, "")
	}
	if !hasExactReceipt(res.Stdout, "STACKPIER_TARGET_OK") {
		return commandFailedError("apply data mapping target "+plan.Item.RemoteAbsPath, 1, "")
	}
	return nil
}

func hasExactReceipt(stdout, marker string) bool {
	trimmed := strings.TrimSuffix(stdout, "\n")
	trimmed = strings.TrimSuffix(trimmed, "\r")
	return trimmed == marker
}

// mappingRemoteError preserves transport categories and cancellation while stripping
// executor-controlled diagnostic text that might expose host or secret details.
func mappingRemoteError(err error) error {
	if err == nil {
		return nil
	}
	var hostKey *remote.HostKeyMismatchError
	var auth *remote.AuthError
	var timeout *remote.TimeoutError
	var connect *remote.ConnectError
	switch {
	case errors.As(err, &hostKey):
		return apperr.New(http.StatusConflict, apperr.CodeSSHHostKeyMismatch, "ssh host key mismatch", nil)
	case errors.As(err, &auth):
		return apperr.New(http.StatusBadGateway, apperr.CodeSSHAuthFailed, "ssh authentication failed", nil)
	case errors.As(err, &timeout):
		return apperr.New(http.StatusGatewayTimeout, apperr.CodeSSHTimeout, "ssh operation timed out", nil)
	case errors.As(err, &connect):
		return apperr.New(http.StatusBadGateway, apperr.CodeSSHConnectFailed, "ssh connection failed", nil)
	case errors.Is(err, context.DeadlineExceeded):
		return apperr.New(http.StatusGatewayTimeout, apperr.CodeSSHTimeout, "remote operation timed out", nil)
	case errors.Is(err, context.Canceled):
		return context.Canceled
	default:
		return apperr.New(http.StatusInternalServerError, apperr.CodeInternalError, "remote data mapping operation failed", nil)
	}
}
