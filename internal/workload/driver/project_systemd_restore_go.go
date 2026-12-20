package driver

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
)

var (
	reRestoreID   = regexp.MustCompile(`^[0-9a-f-]{36}$`)
	reControlChar = regexp.MustCompile(`[\x00-\x1f\x7f-\x9f]`)
)

type restoreEntry struct {
	Path   string `json:"path"`
	Type   string `json:"type"`
	Size   int64  `json:"size,omitempty"`
	SHA256 string `json:"sha256,omitempty"`
}

func (r *systemdProjectRunner) performWithRestore(ctx context.Context, c ProjectCommand, root, unit string, activationAttempted *bool) (Site, error) {
	op := c.Op
	switch op {
	case "check_stage", "discard_stage", "establish", "logs", "verify", "images":
		return r.perform(ctx, c, root, unit, activationAttempted)
	}
	switch op {
	case "inspect", "restore_write", "restore_status", "restore_cleanup", "restore_cleanup_preview",
		"restore_reconcile", "remove", "down", "precheck", "publish", "start", "restart", "trigger":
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
	case "restore_write", "restore_status", "restore_cleanup", "restore_cleanup_preview", "restore_reconcile":
		inspectCmd := c
		inspectCmd.Op = "inspect"
		inspectCmd.Calendars = nil
		site, err := r.perform(ctx, inspectCmd, root, unit, activationAttempted)
		if err != nil {
			return Site{}, err
		}
		switch op {
		case "restore_write":
			receipt, err = r.restoreWrite(ctx, c, root, site)
			if err != nil {
				return Site{}, err
			}
			site, err = r.perform(ctx, inspectCmd, root, unit, activationAttempted)
			if err != nil {
				return Site{}, err
			}
		case "restore_cleanup", "restore_cleanup_preview":
			if !jsonEqual(receipt, c.ExpectedRestore) {
				return Site{}, &projectRefused{reason: "result_unknown"}
			}
			if op == "restore_cleanup" {
				if c.Expected == nil ||
					c.Expected.Exists != site.Exists ||
					!jsonEqual(c.Expected.Manifest, site.Manifest) ||
					!jsonEqual(c.Expected.Plan, site.Plan) ||
					!jsonEqual(c.Expected.Release, site.Release) ||
					c.Expected.UnitSHA != site.UnitSHA ||
					c.Expected.TimerSHA != site.TimerSHA ||
					c.Expected.EnvSHA != site.EnvSHA {
					return Site{}, &projectRefused{reason: "preview_stale"}
				}
			}
			receipt, err = r.restoreClean(ctx, root, receipt, op == "restore_cleanup")
			if err != nil {
				return Site{}, err
			}
		case "restore_reconcile":
			if receipt == nil {
				if c.RestoreID == "" {
					return Site{}, &projectRefused{reason: "result_unknown"}
				}
				stageKind, err := r.pathKind(ctx, path.Join(stateDir, "restore-"+c.RestoreID))
				if err != nil {
					return Site{}, err
				}
				if stageKind != "" {
					return Site{}, &projectRefused{reason: "result_unknown"}
				}
			} else if receipt.Phase == "publish_intent" {
				rel := site.Release
				if rel == nil ||
					rel.Task != receipt.Task ||
					rel.Version != receipt.Version ||
					rel.Revision != receipt.Revision ||
					!slices.Contains([]string{"stopped", "running", "enabled", "disabled"}, site.Unit) {
					return Site{}, &projectRefused{reason: "result_unknown"}
				}
				receipt, err = r.restoreFinish(ctx, root, receipt, site.Unit == "stopped" || site.Unit == "disabled")
				if err != nil {
					return Site{}, err
				}
			} else if receipt.Phase == "consumed" && receipt.AwaitingStart {
				if receipt.StartIntent && site.Unit == "running" && site.Release != nil {
					receipt, err = r.restoreFinish(ctx, root, receipt, false)
					if err != nil {
						return Site{}, err
					}
				}
			}
		}
		site.Restore = receipt
		return site, nil
	}

	if op == "start" || op == "restart" || op == "trigger" || op == "publish" {
		if c.RestoreID != "" && receipt == nil {
			return Site{}, &projectRefused{reason: "result_unknown"}
		}
		if receipt != nil && receipt.Phase == "consumed" {
			if err := r.restoreStartGuard(ctx, root, receipt, c.Desired != "stopped" && c.Desired != "disabled"); err != nil {
				return Site{}, err
			}
		} else if receipt != nil {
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
	if !jsonEqual(receipt.Identity, c.Identity) || receipt.ID != c.RestoreID || receipt.BackupID != c.RestoreBackupID {
		return nil, &projectRefused{reason: "identity_mismatch"}
	}
	return &receipt, nil
}

func (r *systemdProjectRunner) restoreIdentity(ctx context.Context, p, wantType string) ([]uint64, error) {
	k, err := r.pathKind(ctx, p)
	if err != nil {
		return nil, err
	}
	if k != wantType {
		return nil, &projectRefused{reason: "unsafe_target"}
	}
	res, err := r.execPrivSh(ctx, "stat -c '%d %i' "+ShellQuote(p))
	if err != nil {
		return nil, err
	}
	if res.ExitCode != 0 {
		return nil, &projectRefused{reason: "unsafe_target"}
	}
	fields := strings.Fields(strings.TrimSpace(res.Stdout))
	if len(fields) != 2 {
		return nil, &projectRefused{reason: "result_unknown"}
	}
	dev, err1 := strconv.ParseUint(fields[0], 10, 64)
	ino, err2 := strconv.ParseUint(fields[1], 10, 64)
	if err1 != nil || err2 != nil {
		return nil, &projectRefused{reason: "result_unknown"}
	}
	return []uint64{dev, ino}, nil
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

func parseRestoreEntries(raw json.RawMessage) (map[string]restoreEntry, error) {
	var list []restoreEntry
	if len(raw) == 0 {
		return map[string]restoreEntry{}, nil
	}
	if err := json.Unmarshal(raw, &list); err != nil {
		return nil, &projectRefused{reason: "result_unknown"}
	}
	index := make(map[string]restoreEntry, len(list))
	for _, entry := range list {
		name := entry.Path
		if name == "" || strings.Contains(name, "\\") || reControlChar.MatchString(name) {
			return nil, &projectRefused{reason: "unsafe_target"}
		}
		parts := strings.Split(name, "/")
		if len(parts) > 64 {
			return nil, &projectRefused{reason: "unsafe_target"}
		}
		for _, seg := range parts {
			if seg == "" || seg == "." || seg == ".." {
				return nil, &projectRefused{reason: "unsafe_target"}
			}
		}
		if _, exists := index[name]; exists || (entry.Type != "file" && entry.Type != "directory") {
			return nil, &projectRefused{reason: "result_unknown"}
		}
		index[name] = entry
	}
	keys := make([]string, 0, len(index))
	for k := range index {
		keys = append(keys, k)
	}
	for _, k := range keys {
		for anc := path.Dir(k); anc != "." && anc != "/"; anc = path.Dir(anc) {
			if cur, ok := index[anc]; ok {
				if cur.Type != "directory" {
					return nil, &projectRefused{reason: "result_unknown"}
				}
			} else {
				index[anc] = restoreEntry{Path: anc, Type: "directory"}
			}
		}
	}
	return index, nil
}

func (r *systemdProjectRunner) verifyRestored(ctx context.Context, base string, receipt *RestoreReceipt, entries map[string]restoreEntry) error {
	id, err := r.restoreIdentity(ctx, base, "directory")
	if err != nil {
		return err
	}
	if !slices.Equal(id, receipt.DirectoryID) {
		return &projectRefused{reason: "result_unknown"}
	}
	owned := make(map[string]bool, len(entries))
	for k := range entries {
		owned[k] = true
	}
	actual, err := r.inventory(ctx, base, owned)
	if err != nil {
		return err
	}
	if len(actual) != len(entries) {
		return &projectRefused{reason: "result_unknown"}
	}
	for _, item := range actual {
		exp, ok := entries[item.Path]
		if !ok || exp.Type != item.Type || (item.Type != "directory" && exp.SHA256 != item.SHA) {
			return &projectRefused{reason: "result_unknown"}
		}
	}
	if receipt.FormatID == "mysql-full-sql" {
		sqlPath := path.Join(base, "all_databases.sql")
		sqlID, err := r.restoreIdentity(ctx, sqlPath, "file")
		if err != nil {
			return err
		}
		sum, err := r.fileSHA256(ctx, sqlPath)
		if err != nil {
			return err
		}
		if !slices.Equal(sqlID, receipt.SQLID) || sum != receipt.SQLSHA {
			return &projectRefused{reason: "result_unknown"}
		}
	}
	return nil
}

func (r *systemdProjectRunner) diskFreeBytes(ctx context.Context, p string) (int64, error) {
	res, err := r.execPrivSh(ctx, "df -Pk -B1 "+ShellQuote(p)+" | awk 'NR==2{print $4}'")
	if err != nil {
		return 0, err
	}
	if res.ExitCode != 0 {
		// Fallback to POSIX df -Pk (1024-byte blocks) if -B1 is not supported.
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

func (r *systemdProjectRunner) restoreWrite(ctx context.Context, c ProjectCommand, root string, site Site) (*RestoreReceipt, error) {
	spec := c.Restore
	if spec == nil {
		return nil, &projectRefused{reason: "result_unknown"}
	}
	projectDir := path.Join(root, "project")
	stateDir := path.Join(root, "state")
	name := spec.Target
	if name == "" || name == "." || name == ".." || strings.Contains(name, "/") || strings.Contains(name, "\\") || !reRestoreID.MatchString(spec.ID) {
		return nil, &projectRefused{reason: "unsafe_target"}
	}
	mysql := spec.FormatID == "mysql-full-sql"
	if site.Unit != "absent" || site.Release != nil || site.Plan != nil || site.Manifest == nil || site.Manifest.Version != spec.Version {
		return nil, &projectRefused{reason: "result_unknown"}
	}
	for _, e := range site.Manifest.Entries {
		if firstSegment(e.Path) == name {
			return nil, &projectRefused{reason: "result_unknown"}
		}
	}
	if mysql {
		dataKind, err := r.pathKind(ctx, path.Join(projectDir, "data"))
		if err != nil {
			return nil, err
		}
		if name != "sql" || dataKind != "" {
			return nil, &projectRefused{reason: "unsafe_target"}
		}
	}
	target := path.Join(projectDir, name)
	stage := path.Join(stateDir, "restore-"+spec.ID)
	expected := RestoreReceipt{
		RestoreBinding: RestoreBinding{
			ID:             spec.ID,
			BackupID:       spec.BackupID,
			Version:        spec.Version,
			Revision:       spec.Revision,
			ManifestDigest: spec.ManifestDigest,
			Target:         spec.Target,
			FormatID:       spec.FormatID,
			Mode:           spec.Mode,
		},
		Identity: c.Identity,
	}

	var existing RestoreReceipt
	hasReceipt, err := r.readJSON(ctx, path.Join(stateDir, "restore.json"), &existing)
	if err != nil {
		return nil, err
	}
	var receipt *RestoreReceipt
	if hasReceipt {
		receipt = &existing
		if receipt.ID != expected.ID ||
			receipt.BackupID != expected.BackupID ||
			receipt.Version != expected.Version ||
			receipt.Revision != expected.Revision ||
			receipt.ManifestDigest != expected.ManifestDigest ||
			receipt.Target != expected.Target ||
			receipt.FormatID != expected.FormatID ||
			receipt.Mode != expected.Mode ||
			!jsonEqual(receipt.Identity, expected.Identity) ||
			(receipt.Phase != "write_intent" && receipt.Phase != "written") {
			return nil, &projectRefused{reason: "result_unknown"}
		}
	} else {
		tk, err := r.pathKind(ctx, target)
		if err != nil {
			return nil, err
		}
		sk, err := r.pathKind(ctx, stage)
		if err != nil {
			return nil, err
		}
		if tk != "" || sk != "" {
			return nil, &projectRefused{reason: "unsafe_target"}
		}
	}

	if spec.Mode == "application_managed" {
		tk, err := r.pathKind(ctx, target)
		if err != nil {
			return nil, err
		}
		entries, err := parseRestoreEntries(spec.Entries)
		if err != nil {
			return nil, err
		}
		if mysql || tk != "" || len(entries) > 0 {
			return nil, &projectRefused{reason: "result_unknown"}
		}
		rec := expected
		rec.Task = spec.Task
		rec.Phase = "written"
		if err := r.writeJSON(ctx, path.Join(stateDir, "restore.json"), rec, 0o600); err != nil {
			return nil, err
		}
		return &rec, nil
	}

	if spec.Mode != "copy_before_start" {
		return nil, &projectRefused{reason: "result_unknown"}
	}
	entries, err := parseRestoreEntries(spec.Entries)
	if err != nil {
		return nil, err
	}
	if len(entries) == 0 {
		return nil, &projectRefused{reason: "result_unknown"}
	}
	if mysql {
		sqlEntry, ok := entries["all_databases.sql"]
		if len(entries) != 1 || !ok || sqlEntry.Size <= 0 {
			return nil, &projectRefused{reason: "result_unknown"}
		}
	}

	if receipt == nil {
		uid, gid, err := r.restoreOwner(ctx, spec.Owner)
		if err != nil {
			return nil, err
		}
		mode := os.FileMode(spec.Permissions & 0o775)
		var total int64
		for _, item := range entries {
			total += item.Size
		}
		free, err := r.diskFreeBytes(ctx, root)
		if err != nil {
			return nil, err
		}
		if free < total {
			return nil, &projectRefused{reason: "insufficient_space"}
		}
		res, err := r.execPrivSh(ctx, "mkdir -m 0700 "+ShellQuote(stage))
		if err != nil {
			return nil, err
		}
		if res.ExitCode != 0 {
			return nil, &projectRefused{reason: "result_unknown"}
		}
		cleanupStage := func() {
			rk, _ := r.pathKind(ctx, path.Join(stateDir, "restore.json"))
			if rk == "" {
				_, _ = r.execPrivSh(ctx, "rm -rf -- "+ShellQuote(stage))
			}
		}
		keys := make([]string, 0, len(entries))
		for k := range entries {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			item := entries[k]
			dest, err := r.safeRelativePath(ctx, stage, k)
			if err != nil {
				cleanupStage()
				return nil, err
			}
			if item.Type == "directory" {
				res, err := r.execPrivSh(ctx, "mkdir -m 0700 "+ShellQuote(dest))
				if err != nil {
					cleanupStage()
					return nil, err
				}
				if res.ExitCode != 0 {
					cleanupStage()
					return nil, &projectRefused{reason: "result_unknown"}
				}
			} else {
				src, err := r.verifyStagedFile(ctx, c.Stage, item.SHA256)
				if err != nil {
					cleanupStage()
					return nil, err
				}
				sizeRes, err := r.execPrivSh(ctx, "stat -c '%s' "+ShellQuote(src))
				if err != nil {
					cleanupStage()
					return nil, err
				}
				sz, parseErr := strconv.ParseInt(strings.TrimSpace(sizeRes.Stdout), 10, 64)
				if sizeRes.ExitCode != 0 || parseErr != nil || sz != item.Size {
					cleanupStage()
					return nil, &projectRefused{reason: "transfer_mismatch"}
				}
				if err := r.installFromStagedPath(ctx, src, dest, mode&0o666, item.SHA256); err != nil {
					cleanupStage()
					return nil, err
				}
				res, err := r.execPrivSh(ctx, fmt.Sprintf("chown -h %d:%d %s", uid, gid, ShellQuote(dest)))
				if err != nil {
					cleanupStage()
					return nil, err
				}
				if res.ExitCode != 0 {
					cleanupStage()
					return nil, &projectRefused{reason: "result_unknown"}
				}
			}
		}
		for i := len(keys) - 1; i >= 0; i-- {
			k := keys[i]
			if entries[k].Type != "directory" {
				continue
			}
			dest, err := r.safeRelativePath(ctx, stage, k)
			if err != nil {
				cleanupStage()
				return nil, err
			}
			res, err := r.execPrivSh(ctx, fmt.Sprintf("chown -h %d:%d %s && chmod %#o %s", uid, gid, ShellQuote(dest), mode, ShellQuote(dest)))
			if err != nil {
				cleanupStage()
				return nil, err
			}
			if res.ExitCode != 0 {
				cleanupStage()
				return nil, &projectRefused{reason: "result_unknown"}
			}
		}
		res, err = r.execPrivSh(ctx, fmt.Sprintf("chown -h %d:%d %s && chmod %#o %s", uid, gid, ShellQuote(stage), mode, ShellQuote(stage)))
		if err != nil {
			cleanupStage()
			return nil, err
		}
		if res.ExitCode != 0 {
			cleanupStage()
			return nil, &projectRefused{reason: "result_unknown"}
		}
		dirID, err := r.restoreIdentity(ctx, stage, "directory")
		if err != nil {
			cleanupStage()
			return nil, err
		}
		rec := expected
		rec.Task = spec.Task
		rec.Phase = "write_intent"
		rec.DirectoryID = dirID
		if mysql {
			sqlID, err := r.restoreIdentity(ctx, path.Join(stage, "all_databases.sql"), "file")
			if err != nil {
				cleanupStage()
				return nil, err
			}
			rec.SQLID = sqlID
			rec.SQLSHA = entries["all_databases.sql"].SHA256
		}
		if err := r.verifyRestored(ctx, stage, &rec, entries); err != nil {
			cleanupStage()
			return nil, err
		}
		if err := r.writeJSON(ctx, path.Join(stateDir, "restore.json"), rec, 0o600); err != nil {
			cleanupStage()
			return nil, err
		}
		receipt = &rec
	}

	sk, err := r.pathKind(ctx, stage)
	if err != nil {
		return nil, err
	}
	if sk != "" {
		tk, err := r.pathKind(ctx, target)
		if err != nil {
			return nil, err
		}
		if tk != "" || receipt.Phase != "write_intent" {
			return nil, &projectRefused{reason: "result_unknown"}
		}
		if err := r.verifyRestored(ctx, stage, receipt, entries); err != nil {
			return nil, err
		}
		// Move staged restore directory into target only if target does not exist.
		mvScript := fmt.Sprintf("if [ -e %s ] || [ -L %s ]; then exit 42; fi; mv %s %s",
			ShellQuote(target), ShellQuote(target), ShellQuote(stage), ShellQuote(target))
		res, err := r.execPrivSh(ctx, mvScript)
		if err != nil {
			return nil, err
		}
		if res.ExitCode != 0 {
			return nil, &projectRefused{reason: "unsafe_target"}
		}
	}
	if err := r.verifyRestored(ctx, target, receipt, entries); err != nil {
		return nil, err
	}
	receipt.Task = spec.Task
	receipt.Phase = "written"
	if err := r.writeJSON(ctx, path.Join(stateDir, "restore.json"), receipt, 0o600); err != nil {
		return nil, err
	}
	return receipt, nil
}

func (r *systemdProjectRunner) restoreClean(ctx context.Context, root string, receipt *RestoreReceipt, remove bool) (*RestoreReceipt, error) {
	if receipt == nil || receipt.Phase != "consumed" || receipt.FormatID != "mysql-full-sql" || receipt.Target != "sql" || receipt.Cleaned || receipt.AwaitingStart {
		return nil, &projectRefused{reason: "result_unknown"}
	}
	projectDir := path.Join(root, "project")
	target := path.Join(projectDir, "sql")
	sqlPath := path.Join(target, "all_databases.sql")
	dirID, err := r.restoreIdentity(ctx, target, "directory")
	if err != nil {
		return nil, err
	}
	sqlID, err := r.restoreIdentity(ctx, sqlPath, "file")
	if err != nil {
		return nil, err
	}
	sum, err := r.fileSHA256(ctx, sqlPath)
	if err != nil {
		return nil, err
	}
	dataID, err := r.restoreIdentity(ctx, path.Join(projectDir, "data"), "directory")
	if err != nil {
		return nil, err
	}
	mysqlKind, err := r.pathKind(ctx, path.Join(projectDir, "data", "mysql"))
	if err != nil {
		return nil, err
	}
	if !slices.Equal(dirID, receipt.DirectoryID) || !slices.Equal(sqlID, receipt.SQLID) || sum != receipt.SQLSHA || !slices.Equal(dataID, receipt.DataID) || mysqlKind != "directory" {
		return nil, &projectRefused{reason: "result_unknown"}
	}
	if remove {
		sqlID2, err := r.restoreIdentity(ctx, sqlPath, "file")
		if err != nil {
			return nil, err
		}
		if !slices.Equal(sqlID2, receipt.SQLID) {
			return nil, &projectRefused{reason: "result_unknown"}
		}
		if err := r.removeFile(ctx, sqlPath); err != nil {
			return nil, err
		}
		receipt.Cleaned = true
		if err := r.writeJSON(ctx, path.Join(root, "state", "restore.json"), receipt, 0o600); err != nil {
			return nil, err
		}
	}
	return receipt, nil
}

func (r *systemdProjectRunner) restoreStartGuard(ctx context.Context, root string, receipt *RestoreReceipt, starting bool) error {
	if receipt.FormatID != "mysql-full-sql" {
		return nil
	}
	dataDir := path.Join(root, "project", "data")
	dataID, err := r.restoreIdentity(ctx, dataDir, "directory")
	if err != nil {
		return err
	}
	if !slices.Equal(dataID, receipt.DataID) {
		return &projectRefused{reason: "unsafe_target"}
	}
	if !receipt.AwaitingStart {
		mk, err := r.pathKind(ctx, path.Join(dataDir, "mysql"))
		if err != nil {
			return err
		}
		if mk != "directory" {
			return &projectRefused{reason: "unsafe_target"}
		}
		return nil
	}
	names, err := r.listDirNames(ctx, dataDir)
	if err != nil {
		return err
	}
	target := path.Join(root, "project", "sql")
	sqlPath := path.Join(target, "all_databases.sql")
	dirID, err := r.restoreIdentity(ctx, target, "directory")
	if err != nil {
		return err
	}
	sqlID, err := r.restoreIdentity(ctx, sqlPath, "file")
	if err != nil {
		return err
	}
	sum, err := r.fileSHA256(ctx, sqlPath)
	if err != nil {
		return err
	}
	if len(names) > 0 || receipt.StartIntent || !slices.Equal(dirID, receipt.DirectoryID) || !slices.Equal(sqlID, receipt.SQLID) || sum != receipt.SQLSHA {
		return &projectRefused{reason: "result_unknown"}
	}
	if starting {
		receipt.StartIntent = true
		if err := r.writeJSON(ctx, path.Join(root, "state", "restore.json"), receipt, 0o600); err != nil {
			return err
		}
	}
	return nil
}

func (r *systemdProjectRunner) restoreBeforePublish(ctx context.Context, c ProjectCommand, root string, site Site, receipt *RestoreReceipt) error {
	rel := c.Release
	if receipt == nil || rel == nil || receipt.Phase != "written" ||
		receipt.Task != rel.Task || receipt.Version != rel.Version || receipt.Revision != rel.Revision ||
		site.Release != nil || site.Plan != nil {
		return &projectRefused{reason: "result_unknown"}
	}
	if receipt.Mode == "copy_before_start" {
		if c.Restore == nil {
			return &projectRefused{reason: "result_unknown"}
		}
		entries, err := parseRestoreEntries(c.Restore.Entries)
		if err != nil {
			return err
		}
		if err := r.verifyRestored(ctx, path.Join(root, "project", receipt.Target), receipt, entries); err != nil {
			return err
		}
	}
	if receipt.FormatID == "mysql-full-sql" {
		dk, err := r.pathKind(ctx, path.Join(root, "project", "data"))
		if err != nil {
			return err
		}
		if dk != "" {
			return &projectRefused{reason: "unsafe_target"}
		}
	}
	receipt.Phase = "publish_intent"
	return r.writeJSON(ctx, path.Join(root, "state", "restore.json"), receipt, 0o600)
}

func (r *systemdProjectRunner) restoreFinish(ctx context.Context, root string, receipt *RestoreReceipt, stopped bool) (*RestoreReceipt, error) {
	if receipt.FormatID == "mysql-full-sql" {
		dataDir := path.Join(root, "project", "data")
		dataID, err := r.restoreIdentity(ctx, dataDir, "directory")
		if err != nil {
			return nil, err
		}
		if len(receipt.DataID) > 0 && !slices.Equal(receipt.DataID, dataID) {
			return nil, &projectRefused{reason: "unsafe_target"}
		}
		if !stopped {
			mk, err := r.pathKind(ctx, path.Join(dataDir, "mysql"))
			if err != nil {
				return nil, err
			}
			if mk != "directory" {
				return nil, &projectRefused{reason: "mysql_initialization_unverified"}
			}
		}
		receipt.DataID = dataID
	}
	receipt.Phase = "consumed"
	receipt.AwaitingStart = stopped
	receipt.StartIntent = false
	if err := r.writeJSON(ctx, path.Join(root, "state", "restore.json"), receipt, 0o600); err != nil {
		return nil, err
	}
	return receipt, nil
}
