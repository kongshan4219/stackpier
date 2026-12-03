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

// composeUserPathChecks mirrors pathChecks for non-root Docker Compose operations
// running without file-level sudo: every directory from / downwards must be non-symlink,
// have no group/other write bits (022), and be owned by either root (0) or the current UID.
// If an existing root-owned directory is not traversable by the current user (e.g. 0700),
// it reports NEEDS_FILE_SUDO=true and TRAVERSE_NEEDS_SUDO=true so the caller can escalate
// to strict root-only checks under sudo -n when permitted.
const composeUserPathChecks = `set -eu
CUR_UID=$(id -u)
check_dir() {
 if [ "$1" != / ]; then
  parent=${1%/*}
  check_dir "${parent:-/}"
 fi
 [ ! -L "$1" ] || exit 1
 if [ -e "$1" ]; then
  [ -d "$1" ] || exit 1
  meta=$(stat -c '%u:%a' -- "$1")
  owner=${meta%%:*}
  mode=${meta#*:}
  { [ "$owner" = 0 ] || [ "$owner" = "$CUR_UID" ]; } && [ $((0$mode & 022)) -eq 0 ] || exit 1
  if ! test -x "$1"; then
   if [ "$owner" = 0 ] && [ "$CUR_UID" != 0 ]; then
    printf 'NEEDS_FILE_SUDO=true\nTRAVERSE_NEEDS_SUDO=true\n'
    exit 0
   fi
   exit 1
  fi
 fi
}
check_file() {
 parent=${1%/*}
 check_dir "${parent:-/}"
 [ ! -L "$1" ] && { [ ! -e "$1" ] || [ -f "$1" ]; } || exit 1
}
`

