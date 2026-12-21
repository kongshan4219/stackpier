package driver

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/kongshan4219/stackpier/internal/artifact"
	"github.com/kongshan4219/stackpier/internal/remote"
)

var (
	reProjectSlug = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,47}$`)
	reStageName   = regexp.MustCompile(`^stackpier-stage-[0-9a-f-]+$`)
	reStageOwner  = regexp.MustCompile(`^[0-9a-f]{32}$`)
	reHexSHA256   = regexp.MustCompile(`^[0-9a-f]{64}$`)
	reMountOctal  = regexp.MustCompile(`\\([0-7]{3})`)
)

type projectRefused struct {
	reason  string
	path    string
	service string
}

func (e *projectRefused) Error() string {
	return e.reason
}

type systemdProjectRunner struct {
	d        *remoteDriver
	target   remote.Target
	needSudo bool
}

func (d *remoteDriver) projectSystemdGo(ctx context.Context, ref WorkloadRef, c ProjectCommand) (Site, error) {
	if d == nil || d.exec == nil {
		return Site{}, errors.New("remote command channel unavailable")
	}
	slug := c.Identity.Slug
	root := path.Clean(c.Dir)
	if !reProjectSlug.MatchString(slug) || path.Base(root) != slug || path.Base(path.Dir(root)) != "workloads" {
		return Site{}, validationError("dir", "invalid_path", "工作负载目录无效")
	}
	unit := path.Join("/etc/systemd/system", "stackpier-"+slug+".service")
	r := &systemdProjectRunner{
		d:        d,
		target:   ref.Target,
		needSudo: ref.Target.UseSudo && ref.Target.Username != "root",
	}
	res, transportErr := r.reply(ctx, c, root, unit)
	if transportErr != nil {
		return Site{}, mapRemoteError(transportErr)
	}
	if res.Error != "" {
		return res, projectSiteError(res)
	}
	return res, nil
}

func (r *systemdProjectRunner) execRaw(ctx context.Context, cmd string) (remote.CommandResult, error) {
	return r.d.exec.Exec(ctx, r.target, cLocaleCmd(cmd))
}

func (r *systemdProjectRunner) execPriv(ctx context.Context, cmd string) (remote.CommandResult, error) {
	return r.d.exec.Exec(ctx, r.target, cLocaleCompoundCmd(sudoPrefix(r.needSudo)+cmd))
}

func (r *systemdProjectRunner) execPrivSh(ctx context.Context, script string) (remote.CommandResult, error) {
	cmd := sudoPrefix(r.needSudo) + "sh -c " + ShellQuote(script)
	return r.d.exec.Exec(ctx, r.target, cLocaleCmd(cmd))
}

func (r *systemdProjectRunner) execLoginSh(ctx context.Context, script string) (remote.CommandResult, error) {
	cmd := "sh -c " + ShellQuote(script)
	return r.d.exec.Exec(ctx, r.target, cLocaleCmd(cmd))
}

func (r *systemdProjectRunner) reply(ctx context.Context, c ProjectCommand, root, unit string) (Site, error) {
	var activationAttempted bool
	site, err := r.performWithRestore(ctx, c, root, unit, &activationAttempted)
	if err == nil {
		return site, nil
	}
	var ref *projectRefused
	if !errors.As(err, &ref) {
		return Site{}, err
	}
	res := Site{Error: ref.reason, Path: ref.path, Service: ref.service}
	if c.Op == "publish" && c.Identity.Type == "systemd_timer" {
		res.TimerShutdown = r.timerFailure(ctx, c, root, unit, activationAttempted)
	}
	if (c.Op == "publish" || c.Op == "trigger") && res.Error != "timer_running" {
		if current, e := r.inspect(ctx, root, unit, c.Identity); e == nil {
			prior := ""
			if c.Expected != nil {
				prior = c.Expected.UnitSHA
			}
			intended := ""
			if c.Unit != "" {
				intended = sha256Hex([]byte(c.Unit))
			}
			if current.UnitSHA != "" && (current.UnitSHA == prior || current.UnitSHA == intended) {
				if out, le := r.readLogs(ctx, unit, c.Identity, 50); le == nil {
					res.Logs = out
				}
			}
		}
	}
	return res, nil
}

func (r *systemdProjectRunner) perform(ctx context.Context, c ProjectCommand, root, unit string, activationAttempted *bool) (Site, error) {
	switch c.Op {
	case "check_stage", "discard_stage":
		if err := r.checkStage(ctx, c.Stage, c.StageOwner, c.Op == "discard_stage"); err != nil {
			return Site{}, err
		}
		return Site{}, nil
	}

	site, err := r.inspect(ctx, root, unit, c.Identity)
	if err != nil {
		return Site{}, err
	}
	timer := ""
	if c.Identity.Type == "systemd_timer" {
		timer = strings.TrimSuffix(unit, ".service") + ".timer"
	}

	switch c.Op {
	case "inspect":
		if timer != "" && len(c.Calendars) > 0 {
			if jobBusy(site) {
				return Site{}, &projectRefused{reason: "timer_running"}
			}
			for _, expr := range c.Calendars {
				if err := r.checkCalendar(ctx, expr); err != nil {
					return Site{}, err
				}
			}
		}
		return site, nil

	case "verify":
		for _, h := range c.Hashes {
			if _, err := r.verifyStagedFile(ctx, c.Stage, h); err != nil {
				return Site{}, err
			}
		}
		return site, nil

	case "logs":
		if !site.Exists || site.UnitSHA == "" {
			return Site{}, &projectRefused{reason: "unit_identity"}
		}
		out, err := r.readLogs(ctx, unit, c.Identity, c.Lines)
		if err != nil {
			return Site{}, err
		}
		return Site{Logs: out, UnitSHA: site.UnitSHA, TimerSHA: site.TimerSHA}, nil
	}

	if c.Expected == nil || !siteMatchesExpected(site, *c.Expected) {
		return Site{}, &projectRefused{reason: "preview_stale"}
	}

	if c.Op == "precheck" {
		if timer != "" && jobBusy(site) {
			return Site{}, &projectRefused{reason: "timer_running"}
		}
		if _, _, err := r.removalInventory(ctx, root, site, c.Mode == "full"); err != nil {
			return Site{}, err
		}
		return site, nil
	}

	if err := r.checkSyncPreconditions(ctx, c, root, unit, timer, site); err != nil {
		return Site{}, err
	}

	if c.Op == "establish" {
		if site.Exists {
			return Site{}, &projectRefused{reason: "namespace_occupied"}
		}
		if err := r.establish(ctx, root, c.Identity); err != nil {
			return Site{}, err
		}
		return r.inspect(ctx, root, unit, c.Identity)
	}

	if !site.Exists {
		return Site{}, &projectRefused{reason: "identity_mismatch"}
	}

	stateDir := path.Join(root, "state")
	projectDir := path.Join(root, "project")

	switch c.Op {
	case "pause":
		if timer != "" {
			return r.pauseSchedule(ctx, root, unit, timer, c.Identity, site)
		}
		if site.Unit != "stopped" && site.Unit != "absent" {
			if err := r.systemctlAction(ctx, "stop", unit); err != nil {
				return Site{}, err
			}
		}
		after, err := r.inspect(ctx, root, unit, c.Identity)
		if err != nil {
			return Site{}, err
		}
		if after.Unit != "stopped" && after.Unit != "absent" {
			return Site{}, &projectRefused{reason: "stop_failed"}
		}
		return after, nil

	case "settle":
		if err := syncReady(site, timer != ""); err != nil {
			return Site{}, err
		}
		if site.Plan == nil || site.Manifest == nil || site.Plan.Task != site.Manifest.Task {
			return Site{}, &projectRefused{reason: "sync_unverified"}
		}
		ok, err := r.matchesManifest(ctx, projectDir, site.Manifest.Entries)
		if err != nil {
			return Site{}, err
		}
		if !ok {
			return Site{}, &projectRefused{reason: "sync_unverified"}
		}
		if err := r.removeFile(ctx, path.Join(stateDir, "sync-plan.json")); err != nil {
			return Site{}, err
		}

	case "sync":
		if c.Plan == nil || c.Manifest == nil {
			return Site{}, &projectRefused{reason: "invalid_plan"}
		}
		// Pre-verify all staged files before mutating state or project files.
		for _, op := range c.Plan.Ops {
			if op.Action != "delete" && op.Type == "file" {
				if _, err := r.verifyStagedFile(ctx, c.Stage, op.SHA); err != nil {
					return Site{}, err
				}
			}
		}
		if err := r.writeJSON(ctx, path.Join(stateDir, "sync-plan.json"), c.Plan, 0o600); err != nil {
			return Site{}, err
		}
		if err := r.applyFiles(ctx, c, projectDir, site); err != nil {
			return Site{}, err
		}
		if err := r.writeJSON(ctx, path.Join(stateDir, "version.json"), c.Manifest, 0o600); err != nil {
			return Site{}, err
		}
		if err := r.removeFile(ctx, path.Join(stateDir, "sync-plan.json")); err != nil {
			return Site{}, err
		}

	case "publish":
		if err := r.publish(ctx, c, root, unit, timer, site, activationAttempted); err != nil {
			return Site{}, err
		}

	case "start", "stop", "restart", "trigger":
		if timer != "" {
			if c.Op == "restart" {
				return Site{}, &projectRefused{reason: "unsupported_operation"}
			}
			if site.Unit == "absent" {
				return Site{}, &projectRefused{reason: "unit_missing"}
			}
			switch c.Op {
			case "trigger":
				if jobBusy(site) {
					return Site{}, &projectRefused{reason: "timer_running"}
				}
				if err := r.systemctlAction(ctx, "start", unit); err != nil {
					return Site{}, err
				}
			case "start":
				if err := r.systemctlAction(ctx, "enable", timer); err != nil {
					return Site{}, err
				}
				if err := r.systemctlAction(ctx, "start", timer); err != nil {
					return Site{}, err
				}
			case "stop":
				if err := r.stopSchedule(ctx, timer); err != nil {
					return Site{}, err
				}
			}
		} else {
			if c.Op == "trigger" {
				return Site{}, &projectRefused{reason: "unsupported_operation"}
			}
			if site.Unit == "absent" {
				return Site{}, &projectRefused{reason: "unit_missing"}
			}
			if c.Op != "stop" && c.Executable != "" {
				execPath, err := r.safeRelativePath(ctx, projectDir, c.Executable)
				if err != nil {
					return Site{}, err
				}
				ok, err := r.isExecutableFile(ctx, execPath)
				if err != nil {
					return Site{}, err
				}
				if !ok {
					return Site{}, &projectRefused{reason: "release_unverified", path: c.Executable}
				}
			}
			if err := r.systemctlAction(ctx, c.Op, unit); err != nil {
				return Site{}, err
			}
		}

	case "remove":
		full := c.Mode == "full"
		if _, _, err := r.removalInventory(ctx, root, site, full); err != nil {
			return Site{}, err
		}
		if timer != "" && site.TimerSHA != "" {
			if err := r.stopSchedule(ctx, timer); err != nil {
				return Site{}, err
			}
		}
		if site.UnitSHA != "" {
			if err := r.systemctlAction(ctx, "stop", unit); err != nil {
				return Site{}, err
			}
			if timer == "" {
				if err := r.systemctlAction(ctx, "disable", unit); err != nil {
					return Site{}, err
				}
			}
		}
		stopped, err := r.inspect(ctx, root, unit, c.Identity)
		if err != nil {
			return Site{}, err
		}
		if (stopped.ServiceState != "stopped" && stopped.ServiceState != "absent") ||
			stopped.Enabled ||
			(timer != "" && stopped.Unit != "disabled" && stopped.Unit != "absent") ||
			stopped.UnitSHA != site.UnitSHA || stopped.TimerSHA != site.TimerSHA || stopped.EnvSHA != site.EnvSHA {
			return Site{}, &projectRefused{reason: "stop_failed"}
		}
		if site.TimerSHA != "" {
			if err := r.removeFile(ctx, timer); err != nil {
				return Site{}, err
			}
		}
		if site.UnitSHA != "" {
			if err := r.removeFile(ctx, unit); err != nil {
				return Site{}, err
			}
		}
		if site.TimerSHA != "" || site.UnitSHA != "" {
			if err := r.systemctlAction(ctx, "reload", unit); err != nil {
				return Site{}, err
			}
		}
		current, err := r.inspect(ctx, root, unit, c.Identity)
		if err != nil {
			return Site{}, err
		}
		if current.Unit != "absent" || current.ServiceState != "absent" ||
			!jsonEqual(current.Manifest, site.Manifest) || !jsonEqual(current.Plan, site.Plan) || !jsonEqual(current.Release, site.Release) {
			return Site{}, &projectRefused{reason: "identity_mismatch"}
		}
		if err := r.removeFiles(ctx, root, current, full); err != nil {
			return Site{}, err
		}

	default:
		return Site{}, &projectRefused{reason: "unsupported_operation"}
	}

	return r.inspect(ctx, root, unit, c.Identity)
}

func (r *systemdProjectRunner) checkSyncPreconditions(ctx context.Context, c ProjectCommand, root, unit, timer string, site Site) error {
	var checkErr error
	switch c.Op {
	case "pause", "sync", "publish", "start", "restart", "trigger", "establish":
		if !entriesEqual(site.Entries, c.Expected.Entries) {
			prev := entriesMap(c.Expected.Entries)
			curr := entriesMap(site.Entries)
			extras := map[string]bool{}
			if c.Op == "pause" || c.Op == "sync" {
				for _, p := range c.ExtraDeletes {
					extras[p] = true
				}
			}
			keys := map[string]bool{}
			for k := range prev {
				keys[k] = true
			}
			for k := range curr {
				keys[k] = true
			}
			var changed []string
			for k := range keys {
				pe, hasPrev := prev[k]
				ce, hasCurr := curr[k]
				if hasPrev != hasCurr || pe != ce {
					if hasCurr || !extras[k] {
						changed = append(changed, k)
					}
				}
			}
			if len(changed) > 0 {
				sort.Strings(changed)
				checkErr = &projectRefused{reason: "preview_stale", path: changed[0]}
			}
		}
	}
	if checkErr == nil && c.Op == "sync" {
		checkErr = syncReady(site, timer != "")
	}
	if checkErr != nil && c.Op == "sync" && site.Plan == nil {
		prior := c.ResumeState
		if timer != "" && (prior == "enabled" || prior == "disabled") {
			_ = r.restoreSchedule(ctx, root, unit, timer, c.Identity, site, prior, c.ResumeEnabled)
		} else if timer == "" && prior == "running" && site.Unit == "stopped" {
			_ = r.systemctlAction(ctx, "start", unit)
		}
	}
	return checkErr
}

func (r *systemdProjectRunner) checkHost(ctx context.Context, root, unit string) error {
	res, err := r.execPrivSh(ctx, "id -u")
	if err != nil {
		return err
	}
	if res.ExitCode != 0 || strings.TrimSpace(res.Stdout) != "0" {
		return &projectRefused{reason: "permission_denied"}
	}

	// Static symlink & ownership check on managed root, unit parent, and ancestors.
	for _, dest := range []string{root, path.Dir(unit)} {
		ancestors := pathAncestors(dest)
		var args []string
		for _, a := range ancestors {
			args = append(args, ShellQuote(a))
		}
		script := `for p in ` + strings.Join(args, " ") + `; do
  if [ -L "$p" ]; then printf 'SYMLINK|%s\n' "$p"; exit 0; fi
  if [ ! -e "$p" ]; then printf 'ABSENT|%s\n' "$p"; continue; fi
  if [ ! -d "$p" ]; then printf 'NOTDIR|%s\n' "$p"; exit 0; fi
  stat -c 'DIR|%n|%u|%a' "$p" || exit 1
