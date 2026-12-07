package driver

import (
	"context"
	"fmt"
	"io"
	"path"
	"slices"
	"sort"
	"strings"

	"github.com/kongshan4219/stackpier/internal/remote"
)

const diffActionBatchSize = 200

// ProtectedMappingTarget identifies a persisted data mapping target under <workload_dir>
// that must be preserved during workload removal (both synced and conservative unknown targets).
type ProtectedMappingTarget struct {
	TargetPath string
	Kind       string // "file" | "directory"
}

type workloadCleanupPlan struct {
	workloadDir     string
	keepAncestors   []string
	keepAncestorSet map[string]bool
	protectedKinds  map[string]string
}

func (p workloadCleanupPlan) hasProtected() bool {
	return len(p.protectedKinds) > 0
}

func buildWorkloadCleanupPlan(workloadDir string, protected []ProtectedMappingTarget) (workloadCleanupPlan, error) {
	plan := workloadCleanupPlan{
		workloadDir:     workloadDir,
		keepAncestorSet: map[string]bool{workloadDir: true},
		protectedKinds:  make(map[string]string, len(protected)),
	}
	if len(protected) == 0 {
		plan.keepAncestors = []string{workloadDir}
		return plan, nil
	}

	for i, item := range protected {
		field := fmt.Sprintf("protected_targets[%d]", i)
		if item.Kind != "file" && item.Kind != "directory" {
			return workloadCleanupPlan{}, validationError(field, "invalid_kind", "protected mapping target kind must be file or directory")
		}
		if item.TargetPath == "" || !path.IsAbs(item.TargetPath) || path.Clean(item.TargetPath) != item.TargetPath || containsControlChar(item.TargetPath) {
			return workloadCleanupPlan{}, validationError(field, "invalid_target", "protected mapping target path is invalid")
		}
		if !strings.HasPrefix(item.TargetPath, workloadDir+"/") {
			return workloadCleanupPlan{}, validationError(field, "path_traversal", "protected mapping target escapes managed workload directory")
		}

		// If the same path appears twice in historical records, preserve conservatively as directory.
		if existing, ok := plan.protectedKinds[item.TargetPath]; !ok || existing != "directory" {
			plan.protectedKinds[item.TargetPath] = item.Kind
		}

		cur := path.Dir(item.TargetPath)
		for cur != workloadDir && strings.HasPrefix(cur, workloadDir+"/") {
			plan.keepAncestorSet[cur] = true
			cur = path.Dir(cur)
		}
	}

	plan.keepAncestors = make([]string, 0, len(plan.keepAncestorSet))
	for anc := range plan.keepAncestorSet {
		plan.keepAncestors = append(plan.keepAncestors, anc)
	}
	sort.Slice(plan.keepAncestors, func(i, j int) bool {
		di := strings.Count(plan.keepAncestors[i], "/")
		dj := strings.Count(plan.keepAncestors[j], "/")
		if di != dj {
			return di < dj
		}
		return plan.keepAncestors[i] < plan.keepAncestors[j]
	})
	return plan, nil
}

func (p workloadCleanupPlan) isProtectedOrDescendant(candidate string) bool {
	if _, ok := p.protectedKinds[candidate]; ok {
		return true
	}
	for target, kind := range p.protectedKinds {
		if kind == "directory" && strings.HasPrefix(candidate, target+"/") {
			return true
		}
	}
	return false
}

func (p workloadCleanupPlan) containsAnyProtected(candidate string) bool {
	for target := range p.protectedKinds {
		if hostPathWithin(target, candidate) {
			return true
		}
	}
	return false
}

func (p workloadCleanupPlan) computeDeleteTargets(enumerated []string) ([]string, error) {
	seen := make(map[string]bool, len(enumerated))
	var deleteTargets []string
	for _, entry := range enumerated {
		if entry == "" {
			continue
		}
		if !cleanHostPath(entry) || !strings.HasPrefix(entry, p.workloadDir+"/") {
			return nil, validationError("workload_dir", "unsafe_workload_path", "workload directory contains an unsafe entry path; retaining directory")
		}
		if p.keepAncestorSet[entry] || p.isProtectedOrDescendant(entry) {
			continue
		}
		if p.containsAnyProtected(entry) {
			return nil, validationError("workload_dir", "unsafe_workload_path", "refusing to delete path enclosing a protected mapping target")
		}
		if !seen[entry] {
			seen[entry] = true
			deleteTargets = append(deleteTargets, entry)
		}
	}
	slices.Sort(deleteTargets)
	return deleteTargets, nil
}

