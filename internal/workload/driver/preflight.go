package driver

import (
	"context"
	"strings"

	"github.com/kongshan4219/stackpier/internal/remote"
)

// Walk from / downwards. Once a directory has passed, unprivileged users
// cannot replace its children between this check and the subsequent commands.
const pathChecks = `set -eu
check_dir() {
 if [ "$1" != / ]; then
  parent=${1%/*}
  check_dir "${parent:-/}"
 fi
 [ ! -L "$1" ] || exit 1
 if [ -e "$1" ]; then
  [ -d "$1" ] && [ -x "$1" ] || exit 1
  meta=$(stat -c '%u:%a' -- "$1")
  [ "${meta%%:*}" = 0 ] && [ $((0${meta#*:} & 022)) -eq 0 ] || exit 1
 fi
}
check_file() {
 parent=${1%/*}
 check_dir "${parent:-/}"
 [ ! -L "$1" ] && { [ ! -e "$1" ] || [ -f "$1" ]; } || exit 1
}
`

// Inspect the filesystem and systemd manager in one read-only round trip.
// Deploy also checks every install destination before creating the staging area.
func (d *SystemdDriver) checkManaged(ctx context.Context, target remote.Target, sudo bool, ns Namespace, workload bool, files []string, allowAbsent bool) error {
	var script strings.Builder
	script.WriteString(pathChecks)
	if workload {
		script.WriteString("check_dir " + ShellQuote(ns.WorkloadDir) + "\n")
	}
	if len(files) > 0 {
		// Staging uses exclusive mkdir under the standard sticky, root-owned /tmp.
		script.WriteString(`[ ! -L /tmp ] && [ -d /tmp ] && [ "$(stat -c %u -- /tmp)" = 0 ] && [ -k /tmp ] || exit 1` + "\n")
	}
	for _, file := range append([]string{ns.UnitPath}, files...) {
		script.WriteString("check_file " + ShellQuote(file) + "\n")
	}
	// A not-found unit can yield exit status 4. Require its structured identity
	// below before accepting that result, including an explicitly empty fragment.
	script.WriteString("systemctl show --all -p Id -p FragmentPath -p LoadState -- " + ShellQuote(ns.UnitName))
	cmd := cLocaleCompoundCmd(sudoPrefix(sudo) + "sh -c " + ShellQuote(script.String()))
	res, err := d.exec.Exec(ctx, target, cmd)
	if err != nil {
		return mapRemoteError(err)
	}
	return validateManagedUnit(res, ns, allowAbsent)
}

func validateManagedUnit(res remote.CommandResult, ns Namespace, allowAbsent bool) error {
	if res.ExitCode != 0 && res.ExitCode != 4 {
		if isSystemdMissingOutput(res.Stderr + "\n" + res.Stdout) {
			return permissionDeniedError("systemd", "target server does not have an active systemd runtime")
		}
		return commandFailedError("check managed namespace", res.ExitCode, res.Stderr)
	}
	props := map[string]string{}
	for _, line := range strings.Split(strings.TrimRight(res.Stdout, "\r\n"), "\n") {
		k, v, ok := strings.Cut(strings.TrimSuffix(line, "\r"), "=")
		if ok {
			props[k] = v
		}
	}
	fragment, hasFragment := props["FragmentPath"]
	if props["Id"] == ns.UnitName && hasFragment {
		if allowAbsent && props["LoadState"] == "not-found" && fragment == "" {
			return nil
		}
		if res.ExitCode == 0 && props["LoadState"] != "" && props["LoadState"] != "not-found" && fragment == ns.UnitPath {
			return nil
		}
	}
	return validationError("unit_name", "unmanaged_unit", "systemd unit identity does not match the managed namespace")
}