done`
		out, err := r.execPrivSh(ctx, script)
		if err != nil {
			return err
		}
		if out.ExitCode != 0 {
			if isPermissionDeniedOutput(out.Stdout + "\n" + out.Stderr) {
				return &projectRefused{reason: "permission_denied"}
			}
			return &projectRefused{reason: "remote_verification_failed"}
		}
		for _, line := range strings.Split(strings.TrimSpace(out.Stdout), "\n") {
			if line == "" {
				continue
			}
			parts := strings.Split(line, "|")
			switch parts[0] {
			case "SYMLINK", "NOTDIR":
				return &projectRefused{reason: "unsafe_entry", path: path.Base(parts[1])}
			case "DIR":
				if len(parts) < 4 {
					return &projectRefused{reason: "remote_verification_failed"}
				}
				uid, _ := strconv.Atoi(parts[2])
				mode, err := strconv.ParseUint(parts[3], 8, 32)
				if err != nil {
					return &projectRefused{reason: "remote_verification_failed"}
				}
				if uid != 0 || (mode&0o022) != 0 {
					return &projectRefused{reason: "unsafe_parent", path: path.Base(parts[1])}
				}
			}
		}
	}

	// Read /proc/self/mountinfo and parse in Go on the control plane.
	mountRes, err := r.execPrivSh(ctx, "cat /proc/self/mountinfo")
	if err != nil {
		return err
	}
	if mountRes.ExitCode != 0 || strings.TrimSpace(mountRes.Stdout) == "" {
		return &projectRefused{reason: "mount_check_failed"}
	}
	mounts, err := parseMountInfoPoints(mountRes.Stdout)
	if err != nil || len(mounts) == 0 {
		return &projectRefused{reason: "mount_check_failed"}
	}
	if bad, hit := matchMountBoundary(mounts, root, unit); hit {
		return &projectRefused{reason: "mount_boundary", path: path.Base(bad)}
	}
	return nil
}

// parseMountInfoPoints extracts and unescapes mount points (field 5) from /proc/self/mountinfo.
func parseMountInfoPoints(content string) ([]string, error) {
	var mounts []string
	for _, line := range strings.Split(content, "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		fields := strings.Fields(line)
		if len(fields) < 5 {
			continue
		}
		mp := reMountOctal.ReplaceAllStringFunc(fields[4], func(m string) string {
			v, err := strconv.ParseUint(m[1:], 8, 8)
			if err != nil {
				return m
			}
			return string([]byte{byte(v)})
		})
		mounts = append(mounts, path.Clean(mp))
	}
	if len(mounts) == 0 {
		return nil, errors.New("empty mountinfo")
	}
	return mounts, nil
}

func matchMountBoundary(mounts []string, root, unit string) (string, bool) {
	rootClean := path.Clean(root)
	unitClean := path.Clean(unit)
	rootPrefix := rootClean + "/"
	for _, m := range mounts {
		if m == rootClean || m == unitClean || strings.HasPrefix(m, rootPrefix) {
			return m, true
		}
	}
	return "", false
}

func (r *systemdProjectRunner) inspect(ctx context.Context, root, unit string, ident ProjectIdentity) (Site, error) {
	if err := r.checkHost(ctx, root, unit); err != nil {
		return Site{}, err
	}
	rootKind, err := r.pathKind(ctx, root)
	if err != nil {
		return Site{}, err
	}
	exists := rootKind == "directory"
	stateDir := path.Join(root, "state")
	projectDir := path.Join(root, "project")
	if exists {
		sk, err := r.pathKind(ctx, stateDir)
		if err != nil {
			return Site{}, err
		}
		if sk != "directory" {
			return Site{}, &projectRefused{reason: "identity_mismatch", path: "state/identity.json"}
		}
		var storedIdent ProjectIdentity
		found, err := r.readJSON(ctx, path.Join(stateDir, "identity.json"), &storedIdent)
		if err != nil {
			return Site{}, err
		}
		if !found || !jsonEqual(storedIdent, ident) {
			return Site{}, &projectRefused{reason: "identity_mismatch", path: "state/identity.json"}
		}
		pk, err := r.pathKind(ctx, projectDir)
		if err != nil {
			return Site{}, err
		}
		if pk != "directory" {
			return Site{}, &projectRefused{reason: "unsafe_entry", path: "project"}
		}
	}

	status, enabled, err := r.ownedUnit(ctx, unit, ident, exists)
	if err != nil {
		return Site{}, err
	}
	serviceState := status
	timerSHA := ""
	if ident.Type == "systemd_timer" {
		timer := strings.TrimSuffix(unit, ".service") + ".timer"
		if err := r.checkHost(ctx, root, timer); err != nil {
			return Site{}, err
		}
		ts, te, err := r.ownedUnit(ctx, timer, ident, exists)
		if err != nil {
			return Site{}, err
		}
		switch ts {
		case "running":
			ts = "enabled"
		case "stopped":
			ts = "disabled"
		}
		status, enabled = ts, te
		if tk, err := r.pathKind(ctx, timer); err == nil && tk == "file" {
			timerSHA, err = r.fileSHA256(ctx, timer)
			if err != nil {
				return Site{}, err
			}
		}
	}

	var plan *SyncPlan
	var manifest *RemoteVersion
	var release *Release
	if exists {
		var p SyncPlan
		if ok, err := r.readJSON(ctx, path.Join(stateDir, "sync-plan.json"), &p); err != nil {
			return Site{}, err
		} else if ok {
			if p.ID != ident.ID || p.Task == "" {
				return Site{}, &projectRefused{reason: "record_corrupt"}
			}
			plan = &p
		}
		var m RemoteVersion
		if ok, err := r.readJSON(ctx, path.Join(stateDir, "version.json"), &m); err != nil {
			return Site{}, err
		} else if ok {
			if m.ID != ident.ID || m.Task == "" {
				return Site{}, &projectRefused{reason: "record_corrupt"}
			}
			manifest = &m
		}
		var rel Release
		if ok, err := r.readJSON(ctx, path.Join(stateDir, "release.json"), &rel); err != nil {
			return Site{}, err
		} else if ok {
			if rel.ID != ident.ID || rel.Task == "" {
				return Site{}, &projectRefused{reason: "record_corrupt"}
			}
			release = &rel
		}
	}

	owned := map[string]bool{}
	if manifest != nil {
		for _, e := range manifest.Entries {
			owned[firstSegment(e.Path)] = true
		}
	}
	if plan != nil {
		for _, op := range plan.Ops {
			owned[firstSegment(op.Path)] = true
		}
	}

	entries := []artifact.Entry{}
	if exists {
		entries, err = r.inventory(ctx, projectDir, owned)
		if err != nil {
			return Site{}, err
		}
	}

	unitSHA := ""
	if uk, err := r.pathKind(ctx, unit); err == nil && uk == "file" {
		unitSHA, err = r.fileSHA256(ctx, unit)
		if err != nil {
			return Site{}, err
		}
	}
	envSHA := ""
	envPath := path.Join(root, ".env")
	if ek, err := r.pathKind(ctx, envPath); err == nil && ek == "file" {
		envSHA, err = r.fileSHA256(ctx, envPath)
		if err != nil {
			return Site{}, err
		}
	}

	return Site{
		Exists:       exists,
		Entries:      entries,
		Manifest:     manifest,
		Plan:         plan,
		Release:      release,
		Unit:         status,
		Enabled:      enabled,
		TimerSHA:     timerSHA,
		ServiceState: serviceState,
		UnitSHA:      unitSHA,
		EnvSHA:       envSHA,
	}, nil
}

func (r *systemdProjectRunner) establish(ctx context.Context, root string, ident ProjectIdentity) error {
	parent := path.Dir(root)
	// Atomic mkdir collision guard: fails if root already exists.
	script := fmt.Sprintf(
		"mkdir -p -m 0755 -- %s && mkdir -m 0755 -- %s",
		ShellQuote(parent), ShellQuote(root),
	)
	res, err := r.execPrivSh(ctx, script)
	if err != nil {
		return err
	}
	if res.ExitCode != 0 {
		if isPermissionDeniedOutput(res.Stdout + "\n" + res.Stderr) {
			return &projectRefused{reason: "permission_denied"}
		}
		return &projectRefused{reason: "namespace_occupied"}
	}
	cleanupOnErr := func() {
		_, _ = r.execPrivSh(ctx, "rm -rf -- "+ShellQuote(root))
	}
	subScript := fmt.Sprintf(
		"mkdir -m 0700 -- %s && mkdir -m 0755 -- %s",
		ShellQuote(path.Join(root, "state")), ShellQuote(path.Join(root, "project")),
	)
	if res, err := r.execPrivSh(ctx, subScript); err != nil {
		cleanupOnErr()
		return err
	} else if res.ExitCode != 0 {
		cleanupOnErr()
		return &projectRefused{reason: "remote_verification_failed"}
	}
	if err := r.writeJSON(ctx, path.Join(root, "state", "identity.json"), ident, 0o600); err != nil {
		cleanupOnErr()
		return err
	}
	return nil
}

func (r *systemdProjectRunner) applyFiles(ctx context.Context, c ProjectCommand, projectDir string, site Site) error {
	before := entriesMap(site.Entries)
	after := entriesMap(c.Manifest.Entries)
	extras := map[string]bool{}
	for _, p := range c.ExtraDeletes {
		extras[p] = true
	}

	for _, op := range c.Plan.Ops {
		rel := op.Path
		optional := op.Action == "delete" && extras[rel]
		if optional {
			if _, ok := before[rel]; !ok {
				continue
			}
		}
		targetPath, err := r.safeRelativePath(ctx, projectDir, rel)
		if err != nil {
			return err
		}
		prior, hasPrior := before[rel]
		curKind, err := r.pathKind(ctx, targetPath)
		if err != nil {
			return err
		}
		if optional && curKind == "" {
			continue
		}
		expectedType := ""
		if hasPrior {
			expectedType = prior.Type
		}
		if curKind != expectedType {
			return &projectRefused{reason: "preview_stale", path: rel}
		}
		if curKind == "file" {
			curSHA, err := r.fileSHA256(ctx, targetPath)
			if err != nil {
				return err
			}
			if curSHA != prior.SHA {
				return &projectRefused{reason: "preview_stale", path: rel}
			}
		}

		if op.Action == "delete" {
			if curKind == "directory" {
				if err := r.removeEmptyDir(ctx, targetPath); err != nil {
					return err
				}
			} else {
				if err := r.removeFile(ctx, targetPath); err != nil {
					return err
				}
			}
			delete(before, rel)
		} else if op.Type == "directory" {
			if res, err := r.execPrivSh(ctx, "mkdir -m 0755 -- "+ShellQuote(targetPath)); err != nil {
				return err
			} else if res.ExitCode != 0 {
				return &projectRefused{reason: "remote_verification_failed", path: rel}
			}
		} else {
			srcPath, err := r.verifyStagedFile(ctx, c.Stage, op.SHA)
			if err != nil {
				return err
			}
			mode := os.FileMode(0o644)
			if e, ok := after[rel]; ok && e.Mode != 0 {
				mode = os.FileMode(e.Mode & 0o777)
			}
			if err := r.installFromStagedPath(ctx, srcPath, targetPath, mode, op.SHA); err != nil {
				return err
			}
		}
	}

	ok, err := r.matchesManifest(ctx, projectDir, c.Manifest.Entries)
	if err != nil {
		return err
	}
	if !ok {
		return &projectRefused{reason: "verification_failed"}
	}

	for i := len(c.Manifest.Entries) - 1; i >= 0; i-- {
		e := c.Manifest.Entries[i]
		p, err := r.safeRelativePath(ctx, projectDir, e.Path)
		if err != nil {
			return err
		}
		mode := e.Mode & 0o777
		if e.Path == c.Executable {
			mode |= 0o111
		}
		if res, err := r.execPrivSh(ctx, fmt.Sprintf("chmod %04o -- %s", mode, ShellQuote(p))); err != nil {
			return err
		} else if res.ExitCode != 0 {
			return &projectRefused{reason: "remote_verification_failed", path: e.Path}
		}
	}
	return nil
}

func (r *systemdProjectRunner) publish(ctx context.Context, c ProjectCommand, root, unit, timer string, site Site, activationAttempted *bool) error {
	projectDir := path.Join(root, "project")
	if err := syncReady(site, timer != ""); err != nil {
		return err
	}
	if site.Plan != nil || site.Manifest == nil {
		return &projectRefused{reason: "verification_failed"}
	}
	ok, err := r.matchesManifest(ctx, projectDir, site.Manifest.Entries)
	if err != nil {
		return err
	}
	if !ok {
		return &projectRefused{reason: "verification_failed"}
	}

	if err := r.writeFileAtomic(ctx, path.Join(root, ".env"), []byte(c.Env), 0o600); err != nil {
		return mapWriteRefusal(err, "env_write_failed", ".env")
	}
	if err := r.writeFileAtomic(ctx, unit, []byte(c.Unit), 0o644); err != nil {
		return mapWriteRefusal(err, "unit_write_failed", path.Base(unit))
	}
	if timer != "" {
		if err := r.writeFileAtomic(ctx, timer, []byte(c.Timer), 0o644); err != nil {
			return mapWriteRefusal(err, "timer_write_failed", path.Base(timer))
		}
	}
	if err := r.systemctlAction(ctx, "reload", unit); err != nil {
		return err
	}
	active := c.Desired == "running" || c.Desired == "enabled"
	target := unit
	if timer != "" {
		target = timer
	}
	if active {
		*activationAttempted = true
		if err := r.systemctlAction(ctx, "enable", target); err != nil {
			return err
		}
		if err := r.systemctlAction(ctx, "start", target); err != nil {
			return err
		}
	} else {
		if err := r.systemctlAction(ctx, "disable", target); err != nil {
			return err
		}
	}

	ready, err := r.inspect(ctx, root, unit, c.Identity)
	if err != nil {
		return err
	}
	if ready.Unit != c.Desired || ready.Enabled != active {
		return &projectRefused{reason: "release_unverified"}
	}
	if ready.UnitSHA != sha256Hex([]byte(c.Unit)) || ready.EnvSHA != sha256Hex([]byte(c.Env)) {
		return &projectRefused{reason: "release_unverified"}
	}
	if timer != "" && ready.TimerSHA != sha256Hex([]byte(c.Timer)) {
		return &projectRefused{reason: "release_unverified"}
	}
	if err := r.writeJSON(ctx, path.Join(root, "state", "release.json"), c.Release, 0o600); err != nil {
		return mapWriteRefusal(err, "receipt_write_failed", "release.json")
	}
	return nil
}

func (r *systemdProjectRunner) ownedUnit(ctx context.Context, unit string, ident ProjectIdentity, exists bool) (string, bool, error) {
	uk, err := r.pathKind(ctx, unit)
	if err != nil {
		return "", false, err
	}
	if uk != "" {
		if !exists || uk != "file" {
			return "", false, &projectRefused{reason: "unit_identity", path: path.Base(unit)}
		}
		data, found, err := r.readFile(ctx, unit)
		if err != nil {
			return "", false, err
		}
		if !found {
			return "", false, &projectRefused{reason: "unit_identity", path: path.Base(unit)}
		}
		firstLine, _, _ := strings.Cut(string(data), "\n")
		if firstLine != "# StackPier workload "+ident.ID {
			return "", false, &projectRefused{reason: "unit_identity", path: path.Base(unit)}
		}
	}
	status, enabled, err := r.systemctlStatus(ctx, unit)
	if err != nil {
		return "", false, err
	}
	if !exists && status != "absent" {
		return "", false, &projectRefused{reason: "namespace_occupied", path: path.Base(unit)}
	}
	return status, enabled, nil
}

func (r *systemdProjectRunner) systemctlStatus(ctx context.Context, unit string) (string, bool, error) {
	name := path.Base(unit)
	res, err := r.execPrivSh(ctx, "systemctl show --all -p Id,LoadState,ActiveState,FragmentPath,UnitFileState,DropInPaths,NeedDaemonReload "+ShellQuote(name))
	if err != nil {
		return "", false, err
	}
	meta := map[string]string{}
	for _, line := range strings.Split(res.Stdout, "\n") {
		if k, v, ok := strings.Cut(line, "="); ok {
			meta[k] = strings.TrimSpace(v)
		}
	}
	if meta["Id"] != name || meta["DropInPaths"] != "" {
		return "", false, &projectRefused{reason: "unit_identity"}
	}
	uk, err := r.pathKind(ctx, unit)
	if err != nil {
		return "", false, err
	}
	if meta["LoadState"] == "not-found" && meta["FragmentPath"] == "" && uk == "" {
		return "absent", false, nil
	}
	if res.ExitCode != 0 || meta["FragmentPath"] != unit || meta["LoadState"] != "loaded" {
		return "", false, &projectRefused{reason: "unit_identity"}
	}
	state := "unknown"
	switch meta["ActiveState"] {
	case "active":
		state = "running"
	case "inactive":
		state = "stopped"
	case "failed":
		state = "failed"
	}
	return state, meta["UnitFileState"] == "enabled", nil
}

func (r *systemdProjectRunner) systemctlAction(ctx context.Context, action, unit string) error {
	name := path.Base(unit)
	if action == "start" || action == "restart" {
		loaded, err := r.execPrivSh(ctx, "systemctl show -p NeedDaemonReload --value "+ShellQuote(name))
		if err != nil {
			return err
		}
		if loaded.ExitCode != 0 || strings.TrimSpace(loaded.Stdout) != "no" {
			return &projectRefused{reason: "unit_reload_required"}
		}
	}
	var cmd string
	if action == "reload" {
		cmd = "systemctl daemon-reload"
	} else {
		cmd = "systemctl " + action + " " + ShellQuote(name)
	}
	res, err := r.execPrivSh(ctx, cmd)
	if err != nil {
		return err
	}
	if res.ExitCode != 0 {
		return &projectRefused{reason: action + "_failed"}
	}
	return nil
}

func (r *systemdProjectRunner) readLogs(ctx context.Context, unit string, ident ProjectIdentity, lines int) (string, error) {
	if lines <= 0 {
		lines = 50
	}
	cmd := fmt.Sprintf(
		"journalctl --no-pager --quiet -n %d %s %s",
		lines,
		ShellQuote("_SYSTEMD_UNIT="+path.Base(unit)),
		ShellQuote("STACKPIER_WORKLOAD_ID="+ident.ID),
	)
	res, err := r.execPrivSh(ctx, cmd)
	if err != nil {
		return "", err
	}
	if res.ExitCode != 0 {
		return "", &projectRefused{reason: "logs_failed"}
	}
	out := res.Stdout
	if len(out) > 524288 {
		out = out[len(out)-524288:]
	}
	return out, nil
}

func (r *systemdProjectRunner) checkCalendar(ctx context.Context, expr string) error {
	res, err := r.execPrivSh(ctx, "systemd-analyze calendar -- "+ShellQuote(expr))
	if err != nil {
		return err
	}
	if res.ExitCode == 127 {
		return &projectRefused{reason: "calendar_unavailable"}
	}
	if res.ExitCode != 0 {
		return &projectRefused{reason: "invalid_calendar"}
	}
	return nil
}

func (r *systemdProjectRunner) stopSchedule(ctx context.Context, timer string) error {
	if err := r.systemctlAction(ctx, "stop", timer); err != nil {
		return err
	}
	if err := r.systemctlAction(ctx, "disable", timer); err != nil {
		return err
	}
	st, en, err := r.systemctlStatus(ctx, timer)
	if err != nil {
		return err
	}
	if st != "stopped" || en {
		return &projectRefused{reason: "stop_failed", path: path.Base(timer)}
	}
	return nil
}

func (r *systemdProjectRunner) pauseSchedule(ctx context.Context, root, unit, timer string, ident ProjectIdentity, before Site) (Site, error) {
	if jobBusy(before) {
		return Site{}, &projectRefused{reason: "timer_running"}
	}
	if before.Unit == "absent" {
		return before, nil
	}
	if err := r.stopSchedule(ctx, timer); err != nil {
		_ = r.restoreSchedule(ctx, root, unit, timer, ident, before, before.Unit, before.Enabled)
		return Site{}, err
	}
	paused, err := r.inspect(ctx, root, unit, ident)
	if err != nil {
		_ = r.restoreSchedule(ctx, root, unit, timer, ident, before, before.Unit, before.Enabled)
		return Site{}, err
	}
	if jobBusy(paused) {
		_ = r.restoreSchedule(ctx, root, unit, timer, ident, before, before.Unit, before.Enabled)
		return Site{}, &projectRefused{reason: "timer_running"}
	}
	if !entriesEqual(paused.Entries, before.Entries) {
		_ = r.restoreSchedule(ctx, root, unit, timer, ident, before, before.Unit, before.Enabled)
		return Site{}, &projectRefused{reason: "preview_stale"}
	}
	return paused, nil
}

func (r *systemdProjectRunner) restoreSchedule(ctx context.Context, root, unit, timer string, ident ProjectIdentity, before Site, prior string, autostart bool) error {
	now, err := r.inspect(ctx, root, unit, ident)
	if err != nil {
		return &projectRefused{reason: "timer_restore_failed"}
	}
	if now.TimerSHA != before.TimerSHA || now.UnitSHA != before.UnitSHA || now.EnvSHA != before.EnvSHA ||
		!jsonEqual(now.Manifest, before.Manifest) || !jsonEqual(now.Plan, before.Plan) || !jsonEqual(now.Release, before.Release) {
		return &projectRefused{reason: "timer_restore_failed"}
	}
	if autostart && !now.Enabled {
		if err := r.systemctlAction(ctx, "enable", timer); err != nil {
			return &projectRefused{reason: "timer_restore_failed"}
		}
	}
	if prior == "enabled" && now.Unit != "enabled" {
		if err := r.systemctlAction(ctx, "start", timer); err != nil {
			return &projectRefused{reason: "timer_restore_failed"}
		}
	}
	restored, err := r.inspect(ctx, root, unit, ident)
	if err != nil || restored.Unit != prior || restored.Enabled != autostart {
		return &projectRefused{reason: "timer_restore_failed"}
	}
	return nil
}

func (r *systemdProjectRunner) timerFailure(ctx context.Context, c ProjectCommand, root, unit string, activationAttempted bool) string {
	site, err := r.inspect(ctx, root, unit, c.Identity)
	if err != nil {
		return "unconfirmed"
	}
	if jsonEqual(site.Release, c.Release) {
		return "unconfirmed"
	}
	if (site.Unit == "disabled" || site.Unit == "absent") && !site.Enabled {
		return "disabled"
	}
	if !activationAttempted || site.TimerSHA != sha256Hex([]byte(c.Timer)) {
		return "unconfirmed"
	}
	timer := strings.TrimSuffix(unit, ".service") + ".timer"
	if err := r.stopSchedule(ctx, timer); err != nil {
		return "unconfirmed"
	}
	now, err := r.inspect(ctx, root, unit, c.Identity)
	if err == nil && now.Unit == "disabled" && !now.Enabled {
		return "disabled"
	}
	return "unconfirmed"
}

func (r *systemdProjectRunner) checkStage(ctx context.Context, stage, owner string, discard bool) error {
	stage = path.Clean(stage)
	if !reStageName.MatchString(path.Base(stage)) || !reStageOwner.MatchString(owner) {
		return &projectRefused{reason: "invalid_stage"}
	}
	marker := path.Join(stage, ".owner-"+owner)
	script := fmt.Sprintf(`stage=%s