// resolveCleanupDeleteTargets computes the concrete set of paths to delete under workloadDir.
// When plan has no protected targets, it returns []string{workloadDir} so callers preserve
// legacy whole-directory checks and removal semantics.
func (d *remoteDriver) resolveCleanupDeleteTargets(
	ctx context.Context,
	target remote.Target,
	sudo bool,
	plan workloadCleanupPlan,
) ([]string, error) {
	if !plan.hasProtected() {
		return []string{plan.workloadDir}, nil
	}

	const enumScript = `set -eu
# STACKPIER_ENUMERATE_DIFF_DELETE
wd=$1
shift
if [ ! -e "$wd" ] && [ ! -L "$wd" ]; then
  printf 'STACKPIER_DIFF_ABSENT\0'
  exit 0
fi
if [ -L "$wd" ] || [ ! -d "$wd" ]; then
  printf 'STACKPIER_DIFF_ERR|unsafe_workload_dir|%s\n' "$wd" >&2
  exit 1
fi
for anc in "$@"; do
  if [ ! -e "$anc" ] && [ ! -L "$anc" ]; then
    continue
  fi
  if [ -L "$anc" ]; then
    printf 'STACKPIER_DIFF_ERR|unsafe_symlink|%s\n' "$anc" >&2
    exit 1
  fi
  if [ ! -d "$anc" ]; then
    printf 'STACKPIER_DIFF_ERR|not_a_directory|%s\n' "$anc" >&2
    exit 1
  fi
  find "$anc" -mindepth 1 -maxdepth 1 -print0
done
printf 'STACKPIER_DIFF_OK\0'
`

	var rawEntries []string
	// Batch ancestors if unusually numerous, always passing workloadDir as $1.
	for start := 0; start < len(plan.keepAncestors); start += diffActionBatchSize {
		end := min(start+diffActionBatchSize, len(plan.keepAncestors))
		var cmdBuilder strings.Builder
		cmdBuilder.WriteString(sudoPrefix(sudo))
		cmdBuilder.WriteString("sh -c ")
		cmdBuilder.WriteString(ShellQuote(enumScript))
		cmdBuilder.WriteString(" sh ")
		cmdBuilder.WriteString(ShellQuote(plan.workloadDir))
		for _, anc := range plan.keepAncestors[start:end] {
			cmdBuilder.WriteByte(' ')
			cmdBuilder.WriteString(ShellQuote(anc))
		}

		res, err := d.exec.Exec(ctx, target, cLocaleCompoundCmd(cmdBuilder.String()))
		if err != nil {
			return nil, mapRemoteError(err)
		}
		if res.ExitCode != 0 {
			combined := res.Stderr + "\n" + res.Stdout
			if strings.Contains(combined, "STACKPIER_DIFF_ERR|") {
				return nil, validationError("workload_dir", "unsafe_workload_path", "cannot safely inspect workload directory for diff cleanup; retaining directory")
			}
			if isHostPermissionDeniedOutput(combined) {
				return nil, permissionDeniedError("root_or_passwordless_sudo", "remote permission denied while inspecting workload directory for cleanup")
			}
			return nil, commandFailedError("inspect workload directory for cleanup", res.ExitCode, combined)
		}

		records := strings.Split(res.Stdout, "\x00")
		confirmed := false
		absent := false
		for _, rec := range records {
			if rec == "" {
				continue
			}
			switch rec {
			case "STACKPIER_DIFF_ABSENT":
				absent = true
			case "STACKPIER_DIFF_OK":
				confirmed = true
			default:
				rawEntries = append(rawEntries, rec)
			}
		}
		if absent {
			return nil, nil
		}
		if !confirmed {
			return nil, validationError("workload_dir", "unsafe_workload_path", "unconfirmed workload directory listing; retaining directory")
		}
	}

	return plan.computeDeleteTargets(rawEntries)
}