// mountinfo field 5 is the mount point, including same-device bind mounts.
// Validated workload directories contain only unescaped ASCII path characters.
func (d *remoteDriver) checkWorkloadMounts(ctx context.Context, target remote.Target, sudo bool, workloadDir string) error {
	const check = ` 'NF < 10 || $5 !~ /^\// || $0 !~ / - / {exit 1}
$5 == dir || index($5, dir "/") == 1 {exit 1}
END {if (!NR) exit 1}' /proc/self/mountinfo`
	res, err := d.exec.Exec(ctx, target, cLocaleCmd(sudoPrefix(sudo)+"awk -v dir="+ShellQuote(workloadDir)+check))
	if err != nil {
		return mapRemoteError(err)
	}
	if res.ExitCode != 0 {
		return validationError("workload_dir", "unsafe_mount", "cannot confirm workload directory is free of host mounts")
	}
	return nil
}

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
	checkFiles := make([]string, 0, 1+len(files))
	checkFiles = append(checkFiles, ns.UnitPath)
	checkFiles = append(checkFiles, files...)
	for _, file := range checkFiles {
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

// Inspect the filesystem and both managed timer units (.service and .timer) in one
// read-only round trip before mutating or controlling the remote host.
func (d *SystemdDriver) checkManagedTimer(ctx context.Context, target remote.Target, sudo bool, tns TimerNamespace, workload bool, files []string, allowAbsent bool) error {
	var script strings.Builder
	script.WriteString(pathChecks)
	if workload {
		script.WriteString("check_dir " + ShellQuote(tns.WorkloadDir) + "\n")
	}
	if len(files) > 0 {
		// Staging uses exclusive mkdir under the standard sticky, root-owned /tmp.
		script.WriteString(`[ ! -L /tmp ] && [ -d /tmp ] && [ "$(stat -c %u -- /tmp)" = 0 ] && [ -k /tmp ] || exit 1` + "\n")
	}
	checkFiles := make([]string, 0, 2+len(files))
	checkFiles = append(checkFiles, tns.UnitPath, tns.TimerUnitPath)
	checkFiles = append(checkFiles, files...)
	for _, file := range checkFiles {
		script.WriteString("check_file " + ShellQuote(file) + "\n")
	}
	// A not-found unit can yield exit status 4. Require structured identity for
	// both managed units before accepting that result.
	script.WriteString("systemctl show --all -p Id -p FragmentPath -p LoadState -- " + ShellQuote(tns.UnitName) + " " + ShellQuote(tns.TimerUnitName))
	cmd := cLocaleCompoundCmd(sudoPrefix(sudo) + "sh -c " + ShellQuote(script.String()))
	res, err := d.exec.Exec(ctx, target, cmd)
	if err != nil {
		return mapRemoteError(err)
	}
	return validateManagedTimerUnits(res, tns, allowAbsent)
}

func validateManagedUnit(res remote.CommandResult, ns Namespace, allowAbsent bool) error {
	_, err := validateManagedSingleUnit(res, ns.UnitName, ns.UnitPath, "unit_name", allowAbsent)
	return err
}

// Returns absent only for a single, validated not-found identity.
func validateManagedSingleUnit(res remote.CommandResult, unitName, unitPath, field string, allowAbsent bool) (bool, error) {
	if err := managedShowError(res); err != nil {
		return false, err
	}
	// A one-unit status query can contain blank lines or repeat an identical
	// property. Never merge conflicting identities or infer absence from parts
	// of separate blocks.
	props := map[string]string{}
	for line := range strings.SplitSeq(res.Stdout, "\n") {
		k, v, ok := strings.Cut(strings.TrimSuffix(line, "\r"), "=")
		if !ok {
			continue
		}
		if prev, exists := props[k]; exists && prev != v {
			return false, validationError(field, "unmanaged_unit", "conflicting systemd unit properties")
		}
		props[k] = v
	}
	if props["LoadState"] == "not-found" {
		if blocks, ok := parseSystemdShowBlocks(res.Stdout); !ok || len(blocks) != 1 {
			return false, validationError(field, "unmanaged_unit", "expected a single absent unit identity")
		}
	}
	absent, err := validateManagedUnitProps(props, unitName, unitPath, field, allowAbsent)
	if err == nil && res.ExitCode == 4 && !absent {
		return false, validationError(field, "unmanaged_unit", "systemd unit identity does not match the managed namespace")
	}
	return absent, err
}

func managedShowError(res remote.CommandResult) error {
	if res.ExitCode == 0 {
		return nil
	}
	combined := res.Stderr + "\n" + res.Stdout
	if isHostPermissionDeniedOutput(combined) {
		return permissionDeniedError("root_or_passwordless_sudo", "remote permission denied while checking managed namespace")
	}
	if isSystemdMissingOutput(combined) {
		return permissionDeniedError("systemd", "target server does not have an active systemd runtime")
	}
	if res.ExitCode != 4 {
		return commandFailedError("check managed namespace", res.ExitCode, res.Stderr)
	}
	return nil // Only structural evidence below can confirm not-found.
}

func validateManagedTimerUnits(res remote.CommandResult, tns TimerNamespace, allowAbsent bool) error {
	if err := managedShowError(res); err != nil {
		return err
	}
	blocks, ok := parseSystemdShowBlocks(res.Stdout)
	if !ok || len(blocks) != 2 {
		return validationError("unit_name", "unmanaged_unit", "systemd timer unit identity does not match the managed namespace")
	}

	byID := make(map[string]map[string]string, 2)
	for _, block := range blocks {
		id := block["Id"]
		if id == "" {
			return validationError("unit_name", "unmanaged_unit", "systemd timer unit identity is incomplete")
		}
		if _, dup := byID[id]; dup {
			return validationError("unit_name", "unmanaged_unit", "duplicate systemd unit identity in preflight output")
		}
		byID[id] = block
	}

	anyAbsent := false
	checks := []struct {
		unitName string
		unitPath string
		field    string
	}{
		{unitName: tns.UnitName, unitPath: tns.UnitPath, field: "unit_name"},
		{unitName: tns.TimerUnitName, unitPath: tns.TimerUnitPath, field: "timer_unit_name"},
	}
	for _, c := range checks {
		props, found := byID[c.unitName]
		if !found {
			return validationError(c.field, "unmanaged_unit", "systemd unit identity does not match the managed namespace")
		}
		absent, err := validateManagedUnitProps(props, c.unitName, c.unitPath, c.field, allowAbsent)
		if err != nil {
			return err
		}
		if absent {
			anyAbsent = true
		}
	}
	if res.ExitCode == 4 && !anyAbsent {
		return validationError("unit_name", "unmanaged_unit", "systemd unit identity does not match the managed namespace")
	}
	return nil
}

func validateManagedUnitProps(props map[string]string, unitName, unitPath, field string, allowAbsent bool) (bool, error) {
	fragment, hasFragment := props["FragmentPath"]
	if props["Id"] == unitName && hasFragment {
		if allowAbsent && props["LoadState"] == "not-found" && fragment == "" {
			return true, nil
		}
		if props["LoadState"] != "" && props["LoadState"] != "not-found" && fragment == unitPath {
			return false, nil
		}
	}
	return false, validationError(field, "unmanaged_unit", "systemd unit identity does not match the managed namespace")
}

// parseSystemdShowBlocks splits `systemctl show` Key=Value output for one or more
// units separated by blank lines. Duplicate keys within a single block are rejected.
func parseSystemdShowBlocks(stdout string) ([]map[string]string, bool) {
	var blocks []map[string]string
	var current map[string]string
	for _, raw := range strings.Split(stdout, "\n") {
		line := strings.TrimSuffix(raw, "\r")
		if strings.TrimSpace(line) == "" {
			if len(current) > 0 {
				blocks = append(blocks, current)
				current = nil
			}
			continue
		}
		k, v, ok := strings.Cut(line, "=")
		if !ok {
			continue
		}
		if current == nil {
			current = make(map[string]string)
		}
		if _, dup := current[k]; dup {
			return nil, false
		}
		current[k] = v
	}
	if len(current) > 0 {
		blocks = append(blocks, current)
	}
	return blocks, true
}
