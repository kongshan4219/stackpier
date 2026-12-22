package driver

import (
	"context"
	"path"
	"regexp"
	"slices"
	"strconv"
	"strings"
)

var (
	reRestoreID   = regexp.MustCompile(`^[0-9a-f-]{36}$`)
	reControlChar = regexp.MustCompile(`[\x00-\x1f\x7f-\x9f]`)
)

func (r *systemdProjectRunner) performWithRestore(ctx context.Context, c ProjectCommand, root, unit string, activationAttempted *bool) (Site, error) {
	op := c.Op
	switch op {
	case "check_stage", "discard_stage", "establish", "logs", "verify", "images":
		return r.perform(ctx, c, root, unit, activationAttempted)
	}
	switch op {
	case "inspect", "restore_status", "restore_reconcile", "remove", "down", "precheck", "publish", "start", "restart", "trigger":
	default:
		return r.perform(ctx, c, root, unit, activationAttempted)
	}
	if err := r.checkHost(ctx, root, unit); err != nil {
		return Site{}, err
	}
	rootKind, err := r.pathKind(ctx, root)
	if err != nil {
		return Site{}, err
	}
	if rootKind == "" {
		return r.perform(ctx, c, root, unit, activationAttempted)
	}
	stateDir := path.Join(root, "state")
	stateKind, err := r.pathKind(ctx, stateDir)
	if err != nil {
		return Site{}, err
	}
	if stateKind != "directory" {
		return Site{}, &projectRefused{reason: "identity_mismatch"}
	}
	var ident ProjectIdentity
	ok, err := r.readJSON(ctx, path.Join(stateDir, "identity.json"), &ident)
	if err != nil {
		return Site{}, err
	}
	if !ok || !jsonEqual(ident, c.Identity) {
		return Site{}, &projectRefused{reason: "identity_mismatch"}
	}
	receipt, err := r.readRestoreReceipt(ctx, c, root)
	if err != nil {
		return Site{}, err
	}

	switch op {
	case "restore_status", "restore_reconcile":
		inspectCmd := c
		inspectCmd.Op = "inspect"
		inspectCmd.Calendars = nil
		site, err := r.perform(ctx, inspectCmd, root, unit, activationAttempted)
		if err != nil {
			return Site{}, err
		}
		if op == "restore_reconcile" && receipt != nil && receipt.Phase == "publish_intent" {
			rel := site.Release
			if rel != nil && rel.Task == receipt.Task && rel.Version == receipt.Version && rel.Revision == receipt.Revision &&
				slices.Contains([]string{"stopped", "running", "enabled", "disabled"}, site.Unit) {
				receipt, err = r.restoreFinish(ctx, root, receipt, site.Unit == "stopped" || site.Unit == "disabled")
				if err != nil {
					return Site{}, err
				}
			}
		}
		site.Restore = receipt
		return site, nil
	}

	if op == "start" || op == "restart" || op == "trigger" || op == "publish" {
		if c.RestoreID != "" && op == "publish" && receipt == nil {
			return Site{}, &projectRefused{reason: "result_unknown"}
		}
		if receipt != nil && receipt.Phase != "consumed" {
			if op != "publish" || c.Restore == nil {
				return Site{}, &projectRefused{reason: "result_unknown"}
			}
			inspectCmd := c
			inspectCmd.Op = "inspect"
			site, err := r.perform(ctx, inspectCmd, root, unit, activationAttempted)
			if err != nil {
				return Site{}, err
			}
			if err := r.restoreBeforePublish(ctx, c, root, site, receipt); err != nil {
				return Site{}, err
			}
		}
	}

	result, err := r.perform(ctx, c, root, unit, activationAttempted)
	if err != nil {
		return Site{}, err
	}
	if receipt != nil && (op == "start" || op == "restart" || op == "trigger" || op == "publish") {
		if receipt.Phase == "publish_intent" || receipt.AwaitingStart {
			receipt, err = r.restoreFinish(ctx, root, receipt, c.Desired == "stopped" || c.Desired == "disabled")
			if err != nil {
				return Site{}, err
			}
		}
	}
	if (op != "remove" && op != "down") || result.Exists {
		result.Restore = receipt
	}
	return result, nil
}