// checkPathsMounts verifies /proc/self/mountinfo has no mounts at or underneath any path
// in deleteTargets. For whole-directory removal it delegates to checkWorkloadMounts to
// preserve legacy single-command compatibility.
func (d *remoteDriver) checkPathsMounts(
	ctx context.Context,
	target remote.Target,
	sudo bool,
	workloadDir string,
	deleteTargets []string,
) error {
	if len(deleteTargets) == 0 {
		return nil
	}
	if len(deleteTargets) == 1 && deleteTargets[0] == workloadDir {
		return d.checkWorkloadMounts(ctx, target, sudo, workloadDir)
	}

	const checkScript = `set -eu
# STACKPIER_CHECK_PATHS_MOUNTS
printf '%s\n' "$@" | awk '
function unesc(s,    out, i, c, oct) {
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
NR == FNR { targets[++n] = $0; next }
{ seen = 1 }
NF < 10 || $5 !~ /^\// || $0 !~ / - / { exit 2 }
{
  mp = unesc($5)
  for (i = 1; i <= n; i++) {
    d = targets[i]
    if (mp == d || index(mp, d "/") == 1) { exit 3 }
  }
}
END { if (!seen) exit 2 }
' - /proc/self/mountinfo
`

	for start := 0; start < len(deleteTargets); start += diffActionBatchSize {
		end := min(start+diffActionBatchSize, len(deleteTargets))
		var cmdBuilder strings.Builder
		cmdBuilder.WriteString(sudoPrefix(sudo))
		cmdBuilder.WriteString("sh -c ")
		cmdBuilder.WriteString(ShellQuote(checkScript))
		cmdBuilder.WriteString(" sh")
		for _, p := range deleteTargets[start:end] {
			cmdBuilder.WriteByte(' ')
			cmdBuilder.WriteString(ShellQuote(p))
		}
		res, err := d.exec.Exec(ctx, target, cLocaleCompoundCmd(cmdBuilder.String()))
		if err != nil {
			return mapRemoteError(err)
		}
		if res.ExitCode != 0 {
			return validationError("workload_dir", "unsafe_mount", "cannot confirm paths to delete under workload directory are free of host mounts")
		}
	}
	return nil
}

// removeWorkloadDirectory removes either the entire workloadDir (when no protected mapping
// targets exist) or the exact diff deleteTargets (preserving protected targets and ancestors).
func (d *remoteDriver) removeWorkloadDirectory(
	ctx context.Context,
	target remote.Target,
	sudo bool,
	plan workloadCleanupPlan,
	deleteTargets []string,
	output io.Writer,
	emitWholeDirLog bool,
	runAction func(ctx context.Context, target remote.Target, cmd, stepName string, output io.Writer) error,
) error {
	if !plan.hasProtected() {
		if emitWholeDirLog {
			writeOutputLine(output, fmt.Sprintf("[remove] removing workload directory %s", plan.workloadDir))
		}
		rmDirCmd := cLocaleCmd(sudoPrefix(sudo) + fmt.Sprintf("rm -rf -- %s", ShellQuote(plan.workloadDir)))
		return runAction(ctx, target, rmDirCmd, "remove workload directory", output)
	}

	if len(deleteTargets) == 0 {
		writeOutputLine(output, fmt.Sprintf("[remove] retaining protected mapping targets under %s (no non-mapped files to delete)", plan.workloadDir))
		return nil
	}

	// Defense-in-depth re-assertion right before issuing destructive rm -rf.
	for _, p := range deleteTargets {
		if !cleanHostPath(p) || !strings.HasPrefix(p, plan.workloadDir+"/") || plan.keepAncestorSet[p] || plan.isProtectedOrDescendant(p) || plan.containsAnyProtected(p) {
			return validationError("workload_dir", "unsafe_workload_path", "refusing unsafe diff delete target under workload directory")
		}
	}

	writeOutputLine(output, fmt.Sprintf("[remove] diff-cleaning %d non-mapped path(s) under %s while preserving %d mapping target(s)", len(deleteTargets), plan.workloadDir, len(plan.protectedKinds)))

	const deleteScript = `set -eu
# STACKPIER_DIFF_DELETE
wd=$1
shift
[ ! -L "$wd" ] && [ -d "$wd" ] || exit 1
rm -rf -- "$@"
`

	for start := 0; start < len(deleteTargets); start += diffActionBatchSize {
		end := min(start+diffActionBatchSize, len(deleteTargets))
		var cmdBuilder strings.Builder
		cmdBuilder.WriteString(sudoPrefix(sudo))
		cmdBuilder.WriteString("sh -c ")
		cmdBuilder.WriteString(ShellQuote(deleteScript))
		cmdBuilder.WriteString(" sh ")
		cmdBuilder.WriteString(ShellQuote(plan.workloadDir))
		for _, p := range deleteTargets[start:end] {
			cmdBuilder.WriteByte(' ')
			cmdBuilder.WriteString(ShellQuote(p))
		}
		if err := runAction(ctx, target, cLocaleCompoundCmd(cmdBuilder.String()), "remove non-mapped workload files", output); err != nil {
			return err
		}
	}
	return nil
}
