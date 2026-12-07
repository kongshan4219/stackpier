package driver

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"net/http"
	"os"
	"path"
	"path/filepath"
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
	StageName string // flat name inside stageDir, e.g. "f0"
	LocalPath string // backend host path opened for streaming upload
	RelPath   string // relative path inside directory target (empty for file target)
	Mode      string // 4-digit octal POSIX permission string, e.g. "0640"
	SHA256    string
	Size      int64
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

	// Stage 1B: Probe remote privileges and create private task staging directory.
	priv, err := d.probeSyncPrivilege(ctx, req.Target, runUser)
	if err != nil {
		result.Stage = mappingStagePrepare
		return result, err
	}

	stageDir, err := d.newStageDir(taskID)
	if err != nil {
		result.Stage = mappingStagePrepare
		return result, err
	}
	if err := d.createStageDir(ctx, req.Target, stageDir, req.Output); err != nil {
		result.Stage = mappingStagePrepare
		return result, err
	}
	defer d.cleanupStageDir(ctx, req.Target, stageDir, req.Output)

	// Stage 1C: Stream all local files and manifests into the private remote staging directory.
	writeOutputLine(req.Output, fmt.Sprintf("[sync] uploading %d file(s) to remote staging area", len(allFiles)))
	if err := d.uploadStagedBatch(ctx, req.Target, stageDir, plans, allFiles); err != nil {
		result.Stage = mappingStagePrepare
		return result, err
	}

	// Stage 1D: Run single remote Stage 1 verification script (checksums, run_user, path safety, mountinfo).
	writeOutputLine(req.Output, "[sync] verifying staged checksums and remote target paths")
	if err := d.verifyRemoteStage1(ctx, req.Target, priv, ns.WorkloadDir, stageDir, runUser, plans); err != nil {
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
	script := `set -eu
# STACKPIER_CHECK_DIR_EMPTY
wd=$1
if [ ! -e "$wd" ] && [ ! -L "$wd" ]; then
  printf 'STACKPIER_DIR_EMPTY\n'
  exit 0
fi
if [ -L "$wd" ] || [ ! -d "$wd" ]; then
  printf 'STACKPIER_DIR_RESIDUAL|%s\n' "$wd"
  exit 0
fi
list=$(find "$wd" -mindepth 1 -maxdepth 1 | LC_ALL=C sort)
if [ -z "$list" ]; then
  printf 'STACKPIER_DIR_EMPTY\n'
  exit 0
fi
printf '%s\n' "$list" | while IFS= read -r entry; do
  [ -n "$entry" ] && printf 'STACKPIER_DIR_RESIDUAL|%s\n' "$entry"
done
`
	cmd := cLocaleCompoundCmd(sudoPrefix(needSudo) + "sh -c " + ShellQuote(script) + " sh " + ShellQuote(ns.WorkloadDir))
	res, err := d.exec.Exec(ctx, target, cmd)
	if err != nil {
		return mapRemoteError(err)
	}
	if res.ExitCode != 0 {
		combined := res.Stderr + "\n" + res.Stdout
		if isHostPermissionDeniedOutput(combined) {
			return permissionDeniedError("root_or_passwordless_sudo", "remote permission denied while checking workload directory residuals")
		}
		return commandFailedError("check workload directory empty", res.ExitCode, combined)
	}

	var residuals []string
	confirmedEmpty := false
	for _, rawLine := range strings.Split(res.Stdout, "\n") {
		line := strings.TrimSuffix(rawLine, "\r")
		if line == "STACKPIER_DIR_EMPTY" {
			confirmedEmpty = true
			continue
		}
		if p, ok := strings.CutPrefix(line, "STACKPIER_DIR_RESIDUAL|"); ok && p != "" {
			residuals = append(residuals, p)
		}
	}
	if len(residuals) > 0 {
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
	if !confirmedEmpty {
		return commandFailedError("check workload directory empty", 1, "unconfirmed workload directory empty check response")
	}
	return nil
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
				StageName: fmt.Sprintf("f%d", nextFileIdx),
				LocalPath: localPath,
				Mode:      formatPOSIXMode(info.Mode().Perm()),
				SHA256:    digest,
				Size:      size,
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
		if name == "" || name == "." || name == ".." || strings.ContainsAny(name, "\x00\r\n/") {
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
				StageName: fmt.Sprintf("f%d", *nextFileIdx),
				LocalPath: childAbs,
				RelPath:   childRel,
				Mode:      formatPOSIXMode(childInfo.Mode().Perm()),
				SHA256:    digest,
				Size:      size,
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
	script := `set -eu
# STACKPIER_SYNC_PROBE
printf 'UID=%s\nUSER=%s\n' "$(id -u)" "$(id -un)"
`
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
		return syncPrivilege{}, mapRemoteError(err)
	}
	if res.ExitCode != 0 {
		combined := res.Stderr + "\n" + res.Stdout
		if isHostPermissionDeniedOutput(combined) {
			return syncPrivilege{}, permissionDeniedError("root_or_passwordless_sudo", "remote permission denied while probing sync privileges")
		}
		return syncPrivilege{}, commandFailedError("probe remote sync privileges", res.ExitCode, combined)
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
		return syncPrivilege{}, commandFailedError("probe remote sync privileges", 1, "missing UID in probe output")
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
	if runUser != "" && priv.loginUser != "" && runUser != priv.loginUser {
		return syncPrivilege{}, permissionDeniedError("root_or_passwordless_sudo", "changing data mapping ownership to run_user requires root or passwordless sudo")
	}
	return priv, nil
}

func (d *remoteDriver) uploadStagedBatch(
	ctx context.Context,
	target remote.Target,
	stageDir string,
	plans []stagedTargetPlan,
	allFiles []stagedFile,
) error {
	var shaManifest strings.Builder
	for _, sf := range allFiles {
		if err := d.uploadLocalFileVerified(ctx, target, path.Join(stageDir, sf.StageName), sf); err != nil {
			return err
		}
		fmt.Fprintf(&shaManifest, "%s  %s\n", sf.SHA256, sf.StageName)
	}

	if shaManifest.Len() > 0 {
		if err := d.uploadFile(ctx, target, path.Join(stageDir, "sha256sums"), strings.NewReader(shaManifest.String())); err != nil {
			return err
		}
	}

	// Upload per-directory keep-dirs / keep-files manifests so Stage 2 mirror pruning
	// uses fixed-string line matching without embedding arbitrary lists into shell args.
	for _, plan := range plans {
		if plan.Item.Kind != "directory" {
			continue
		}
		var keepDirs, keepFiles strings.Builder
		for _, dir := range plan.Dirs {
			keepDirs.WriteString(dir.RelPath)
			keepDirs.WriteByte('\n')
		}
		for _, f := range plan.Files {
			keepFiles.WriteString(f.RelPath)
			keepFiles.WriteByte('\n')
		}
		if err := d.uploadFile(ctx, target, path.Join(stageDir, fmt.Sprintf("keep-dirs-%d", plan.Seq)), strings.NewReader(keepDirs.String())); err != nil {
			return err
		}
		if err := d.uploadFile(ctx, target, path.Join(stageDir, fmt.Sprintf("keep-files-%d", plan.Seq)), strings.NewReader(keepFiles.String())); err != nil {
			return err
		}
	}
	return nil
}

func (d *remoteDriver) uploadLocalFileVerified(ctx context.Context, target remote.Target, remotePath string, sf stagedFile) error {
	f, err := os.Open(sf.LocalPath)
	if err != nil {
		return mappingPrepareError("source_unreadable", sf.RelPath, "local source file became unreadable during upload")
	}
	defer func() {
		_ = f.Close()
	}()

	h := sha256.New()
	cw := &countingWriter{}
	reader := io.TeeReader(f, io.MultiWriter(h, cw))
	if err := d.uploadFile(ctx, target, remotePath, reader); err != nil {
		return err
	}
	if cw.n != sf.Size || hex.EncodeToString(h.Sum(nil)) != sf.SHA256 {
		return mappingPrepareError("source_changed", sf.RelPath, "local source file changed while staging; aborting before remote apply")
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
	plans []stagedTargetPlan,
) error {
	var script strings.Builder
	script.WriteString("set -eu\n# STACKPIER_STAGE1_CHECK\n")
	fmt.Fprintf(&script, "LOGIN_UID=%d\n", priv.loginUID)
	fmt.Fprintf(&script, "WD=%s\n", ShellQuote(workloadDir))
	fmt.Fprintf(&script, "STAGE=%s\n", ShellQuote(stageDir))
	fmt.Fprintf(&script, "RUN_USER=%s\n", ShellQuote(runUser))
	script.WriteString(`fail() {
  printf 'STACKPIER_STAGE1_ERR|%s|%s\n' "$1" "$2"
  exit 1
}
check_ancestor_dir() {
  d=$1
  if [ "$d" != / ]; then
    parent=${d%/*}
    check_ancestor_dir "${parent:-/}"
  fi
  [ ! -L "$d" ] || fail unsafe_symlink "$d"
  if [ -e "$d" ]; then
    [ -d "$d" ] || fail not_a_directory "$d"
    meta=$(stat -c '%u:%a' -- "$d") || fail stat_failed "$d"
    owner=${meta%%:*}
    mode=${meta#*:}
    { [ "$owner" = 0 ] || [ "$owner" = "$LOGIN_UID" ]; } || fail unsafe_owner "$d"
    [ $((0$mode & 022)) -eq 0 ] || fail unsafe_permissions "$d"
  fi
}
check_rel_parents() {
  rel=$1
  cur=$WD
  case "$rel" in
    */*)
      rest=${rel%/*}
      OLDIFS=$IFS
      set -f
      IFS=/
      for seg in $rest; do
        cur="$cur/$seg"
        [ ! -L "$cur" ] || fail unsafe_symlink "$cur"
        if [ -e "$cur" ]; then
          [ -d "$cur" ] || fail not_a_directory "$cur"
        fi
      done
      IFS=$OLDIFS
      set +f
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
# 1. Verify /tmp and stage directory checksums
[ ! -L /tmp ] && [ -d /tmp ] && [ "$(stat -c %u -- /tmp)" = 0 ] && [ -k /tmp ] || fail unsafe_tmp /tmp
[ ! -L "$STAGE" ] && [ -d "$STAGE" ] || fail invalid_stage "$STAGE"
if [ -f "$STAGE/sha256sums" ]; then
  (cd "$STAGE" && sha256sum -c sha256sums >/dev/null 2>&1) || fail checksum_mismatch "$STAGE"
fi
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
  [ "$(stat -c %%h -- "$dst")" = 1 ] || fail unsafe_hardlink "$dst"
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
  bad=$(find "$dst" \( -type l -o -type p -o -type s -o -type b -o -type c \) -print -quit) || fail remote_scan_failed "$dst"
  if [ -n "$bad" ]; then
    fail unsafe_remote_entry "$bad"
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
		return mapRemoteError(err)
	}
	if res.ExitCode != 0 {
		if appErr := parseStage1RemoteError(res.Stdout); appErr != nil {
			return appErr
		}
		combined := res.Stderr + "\n" + res.Stdout
		if isHostPermissionDeniedOutput(combined) {
			return permissionDeniedError("root_or_passwordless_sudo", "remote permission denied during data mapping verification")
		}
		return commandFailedError("verify remote data mapping targets", res.ExitCode, combined)
	}
	if !strings.Contains(res.Stdout, "STACKPIER_STAGE1_OK") {
		return commandFailedError("verify remote data mapping targets", 1, "missing stage 1 verification confirmation")
	}
	return nil
}

func parseStage1RemoteError(stdout string) *apperr.AppError {
	for _, rawLine := range strings.Split(stdout, "\n") {
		line := strings.TrimSuffix(rawLine, "\r")
		rest, ok := strings.CutPrefix(line, "STACKPIER_STAGE1_ERR|")
		if !ok {
			continue
		}
		reason, errPath, _ := strings.Cut(rest, "|")
		if reason == "" {
			reason = "remote_preflight_failed"
		}
		return mappingPrepareError(reason, errPath, fmt.Sprintf("data mapping Stage 1 check rejected %q (%s)", errPath, reason))
	}
	return nil
}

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
mkdir -p -m 0755 -- "$WD"
install_staged_file() {
  src_f=$1
  dst_f=$2
  mode=$3
  parent_f=${dst_f%/*}
  mkdir -p -- "$parent_f"
  tmp_f="$parent_f/.stackpier-sync-${TMP_TOK}"
  trap 'rm -f -- "$tmp_f"' EXIT
  cp -- "$src_f" "$tmp_f"
  chmod "$mode" -- "$tmp_f"
  if [ -n "$RUN_USER" ]; then
    chown -- "${RUN_USER}:${RUN_GID}" "$tmp_f"
  fi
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
		fmt.Fprintf(&script, `KEEP_DIRS=%s
KEEP_FILES=%s
mkdir -p -- "$DST"
find "$DST" -type d -exec chmod u+rwx -- {} +
existing=$(find "$DST" -mindepth 1 -depth)
if [ -n "$existing" ]; then
  printf '%%s\n' "$existing" | while IFS= read -r full; do
    [ -z "$full" ] && continue
    rel=${full#"$DST"/}
    if [ -d "$full" ] && [ ! -L "$full" ]; then
      if ! grep -Fxq -- "$rel" "$KEEP_DIRS"; then
        rm -rf -- "$full" || exit 1
      fi
    else
      if ! grep -Fxq -- "$rel" "$KEEP_FILES"; then
        rm -f -- "$full" || exit 1
      fi
    fi
  done
fi
`, keepDirs, keepFiles)

		// Create all expected subdirectories shallow-to-deep (preserves empty subdirs).
		for _, dir := range plan.Dirs {
			fmt.Fprintf(&script, "mkdir -p -- %s\n", ShellQuote(path.Join(plan.Item.RemoteAbsPath, dir.RelPath)))
		}
		// Atomically install all expected regular files with source permissions and run_user ownership.
		for _, sf := range plan.Files {
			fmt.Fprintf(&script, "install_staged_file %s %s %s\n",
				ShellQuote(path.Join(stageDir, sf.StageName)),
				ShellQuote(path.Join(plan.Item.RemoteAbsPath, sf.RelPath)),
				ShellQuote(sf.Mode),
			)
		}
		// Apply directory permissions and ownership deepest-first so read-only source modes work cleanly.
		for i := len(plan.Dirs) - 1; i >= 0; i-- {
			dirPath := ShellQuote(path.Join(plan.Item.RemoteAbsPath, plan.Dirs[i].RelPath))
			fmt.Fprintf(&script, "chmod %s -- %s\n", ShellQuote(plan.Dirs[i].Mode), dirPath)
			fmt.Fprintf(&script, "if [ -n \"$RUN_USER\" ]; then chown -- \"${RUN_USER}:${RUN_GID}\" %s; fi\n", dirPath)
		}
		fmt.Fprintf(&script, "chmod %s -- \"$DST\"\n", ShellQuote(plan.RootMode))
		script.WriteString("if [ -n \"$RUN_USER\" ]; then chown -- \"${RUN_USER}:${RUN_GID}\" \"$DST\"; fi\n")
	}

	script.WriteString("printf 'STACKPIER_TARGET_OK\\n'\n")

	cmd := cLocaleCompoundCmd(sudoPrefix(priv.needSudo) + "sh -c " + ShellQuote(script.String()))
	res, err := d.exec.Exec(ctx, target, cmd)
	if err != nil {
		return mapRemoteError(err)
	}
	if res.ExitCode != 0 {
		combined := res.Stderr + "\n" + res.Stdout
		if isHostPermissionDeniedOutput(combined) {
			return permissionDeniedError("root_or_passwordless_sudo", "remote permission denied while applying data mapping target")
		}
		return commandFailedError("apply data mapping target "+plan.Item.RemoteAbsPath, res.ExitCode, combined)
	}
	if !strings.Contains(res.Stdout, "STACKPIER_TARGET_OK") {
		return commandFailedError("apply data mapping target "+plan.Item.RemoteAbsPath, 1, "missing explicit confirmation marker after target apply")
	}
	return nil
}