func (r *systemdProjectRunner) readRestoreReceipt(ctx context.Context, c ProjectCommand, root string) (*RestoreReceipt, error) {
	var receipt RestoreReceipt
	ok, err := r.readJSON(ctx, path.Join(root, "state", "restore.json"), &receipt)
	if err != nil {
		return nil, err
	}
	if !ok {
		return nil, nil
	}
	wantID := c.Identity
	wantID.RestoreID, wantID.RestoreBackupID = "", ""
	if !jsonEqual(receipt.Identity, wantID) || (c.RestoreID != "" && receipt.ID != c.RestoreID) || (c.RestoreBackupID != "" && receipt.BackupID != c.RestoreBackupID) {
		return nil, &projectRefused{reason: "identity_mismatch"}
	}
	return &receipt, nil
}

func (r *systemdProjectRunner) restoreOwner(ctx context.Context, owner string) (int, int, error) {
	res, err := r.execPrivSh(ctx, "printf '%s %s\\n' \"$(id -u "+ShellQuote(owner)+")\" \"$(id -g "+ShellQuote(owner)+")\"")
	if err != nil {
		return 0, 0, err
	}
	if res.ExitCode != 0 {
		return 0, 0, &projectRefused{reason: "result_unknown"}
	}
	fields := strings.Fields(strings.TrimSpace(res.Stdout))
	if len(fields) != 2 {
		return 0, 0, &projectRefused{reason: "result_unknown"}
	}
	uid, err1 := strconv.Atoi(fields[0])
	gid, err2 := strconv.Atoi(fields[1])
	if err1 != nil || err2 != nil {
		return 0, 0, &projectRefused{reason: "result_unknown"}
	}
	return uid, gid, nil
}

func (r *systemdProjectRunner) diskFreeBytes(ctx context.Context, p string) (int64, error) {
	res, err := r.execPrivSh(ctx, "df -Pk -B1 "+ShellQuote(p)+" | awk 'NR==2{print $4}'")
	if err != nil {
		return 0, err
	}
	if res.ExitCode != 0 {
		res2, err2 := r.execPrivSh(ctx, "df -Pk "+ShellQuote(p)+" | awk 'NR==2{print $4}'")
		if err2 != nil {
			return 0, err2
		}
		if res2.ExitCode != 0 {
			return 0, &projectRefused{reason: "result_unknown"}
		}
		kb, err3 := strconv.ParseInt(strings.TrimSpace(res2.Stdout), 10, 64)
		if err3 != nil {
			return 0, &projectRefused{reason: "result_unknown"}
		}
		return kb * 1024, nil
	}
	n, err := strconv.ParseInt(strings.TrimSpace(res.Stdout), 10, 64)
	if err != nil {
		return 0, &projectRefused{reason: "result_unknown"}
	}
	return n, nil
}

func (r *systemdProjectRunner) restoreBeforePublish(ctx context.Context, c ProjectCommand, root string, site Site, receipt *RestoreReceipt) error {
	rel := c.Release
	if receipt == nil || rel == nil || receipt.Phase != "restored" ||
		receipt.Task != rel.Task || receipt.Version != rel.Version || receipt.Revision != rel.Revision ||
		site.Release != nil || site.Plan != nil {
		return &projectRefused{reason: "result_unknown"}
	}
	receipt.Phase = "publish_intent"
	return r.writeJSON(ctx, path.Join(root, "state", "restore.json"), receipt, 0o600)
}

func (r *systemdProjectRunner) restoreFinish(ctx context.Context, root string, receipt *RestoreReceipt, stopped bool) (*RestoreReceipt, error) {
	receipt.Phase = "consumed"
	receipt.AwaitingStart = stopped
	if err := r.writeJSON(ctx, path.Join(root, "state", "restore.json"), receipt, 0o600); err != nil {
		return nil, err
	}
	return receipt, nil
}