marker=%s
if [ ! -e "$stage" ] && [ ! -L "$stage" ]; then exit 0; fi
if [ -L "$stage" ] || [ ! -d "$stage" ]; then exit 42; fi
if [ -L "$marker" ] || [ ! -f "$marker" ]; then exit 42; fi
uid=$(id -u)
suid=$(stat -c '%%u' "$stage") || exit 42
muid=$(stat -c '%%u' "$marker") || exit 42
smode=$(stat -c '%%a' "$stage") || exit 42
msize=$(stat -c '%%s' "$marker") || exit 42
if [ "$suid" != "$uid" ] || [ "$muid" != "$uid" ] || [ "$smode" != "700" ] || [ "$msize" != "0" ]; then exit 42; fi
for f in "$stage"/* "$stage"/.[!.]* "$stage"/..?*; do
  [ -e "$f" ] || [ -L "$f" ] || continue
  [ "$f" = "$marker" ] && continue
  base=$(basename "$f")
  case "$base" in
    *[!0-9a-f]*) exit 42 ;;
  esac
  [ "${#base}" = "64" ] || exit 42
  if [ -L "$f" ] || [ ! -f "$f" ]; then exit 42; fi
done
if [ %q = "1" ]; then
  rm -rf -- "$stage" || exit 42
fi`, ShellQuote(stage), ShellQuote(marker), boolFlag(discard))
	res, err := r.execLoginSh(ctx, script)
	if err != nil {
		return err
	}
	if res.ExitCode != 0 {
		return &projectRefused{reason: "invalid_stage"}
	}
	return nil
}

func (r *systemdProjectRunner) verifyStagedFile(ctx context.Context, stage, checksum string) (string, error) {
	if !reHexSHA256.MatchString(checksum) {
		return "", &projectRefused{reason: "invalid_stage"}
	}
	sk, err := r.pathKind(ctx, stage)
	if err != nil {
		return "", err
	}
	if sk != "directory" {
		return "", &projectRefused{reason: "invalid_stage"}
	}
	src := path.Join(stage, checksum)
	got, err := r.fileSHA256(ctx, src)
	if err != nil {
		return "", &projectRefused{reason: "transfer_mismatch"}
	}
	if got != checksum {
		return "", &projectRefused{reason: "transfer_mismatch"}
	}
	return src, nil
}

func (r *systemdProjectRunner) removalInventory(ctx context.Context, root string, site Site, full bool) ([]artifact.Entry, map[string]bool, error) {
	stateDir := path.Join(root, "state")
	projectDir := path.Join(root, "project")
	rootNames, err := r.listDirNames(ctx, root)
	if err != nil {
		return nil, nil, err
	}
	for _, name := range rootNames {
		if name != "state" && name != "project" && name != ".env" {
			return nil, nil, &projectRefused{reason: "unknown_instance_content"}
		}
	}
	stateNames, err := r.listDirNames(ctx, stateDir)
	if err != nil {
		return nil, nil, err
	}
	for _, name := range stateNames {
		switch name {
		case "identity.json", "version.json", "sync-plan.json", "release.json", "restore.json":
		default:
			return nil, nil, &projectRefused{reason: "unknown_state"}
		}
	}
	owned := map[string]bool{}
	if site.Manifest != nil {
		for _, e := range site.Manifest.Entries {
			owned[firstSegment(e.Path)] = true
		}
	}
	if site.Plan != nil {
		for _, op := range site.Plan.Ops {
			owned[firstSegment(op.Path)] = true
		}
	}
	if full {
		projNames, err := r.listDirNames(ctx, projectDir)
		if err != nil {
			return nil, nil, err
		}
		for _, n := range projNames {
			owned[n] = true
		}
	}
	entries, err := r.inventory(ctx, projectDir, owned)
	if err != nil {
		return nil, nil, err
	}
	return entries, owned, nil
}

func (r *systemdProjectRunner) removeFiles(ctx context.Context, root string, site Site, full bool) error {
	stateDir := path.Join(root, "state")
	projectDir := path.Join(root, "project")
	entries, owned, err := r.removalInventory(ctx, root, site, full)
	if err != nil {
		return err
	}
	for i := len(entries) - 1; i >= 0; i-- {
		e := entries[i]
		if !owned[firstSegment(e.Path)] {
			continue
		}
		p, err := r.safeRelativePath(ctx, projectDir, e.Path)
		if err != nil {
			return err
		}
		if e.Type == "directory" {
			if err := r.removeEmptyDir(ctx, p); err != nil {
				return err
			}
		} else {
			if err := r.removeFile(ctx, p); err != nil {
				return err
			}
		}
	}
	for _, p := range []string{
		path.Join(root, ".env"),
		path.Join(stateDir, "release.json"),
		path.Join(stateDir, "sync-plan.json"),
		path.Join(stateDir, "version.json"),
	} {
		if k, err := r.pathKind(ctx, p); err != nil {
			return err
		} else if k != "" {
			if err := r.removeFile(ctx, p); err != nil {
				return err
			}
		}
	}
	if full {
		if err := r.removeEmptyDir(ctx, projectDir); err != nil {
			return err
		}
		if k, err := r.pathKind(ctx, path.Join(stateDir, "restore.json")); err == nil && k != "" {
			if err := r.removeFile(ctx, path.Join(stateDir, "restore.json")); err != nil {
				return err
			}
		}
		if err := r.removeFile(ctx, path.Join(stateDir, "identity.json")); err != nil {
			return err
		}
		if err := r.removeEmptyDir(ctx, stateDir); err != nil {
			return err
		}
		if err := r.removeEmptyDir(ctx, root); err != nil {
			return err
		}
	}
	return nil
}

func (r *systemdProjectRunner) inventory(ctx context.Context, projectDir string, owned map[string]bool) ([]artifact.Entry, error) {
	var result []artifact.Entry
	var visit func(dir, relPrefix string) error
	visit = func(dir, relPrefix string) error {
		script := fmt.Sprintf(`dir=%s
for p in "$dir"/* "$dir"/.[!.]* "$dir"/..?*; do
  [ -e "$p" ] || [ -L "$p" ] || continue
  base=$(basename "$p")
  if [ -L "$p" ]; then printf 'LINK|%%s\n' "$base"; exit 0; fi
  if [ -d "$p" ]; then
    mode=$(stat -c '%%a' "$p") || exit 1
    printf 'DIR|%%s|%%s\n' "$base" "$mode"
  elif [ -f "$p" ]; then
    mode=$(stat -c '%%a' "$p") || exit 1
    nlink=$(stat -c '%%h' "$p") || exit 1
    printf 'FILE|%%s|%%s|%%s\n' "$base" "$mode" "$nlink"
  else
    printf 'OTHER|%%s\n' "$base"; exit 0
  fi
done`, ShellQuote(dir))
		res, err := r.execPrivSh(ctx, script)
		if err != nil {
			return err
		}
		if res.ExitCode != 0 {
			return &projectRefused{reason: "remote_verification_failed"}
		}
		type item struct {
			kind  string
			name  string
			mode  uint32
			nlink int
		}
		var items []item
		for _, line := range strings.Split(strings.TrimSpace(res.Stdout), "\n") {
			if line == "" {
				continue
			}
			parts := strings.Split(line, "|")
			switch parts[0] {
			case "LINK", "OTHER":
				return &projectRefused{reason: "unsafe_entry", path: parts[1]}
			case "DIR":
				m, _ := strconv.ParseUint(parts[2], 8, 32)
				items = append(items, item{kind: "directory", name: parts[1], mode: uint32(m & 0o777)})
			case "FILE":
				m, _ := strconv.ParseUint(parts[2], 8, 32)
				nl, _ := strconv.Atoi(parts[3])
				if nl != 1 {
					return &projectRefused{reason: "unsafe_entry", path: parts[1]}
				}
				items = append(items, item{kind: "file", name: parts[1], mode: uint32(m & 0o777), nlink: nl})
			}
		}
		sort.Slice(items, func(i, j int) bool { return items[i].name < items[j].name })
		for _, it := range items {
			rel := it.name
			if relPrefix != "" {
				rel = relPrefix + "/" + it.name
			}
			entry := artifact.Entry{Path: rel, Type: it.kind, Mode: it.mode}
			fullPath := path.Join(dir, it.name)
			if owned[firstSegment(rel)] {
				if it.kind == "file" {
					sum, err := r.fileSHA256(ctx, fullPath)
					if err != nil {
						return err
					}
					entry.SHA = sum
				}
				result = append(result, entry)
				if it.kind == "directory" {
					if err := visit(fullPath, rel); err != nil {
						return err
					}
				}
			} else {
				result = append(result, entry)
			}
		}
		return nil
	}
	if err := visit(projectDir, ""); err != nil {
		return nil, err
	}
	if result == nil {
		result = []artifact.Entry{}
	}
	return result, nil
}

func (r *systemdProjectRunner) matchesManifest(ctx context.Context, projectDir string, entries []artifact.Entry) (bool, error) {
	expected := entriesMap(entries)
	owned := map[string]bool{}
	for p := range expected {
		owned[firstSegment(p)] = true
	}
	actualList, err := r.inventory(ctx, projectDir, owned)
	if err != nil {
		return false, err
	}
	actual := map[string]artifact.Entry{}
	for _, e := range actualList {
		if owned[firstSegment(e.Path)] {
			actual[e.Path] = e
		}
	}
	if len(expected) != len(actual) {
		return false, nil
	}
	for p, e := range expected {
		a, ok := actual[p]
		if !ok || a.Type != e.Type || a.SHA != e.SHA {
			return false, nil
		}
	}
	return true, nil
}

func (r *systemdProjectRunner) safeRelativePath(ctx context.Context, base, rel string) (string, error) {
	if rel == "" || strings.Contains(rel, "\\") {
		return "", &projectRefused{reason: "invalid_path"}
	}
	parts := strings.Split(rel, "/")
	for _, part := range parts {
		if part == "" || part == "." || part == ".." {
			return "", &projectRefused{reason: "invalid_path"}
		}
	}
	cur := base
	for _, part := range parts[:len(parts)-1] {
		cur = path.Join(cur, part)
		k, err := r.pathKind(ctx, cur)
		if err != nil {
			return "", err
		}
		if k != "directory" {
			return "", &projectRefused{reason: "unsafe_entry", path: rel}
		}
	}
	return path.Join(base, rel), nil
}

func (r *systemdProjectRunner) pathKind(ctx context.Context, p string) (string, error) {
	script := fmt.Sprintf(`p=%s
if [ -L "$p" ]; then echo LINK; exit 0; fi
if [ ! -e "$p" ]; then echo NONE; exit 0; fi
if [ -d "$p" ]; then echo DIR; exit 0; fi
if [ -f "$p" ]; then
  nl=$(stat -c '%%h' "$p") || exit 1
  if [ "$nl" = "1" ]; then echo FILE; else echo UNSAFE; fi
  exit 0
fi
echo UNSAFE`, ShellQuote(p))
	res, err := r.execPrivSh(ctx, script)
	if err != nil {
		return "", err
	}
	if res.ExitCode != 0 {
		if isPermissionDeniedOutput(res.Stdout + "\n" + res.Stderr) {
			return "", &projectRefused{reason: "permission_denied"}
		}
		return "", &projectRefused{reason: "remote_verification_failed"}
	}
	switch strings.TrimSpace(res.Stdout) {
	case "NONE":
		return "", nil
	case "DIR":
		return "directory", nil
	case "FILE":
		return "file", nil
	default:
		return "", &projectRefused{reason: "unsafe_entry", path: path.Base(p)}
	}
}

func (r *systemdProjectRunner) fileSHA256(ctx context.Context, p string) (string, error) {
	k, err := r.pathKind(ctx, p)
	if err != nil {
		return "", err
	}
	if k != "file" {
		return "", &projectRefused{reason: "unsafe_entry", path: path.Base(p)}
	}
	res, err := r.execPrivSh(ctx, "sha256sum -- "+ShellQuote(p))
	if err != nil {
		return "", err
	}
	if res.ExitCode != 0 {
		return "", &projectRefused{reason: "remote_verification_failed", path: path.Base(p)}
	}
	fields := strings.Fields(res.Stdout)
	if len(fields) == 0 || !reHexSHA256.MatchString(fields[0]) {
		return "", &projectRefused{reason: "remote_verification_failed", path: path.Base(p)}
	}
	return fields[0], nil
}

func (r *systemdProjectRunner) readFile(ctx context.Context, p string) ([]byte, bool, error) {
	k, err := r.pathKind(ctx, p)
	if err != nil {
		return nil, false, err
	}
	if k == "" {
		return nil, false, nil
	}
	if k != "file" {
		return nil, false, &projectRefused{reason: "unsafe_entry", path: path.Base(p)}
	}
	res, err := r.execPrivSh(ctx, "cat -- "+ShellQuote(p))
	if err != nil {
		return nil, false, err
	}
	if res.ExitCode != 0 {
		return nil, false, &projectRefused{reason: "remote_verification_failed", path: path.Base(p)}
	}
	return []byte(res.Stdout), true, nil
}

func (r *systemdProjectRunner) readJSON(ctx context.Context, p string, dst any) (bool, error) {
	data, found, err := r.readFile(ctx, p)
	if err != nil || !found {
		return found, err
	}
	if err := json.Unmarshal(data, dst); err != nil {
		return false, &projectRefused{reason: "record_corrupt", path: "state/" + path.Base(p)}
	}
	return true, nil
}

func (r *systemdProjectRunner) writeJSON(ctx context.Context, p string, v any, mode os.FileMode) error {
	data, err := json.Marshal(v)
	if err != nil {
		return err
	}
	return r.writeFileAtomic(ctx, p, data, mode)
}

func (r *systemdProjectRunner) writeFileAtomic(ctx context.Context, dest string, data []byte, mode os.FileMode) error {
	k, err := r.pathKind(ctx, dest)
	if err != nil {
		return err
	}
	if k != "" && k != "file" {
		return &projectRefused{reason: "unsafe_entry", path: path.Base(dest)}
	}
	suffix, err := r.d.randHex(6)
	if err != nil {
		return err
	}
	destTmp := path.Join(path.Dir(dest), ".stackpier.tmp."+suffix)
	expectedSHA := sha256Hex(data)

	if r.d.uploader != nil {
		stageFile := path.Join("/tmp", ".stackpier-upload-"+suffix)
		if err := r.d.uploadFile(ctx, r.target, stageFile, bytes.NewReader(data)); err != nil {
			return err
		}
		return r.installFile(ctx, stageFile, dest, mode, expectedSHA, true)
	}

	b64 := base64.StdEncoding.EncodeToString(data)
	script := fmt.Sprintf(
		"umask 077 && printf '%%s' %s | base64 -d > %s && chmod %04o -- %s && mv -Tf -- %s %s || { rm -f -- %s; exit 1; }",
		ShellQuote(b64), ShellQuote(destTmp), mode&0o777, ShellQuote(destTmp),
		ShellQuote(destTmp), ShellQuote(dest), ShellQuote(destTmp),
	)
	res, err := r.execPrivSh(ctx, script)
	if err != nil {
		return err
	}
	if res.ExitCode != 0 {
		if isPermissionDeniedOutput(res.Stdout + "\n" + res.Stderr) {
			return &projectRefused{reason: "permission_denied"}
		}
		return &projectRefused{reason: "remote_verification_failed", path: path.Base(dest)}
	}
	return nil
}

func (r *systemdProjectRunner) installFromStagedPath(ctx context.Context, srcPath, dest string, mode os.FileMode, expectedSHA string) error {
	return r.installFile(ctx, srcPath, dest, mode, expectedSHA, false)
}

func (r *systemdProjectRunner) installFile(ctx context.Context, srcPath, dest string, mode os.FileMode, expectedSHA string, consumeUpload bool) error {
	// Only our shell can confirm cleanup. A preflight error, SSH failure or
	// rejected sudo may prevent the remote cleanup block from running.
	const failedButCleaned = 73
	cleanupPending := consumeUpload
	if consumeUpload {
		defer func() {
			if cleanupPending {
				cleanupCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
				defer cancel()
				_, _ = r.execLoginSh(cleanupCtx, "rm -f -- "+ShellQuote(srcPath))
			}
		}()
	}
	k, err := r.pathKind(ctx, dest)
	if err != nil {
		return err
	}
	if k != "" && k != "file" {
		return &projectRefused{reason: "unsafe_entry", path: path.Base(dest)}
	}
	suffix, err := r.d.randHex(6)
	if err != nil {
		return err
	}
	destTmp := path.Join(path.Dir(dest), ".stackpier.tmp."+suffix)
	// Remove the one-use SFTP copy before publishing. A manager crash after
	// rename must not leave the upload behind. Shared stage files stay intact.
	cleanup := ""
	onFailure := "rm -f -- " + ShellQuote(destTmp)
	if consumeUpload {
		cleanup = "rm -f -- " + ShellQuote(srcPath) + " && "
		onFailure += fmt.Sprintf(" %s && exit %d", ShellQuote(srcPath), failedButCleaned)
	}
	script := fmt.Sprintf(
		"install -m %04o -T -- %s %s && got=$(sha256sum -- %s | awk '{print $1}') && [ \"$got\" = %s ] && %smv -Tf -- %s %s || { %s; exit 1; }",
		mode&0o777, ShellQuote(srcPath), ShellQuote(destTmp),
		ShellQuote(destTmp), ShellQuote(expectedSHA), cleanup,
		ShellQuote(destTmp), ShellQuote(dest), onFailure,
	)
	res, err := r.execPrivSh(ctx, script)
	if err != nil {
		return err
	}
	if res.ExitCode == 0 || res.ExitCode == failedButCleaned {
		cleanupPending = false
	}
	if res.ExitCode != 0 {
		if isPermissionDeniedOutput(res.Stdout + "\n" + res.Stderr) {
			return &projectRefused{reason: "permission_denied"}
		}
		return &projectRefused{reason: "transfer_mismatch", path: path.Base(dest)}
	}
	return nil
}

func (r *systemdProjectRunner) removeFile(ctx context.Context, p string) error {
	res, err := r.execPrivSh(ctx, "rm -f -- "+ShellQuote(p))
	if err != nil {
		return err
	}
	if res.ExitCode != 0 {
		return &projectRefused{reason: "remote_verification_failed", path: path.Base(p)}
	}
	return nil
}

func (r *systemdProjectRunner) removeEmptyDir(ctx context.Context, p string) error {
	res, err := r.execPrivSh(ctx, "rmdir -- "+ShellQuote(p))
	if err != nil {
		return err
	}
	if res.ExitCode != 0 {
		return &projectRefused{reason: "remote_verification_failed", path: path.Base(p)}
	}
	return nil
}

func (r *systemdProjectRunner) listDirNames(ctx context.Context, dir string) ([]string, error) {
	script := fmt.Sprintf(`dir=%s
for p in "$dir"/* "$dir"/.[!.]* "$dir"/..?*; do
  [ -e "$p" ] || [ -L "$p" ] || continue
  basename "$p"
done`, ShellQuote(dir))
	res, err := r.execPrivSh(ctx, script)
	if err != nil {
		return nil, err
	}
	if res.ExitCode != 0 {
		return nil, &projectRefused{reason: "remote_verification_failed", path: path.Base(dir)}
	}
	var names []string
	for _, line := range strings.Split(strings.TrimSpace(res.Stdout), "\n") {
		if line != "" {
			names = append(names, line)
		}
	}
	sort.Strings(names)
	return names, nil
}

func (r *systemdProjectRunner) isExecutableFile(ctx context.Context, p string) (bool, error) {
	k, err := r.pathKind(ctx, p)
	if err != nil || k != "file" {
		return false, err
	}
	res, err := r.execPrivSh(ctx, "test -x "+ShellQuote(p))
	if err != nil {
		return false, err
	}
	return res.ExitCode == 0, nil
}

func mapWriteRefusal(err error, reason, name string) error {
	var ref *projectRefused
	if errors.As(err, &ref) && (ref.reason == "unsafe_entry" || ref.reason == "permission_denied") {
		return ref
	}
	return &projectRefused{reason: reason, path: name}
}

func jobBusy(site Site) bool {
	return site.ServiceState != "absent" && site.ServiceState != "stopped" && site.ServiceState != "failed"
}

func syncReady(site Site, isTimer bool) error {
	if isTimer {
		if jobBusy(site) {
			return &projectRefused{reason: "timer_running"}
		}
		if (site.Unit != "disabled" && site.Unit != "absent") || site.Enabled {
			return &projectRefused{reason: "timer_active"}
		}
		return nil
	}
	if site.Unit != "stopped" && site.Unit != "absent" {
		return &projectRefused{reason: "unit_running"}
	}
	return nil
}

func siteMatchesExpected(site, exp Site) bool {
	return site.Exists == exp.Exists &&
		site.UnitSHA == exp.UnitSHA &&
		site.TimerSHA == exp.TimerSHA &&
		site.EnvSHA == exp.EnvSHA &&
		jsonEqual(site.Manifest, exp.Manifest) &&
		jsonEqual(site.Plan, exp.Plan) &&
		jsonEqual(site.Release, exp.Release)
}

func jsonEqual(a, b any) bool {
	ba, _ := json.Marshal(a)
	bb, _ := json.Marshal(b)
	return bytes.Equal(ba, bb)
}

func entriesMap(entries []artifact.Entry) map[string]artifact.Entry {
	m := make(map[string]artifact.Entry, len(entries))
	for _, e := range entries {
		m[e.Path] = e
	}
	return m
}

func entriesEqual(a, b []artifact.Entry) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

func pathAncestors(p string) []string {
	cur := path.Clean(p)
	var rev []string
	for {
		rev = append(rev, cur)
		parent := path.Dir(cur)
		if parent == cur {
			break
		}
		cur = parent
	}
	for i, j := 0, len(rev)-1; i < j; i, j = i+1, j-1 {
		rev[i], rev[j] = rev[j], rev[i]
	}
	return rev
}

func firstSegment(rel string) string {
	seg, _, _ := strings.Cut(rel, "/")
	return seg
}

func sha256Hex(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

func boolFlag(b bool) string {
	if b {
		return "1"
	}
	return "0"
}

var _ io.Reader = (*bytes.Reader)(nil)
