package driver

import (
	"context"
	"net/http"

	"github.com/kongshan4219/stackpier/internal/apperr"
	"github.com/kongshan4219/stackpier/internal/remote"
)

// CheckWorkloadDirAbsent verifies that the draft's canonical path has no directory entry.
func (d *remoteDriver) CheckWorkloadDirAbsent(ctx context.Context, target remote.Target, managedRoot, slug, workloadDir string) error {
	ns, err := ValidateNamespace(managedRoot, slug, "", workloadDir)
	if err != nil {
		return err
	}
	if d == nil || d.exec == nil {
		return apperr.New(http.StatusInternalServerError, apperr.CodeInternalError, "remote executor is not configured", nil)
	}
	if ctx == nil {
		ctx = context.Background()
	}
	needSudo := target.UseSudo && target.Username != "root"
	checks := pathChecks
	if target.Username != "root" && !needSudo {
		checks = composeUserPathChecks
	}
	// Check the parent chain, then lstat the leaf so dangling links count as occupied.
	// Only GNU stat's ENOENT diagnostic in the C locale confirms absence.
	script := checks + `# STACKPIER_CHECK_DIR_ABSENT
wd=$1
check_dir "${wd%/*}"
if diagnostic=$(LC_ALL=C stat -c '%F' -- "$wd" 2>&1); then
 printf 'STACKPIER_DIR_EXISTS\n'
else
 status=$?
 case "$diagnostic" in
  *': No such file or directory')
   [ "$status" = 1 ] || exit "$status"
   printf 'STACKPIER_DIR_ABSENT\n' ;;
  *) printf '%s\n' "$diagnostic" >&2; exit "$status" ;;
 esac
fi
`
	cmd := cLocaleCompoundCmd(sudoPrefix(needSudo) + "sh -c " + ShellQuote(script) + " sh " + ShellQuote(ns.WorkloadDir))
	res, err := d.exec.Exec(ctx, target, cmd)
	if err != nil {
		return mappingRemoteError(err)
	}
	const step = "check workload directory absent"
	if res.ExitCode != 0 {
		if isHostPermissionDeniedOutput(res.Stderr) {
			return permissionDeniedError("root_or_passwordless_sudo", "remote permission denied while checking workload directory absence")
		}
		return commandFailedError(step, res.ExitCode, "")
	}
	switch {
	case hasExactReceipt(res.Stdout, "STACKPIER_DIR_ABSENT"):
		return nil
	case hasExactReceipt(res.Stdout, "NEEDS_FILE_SUDO=true\nTRAVERSE_NEEDS_SUDO=true"):
		return permissionDeniedError("root_or_passwordless_sudo", "remote permission denied while checking workload directory absence")
	case hasExactReceipt(res.Stdout, "STACKPIER_DIR_EXISTS"):
		return apperr.New(http.StatusConflict, apperr.CodeConflict, "remote workload directory path already exists", map[string]any{
			"reason": "namespace_residuals_exist",
			"paths":  []string{ns.WorkloadDir},
		})
	default:
		return commandFailedError(step, 1, "")
	}
}
