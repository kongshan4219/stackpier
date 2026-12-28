package driver

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path"
	"sort"
	"strconv"
	"strings"

	"github.com/kongshan4219/stackpier/internal/artifact"
)

const composeLogsMaxBytes = 524288

func (d *remoteDriver) projectComposeGo(ctx context.Context, ref WorkloadRef, c ProjectCommand) (Site, error) {
	if d == nil || d.exec == nil {
		return Site{}, errors.New("remote command channel unavailable")
	}
	ns, err := ValidateComposeNamespace(ref.ManagedRoot, ref.Slug, "", ref.WorkloadDir)
	if err != nil {
		return Site{}, err
	}
	if !reProjectSlug.MatchString(ns.Slug) {
		return Site{}, validationError("slug", "invalid_slug", "工作负载标识无效")
	}
	r := &systemdProjectRunner{
		d:      d,
		target: ref.Target,
	}
	res, transportErr := r.composeReply(ctx, ref.ManagedRoot, ns.WorkloadDir, ns.Slug, c)
	if transportErr != nil {
		return Site{}, mapRemoteError(transportErr)
	}
	if res.Error != "" {
		return res, projectSiteError(res)
	}
	return res, nil
}

func (r *systemdProjectRunner) composeReply(ctx context.Context, managedRoot, root, slug string, c ProjectCommand) (Site, error) {
	site, err := r.composeDispatch(ctx, managedRoot, root, slug, c)
	if err == nil {
		return site, nil
	}
	var ref *projectRefused
	if !errors.As(err, &ref) {
		return Site{}, err
	}
	return Site{Error: ref.reason, Path: ref.path, Service: ref.service}, nil
}

func (r *systemdProjectRunner) composeDispatch(ctx context.Context, managedRoot, root, slug string, c ProjectCommand) (Site, error) {
	switch c.Op {
	case "check_stage", "discard_stage":
		if err := r.checkStage(ctx, c.Stage, c.StageOwner, c.Op == "discard_stage"); err != nil {
			return Site{}, err
		}
		return Site{}, nil
	case "verify":
		for _, h := range c.Hashes {
			if _, err := r.verifyStagedFile(ctx, c.Stage, h); err != nil {
				return Site{}, err
			}
		}
		return Site{}, nil
	}

	if err := r.checkComposeHost(ctx, root); err != nil {
		return Site{}, err
	}
	if err := r.checkDockerCompose(ctx); err != nil {
		return Site{}, err
	}

	composeFile := ""
	if c.Compose != nil {
		composeFile = c.Compose.File
	}

	switch c.Op {
	case "inspect", "precheck", "restore_status", "restore_reconcile":
		site, err := r.composeInspect(ctx, root, slug, c, composeFile)
		if err != nil {
			return Site{}, err
		}
		if c.Op == "precheck" && c.Mode == "full" && site.Exists {
			if _, err := r.removalMountTable(ctx, root); err != nil {
				return Site{}, err
			}
			if err := r.removalAutoRemove(ctx, slug); err != nil {
				return Site{}, err
			}
		}
		if c.Op == "restore_reconcile" && site.Restore != nil && site.Restore.Phase == "publish_intent" {
			rel := site.Release
			if rel != nil && rel.Task == site.Restore.Task && rel.Version == site.Restore.Version && rel.Revision == site.Restore.Revision &&
				(site.Unit == "running" || site.Unit == "stopped") {
				receipt, err := r.restoreFinish(ctx, root, site.Restore, site.Unit == "stopped")
				if err != nil {
					return Site{}, err
				}
				site.Restore = receipt
			}
		}
		return site, nil

	case "sync":
		return r.composeSync(ctx, root, slug, c, composeFile)

	case "publish":
		return r.composePublish(ctx, root, slug, c, composeFile)

	case "start", "stop", "restart":
		return r.composeControl(ctx, root, slug, c, composeFile)

	case "logs":
		return r.composeLogs(ctx, root, slug, c)

	case "remove":
		return r.composeRemove(ctx, managedRoot, root, slug, c, composeFile)

	default:
		return Site{}, &projectRefused{reason: "unsupported_operation"}
	}
}

func (r *systemdProjectRunner) checkComposeHost(ctx context.Context, root string) error {
	res, err := r.execPrivSh(ctx, "id -u")
	if err != nil {
		return err
	}
	if res.ExitCode != 0 || strings.TrimSpace(res.Stdout) != "0" {
		return &projectRefused{reason: "permission_denied"}
	}
	ancestors := pathAncestors(root)
	args := make([]string, 0, len(ancestors))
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
	return nil
}

func (r *systemdProjectRunner) checkDockerCompose(ctx context.Context) error {
	res, err := r.execPrivSh(ctx, "docker compose version --short")
	if err != nil {
		return err
	}
	if res.ExitCode != 0 {
		combined := res.Stdout + "\n" + res.Stderr
		if isDockerPermissionDeniedOutput(combined) {
			return &projectRefused{reason: "permission_denied"}
		}
		return &projectRefused{reason: "docker_unavailable"}
	}
	ver := strings.TrimPrefix(strings.TrimSpace(res.Stdout), "v")
	major, _, _ := strings.Cut(ver, ".")
	n, err := strconv.Atoi(major)
	if err != nil || n < 2 {
		return &projectRefused{reason: "docker_unavailable"}
	}
	return nil
}

func (r *systemdProjectRunner) runDockerCompose(ctx context.Context, args []string, failReason string) (string, error) {
	quoted := make([]string, 0, len(args)+2)
	quoted = append(quoted, "docker", "compose")
	for _, a := range args {
		quoted = append(quoted, ShellQuote(a))
	}
	res, err := r.execPrivSh(ctx, strings.Join(quoted, " "))
	if err != nil {
		return "", err
	}
	if res.ExitCode != 0 {
		combined := res.Stdout + "\n" + res.Stderr
		if isDockerPermissionDeniedOutput(combined) {
			return "", &projectRefused{reason: "permission_denied"}
		}
		if isDockerUnavailableOutput(combined) {
			return "", &projectRefused{reason: "docker_unavailable"}
		}
		return combined, &projectRefused{reason: failReason}
	}
	return res.Stdout, nil
}

func (r *systemdProjectRunner) verifyComposeIdentity(ctx context.Context, root string, ident ProjectIdentity) (bool, error) {
	k, err := r.pathKind(ctx, root)
	if err != nil || k == "" {
		return false, err
	}
	if k != "directory" {
		return false, &projectRefused{reason: "unsafe_entry", path: path.Base(root)}
	}
	stateDir := path.Join(root, "state")
	sk, err := r.pathKind(ctx, stateDir)
	if err != nil {
		return false, err
	}
	if sk != "directory" {
		return false, &projectRefused{reason: "identity_mismatch", path: "state/identity.json"}
	}
	var stored ProjectIdentity
	found, err := r.readJSON(ctx, path.Join(stateDir, "identity.json"), &stored)
	if err != nil {
		return false, err
	}
	if !found || !jsonEqual(stored, ident) {
		return false, &projectRefused{reason: "identity_mismatch", path: "state/identity.json"}
	}
	return true, nil
}

func (r *systemdProjectRunner) composeFileArgs(ctx context.Context, root, slug, composeFile string) ([]string, error) {
	projectDir := path.Join(root, "project")
	filePath, err := r.safeRelativePath(ctx, projectDir, composeFile)
	if err != nil {
		return nil, err
	}
	fk, err := r.pathKind(ctx, filePath)
	if err != nil {
		return nil, err
	}
	if fk != "file" {
		return nil, &projectRefused{reason: "compose_config", path: composeFile}
	}
	fileDir := path.Dir(filePath)
	args := []string{"-p", ManagedComposeProjectName(slug), "--project-directory", fileDir}
	if localEnv := path.Join(fileDir, ".env"); localEnv != path.Join(root, ".env") {
		if k, err := r.pathKind(ctx, localEnv); err == nil && k == "file" {
			args = append(args, "--env-file", localEnv)
		}
	}
	rootEnv := path.Join(root, ".env")
	if k, err := r.pathKind(ctx, rootEnv); err == nil && k == "file" {
		args = append(args, "--env-file", rootEnv)
	}
	args = append(args, "-f", filePath)
	return args, nil
}

type composePSRow struct {
	ID       string `json:"ID"`
	Name     string `json:"Name"`
	Service  string `json:"Service"`
	Image    string `json:"Image"`
	State    string `json:"State"`
	Health   string `json:"Health"`
	ExitCode *int   `json:"ExitCode"`
	Labels   string `json:"Labels"`
}

func parseComposePSRows(raw string) ([]composePSRow, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return nil, nil
	}
	if strings.HasPrefix(trimmed, "[") {
		var rows []composePSRow
		if err := json.Unmarshal([]byte(trimmed), &rows); err != nil {
			return nil, err
		}
		return rows, nil
	}
	var rows []composePSRow
	for _, line := range strings.Split(trimmed, "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		var row composePSRow
		if err := json.Unmarshal([]byte(line), &row); err != nil {
			return nil, err
		}
		rows = append(rows, row)
	}
	return rows, nil
}

func (r *systemdProjectRunner) composePS(ctx context.Context, slug, composeFile string) ([]ProjectService, ComposeProof, string, error) {
	out, err := r.runDockerCompose(ctx, []string{"-p", ManagedComposeProjectName(slug), "ps", "-a", "--format", "json"}, "docker_unavailable")
	if err != nil {
		return nil, ComposeProof{File: composeFile}, "unknown", err
	}
	rows, err := parseComposePSRows(out)
	if err != nil {
		return nil, ComposeProof{File: composeFile}, "unknown", &projectRefused{reason: "docker_unavailable"}
	}
	bySvc := map[string][]ProjectContainer{}
	var ids []string
	hasRunning, hasFailed, hasAny := false, false, false
	for _, row := range rows {
		if strings.Contains(row.Labels, "com.docker.compose.oneoff=True") {
			continue
		}
		hasAny = true
		state := strings.ToLower(strings.TrimSpace(row.State))
		healthVal := strings.ToLower(strings.TrimSpace(row.Health))
		var health *string
		if healthVal != "" {
			h := healthVal
			health = &h
		} else if state == "running" {
			none := "none"
			health = &none
		}
		switch state {
		case "running":
			hasRunning = true
			if healthVal == "unhealthy" {
				hasFailed = true
			}
		case "restarting", "dead":
			hasFailed = true
		case "exited":
			if row.ExitCode != nil && *row.ExitCode != 0 {
				hasFailed = true
			}
		}
		c := ProjectContainer{
			ID:     row.ID,
			Image:  row.Image,
			Name:   row.Name,
			State:  state,
			Health: health,
			Exit:   row.ExitCode,
		}
		bySvc[row.Service] = append(bySvc[row.Service], c)
		if row.ID != "" {
			ids = append(ids, row.ID)
		}
	}
	sort.Strings(ids)
	svcNames := make([]string, 0, len(bySvc))
	for name := range bySvc {
		svcNames = append(svcNames, name)
	}
	sort.Strings(svcNames)
	services := make([]ProjectService, 0, len(svcNames))
	for _, name := range svcNames {
		containers := bySvc[name]
		sort.Slice(containers, func(i, j int) bool { return containers[i].Name < containers[j].Name })
		services = append(services, ProjectService{Service: name, Containers: containers})
	}
	unitState := "absent"
	if hasFailed {
		unitState = "failed"
	} else if hasRunning {
		unitState = "running"
	} else if hasAny {
		unitState = "stopped"
	}
	return services, ComposeProof{File: composeFile, Services: svcNames, IDs: ids}, unitState, nil
}

func (r *systemdProjectRunner) composeInspectBackupScript(ctx context.Context, root string) ([]artifact.Entry, error) {
	projectDir := path.Join(root, "project")
	scriptPath := path.Join(projectDir, backupScriptFilename)
	script := fmt.Sprintf(`proj=%s
p=%s
if [ -L "$proj" ]; then echo LINK; exit 0; fi
if [ ! -d "$proj" ]; then echo NONE; exit 0; fi
if [ -L "$p" ]; then echo LINK; exit 0; fi
if [ ! -e "$p" ]; then echo NONE; exit 0; fi
if [ -d "$p" ]; then echo DIR; exit 0; fi
if [ ! -f "$p" ]; then echo OTHER; exit 0; fi
meta=$(stat -c '%%h|%%a' -- "$p") || exit 1
nlink=${meta%%%%|*}
mode=${meta#*|}
if [ "$nlink" != "1" ]; then echo OTHER; exit 0; fi
sum=$(sha256sum -- "$p") || exit 1
printf 'FILE|%%s|%%s\n' "$mode" "$sum"`, ShellQuote(projectDir), ShellQuote(scriptPath))
	res, err := r.execPrivSh(ctx, script)
	if err != nil {
		return nil, err
	}
	if res.ExitCode != 0 {
		if isPermissionDeniedOutput(res.Stdout + "\n" + res.Stderr) {
			return nil, &projectRefused{reason: "permission_denied"}
		}
		return nil, &projectRefused{reason: "remote_verification_failed", path: backupScriptFilename}
	}
	line := strings.TrimSpace(res.Stdout)
	switch line {
	case "", "NONE":
		return nil, nil
	case "LINK":
		return []artifact.Entry{{Path: backupScriptFilename, Type: "symlink"}}, nil
	case "DIR":
		return []artifact.Entry{{Path: backupScriptFilename, Type: "directory"}}, nil
	case "OTHER":
		return []artifact.Entry{{Path: backupScriptFilename, Type: "other"}}, nil
	}
	if strings.HasPrefix(line, "FILE|") {
		parts := strings.SplitN(line, "|", 3)
		if len(parts) != 3 {
			return nil, &projectRefused{reason: "remote_verification_failed", path: backupScriptFilename}
		}
		modeVal, err := strconv.ParseUint(parts[1], 8, 32)
		if err != nil {
			return nil, &projectRefused{reason: "remote_verification_failed", path: backupScriptFilename}
		}
		fields := strings.Fields(parts[2])
		if len(fields) == 0 || !reHexSHA256.MatchString(fields[0]) {
			return nil, &projectRefused{reason: "remote_verification_failed", path: backupScriptFilename}
		}
		return []artifact.Entry{{Path: backupScriptFilename, Type: "file", Mode: uint32(modeVal & 0o777), SHA: fields[0]}}, nil
	}
	return nil, &projectRefused{reason: "remote_verification_failed", path: backupScriptFilename}
}

func (r *systemdProjectRunner) composeInspect(ctx context.Context, root, slug string, c ProjectCommand, composeFile string) (Site, error) {
	exists, err := r.verifyComposeIdentity(ctx, root, c.Identity)
	if err != nil {
		return Site{}, err
	}
	var manifest *RemoteVersion
	var release *Release
	var receipt *RestoreReceipt
	var entries []artifact.Entry
	envSHA := ""
	if exists {
		stateDir := path.Join(root, "state")
		var m RemoteVersion
		if ok, err := r.readJSON(ctx, path.Join(stateDir, "version.json"), &m); err != nil {
			return Site{}, err
		} else if ok {
			manifest = &m
		}
		var rel Release
		if ok, err := r.readJSON(ctx, path.Join(stateDir, "release.json"), &rel); err != nil {
			return Site{}, err
		} else if ok {
			release = &rel
		}
		receipt, err = r.readRestoreReceipt(ctx, c, root)
		if err != nil {
			return Site{}, err
		}
		envPath := path.Join(root, ".env")
		if ek, err := r.pathKind(ctx, envPath); err == nil && ek == "file" {
			envSHA, err = r.fileSHA256(ctx, envPath)
			if err != nil {
				return Site{}, err
			}
		}
		entries, err = r.composeInspectBackupScript(ctx, root)
		if err != nil {
			return Site{}, err
		}
	}
	services, proof, unitState, err := r.composePS(ctx, slug, composeFile)
	if err != nil {
		return Site{}, err
	}
	return Site{
		Exists:       exists,
		Entries:      entries,
		Manifest:     manifest,
		Release:      release,
		Restore:      receipt,
		Unit:         unitState,
		ServiceState: unitState,
		EnvSHA:       envSHA,
		Compose:      &ComposeSite{Proof: proof, Services: services},
	}, nil
}

func (r *systemdProjectRunner) composeSync(ctx context.Context, root, slug string, c ProjectCommand, composeFile string) (Site, error) {
	if c.Manifest == nil {
		return Site{}, &projectRefused{reason: "invalid_plan"}
	}
	exists, err := r.verifyComposeIdentity(ctx, root, c.Identity)
	if err != nil {
		return Site{}, err
	}
	if !exists {
		if err := r.establish(ctx, root, c.Identity); err != nil {
			return Site{}, err
		}
	}
	stateDir := path.Join(root, "state")
	projectDir := path.Join(root, "project")
	var prev RemoteVersion
	hasPrev, err := r.readJSON(ctx, path.Join(stateDir, "version.json"), &prev)
	if err != nil {
		return Site{}, err
	}
	desired := entriesMap(c.Manifest.Entries)
	if hasPrev {
		for i := len(prev.Entries) - 1; i >= 0; i-- {
			old := prev.Entries[i]
			next, keep := desired[old.Path]
			if keep && next.Type == old.Type {
				continue
			}
			p, err := r.safeRelativePath(ctx, projectDir, old.Path)
			if err != nil {
				return Site{}, err
			}
			k, err := r.pathKind(ctx, p)
			if err != nil || k == "" {
				continue
			}
			if k == "directory" {
				// Preserve independent runtime data inside a retired directory.
				_, _ = r.execPrivSh(ctx, "rmdir -- "+ShellQuote(p)+" 2>/dev/null || true")
			} else {
				if err := r.removeFile(ctx, p); err != nil {
					return Site{}, err
				}
			}
		}
	}
	for _, e := range c.Manifest.Entries {
		targetPath, err := r.safeRelativePath(ctx, projectDir, e.Path)
		if err != nil {
			return Site{}, err
		}
		if e.Type == "directory" {
			mode := os.FileMode(0o755)
			if e.Mode != 0 {
				mode = os.FileMode(e.Mode & 0o777)
			}
			k, err := r.pathKind(ctx, targetPath)
			if err != nil {
				return Site{}, err
			}
			if k == "" {
				if res, err := r.execPrivSh(ctx, fmt.Sprintf("mkdir -m %04o -- %s", mode, ShellQuote(targetPath))); err != nil {
					return Site{}, err
				} else if res.ExitCode != 0 {
					return Site{}, &projectRefused{reason: "remote_verification_failed", path: e.Path}
				}
			} else if k != "directory" {
				return Site{}, &projectRefused{reason: "unsafe_entry", path: e.Path}
			}
			continue
		}
		srcPath, err := r.verifyStagedFile(ctx, c.Stage, e.SHA)
		if err != nil {
			return Site{}, err
		}
		mode := os.FileMode(0o644)
		if e.Mode != 0 {
			mode = os.FileMode(e.Mode & 0o777)
		}
		if err := r.installFromStagedPath(ctx, srcPath, targetPath, mode, e.SHA); err != nil {
			return Site{}, err
		}
	}
	if err := r.writeJSON(ctx, path.Join(stateDir, "version.json"), c.Manifest, 0o600); err != nil {
		return Site{}, mapWriteRefusal(err, "receipt_write_failed", "version.json")
	}
	return r.composeInspect(ctx, root, slug, c, composeFile)
}

func (r *systemdProjectRunner) composePublish(ctx context.Context, root, slug string, c ProjectCommand, composeFile string) (Site, error) {
	exists, err := r.verifyComposeIdentity(ctx, root, c.Identity)
	if err != nil {
		return Site{}, err
	}
	if !exists {
		return Site{}, &projectRefused{reason: "identity_mismatch"}
	}
	receipt, err := r.readRestoreReceipt(ctx, c, root)
	if err != nil {
		return Site{}, err
	}
	if c.RestoreID != "" && receipt == nil {
		return Site{}, &projectRefused{reason: "result_unknown"}
	}
	if receipt != nil && receipt.Phase != "consumed" {
		if c.Restore == nil {
			return Site{}, &projectRefused{reason: "result_unknown"}
		}
		site, err := r.composeInspect(ctx, root, slug, c, composeFile)
		if err != nil {
			return Site{}, err
		}
		if err := r.restoreBeforePublish(ctx, c, root, site, receipt); err != nil {
			return Site{}, err
		}
	}
	if err := r.writeFileAtomic(ctx, path.Join(root, ".env"), []byte(c.Env), 0o600); err != nil {
		return Site{}, mapWriteRefusal(err, "env_write_failed", ".env")
	}
	fileArgs, err := r.composeFileArgs(ctx, root, slug, composeFile)
	if err != nil {
		return Site{}, err
	}
	if c.Desired == "running" {
		upArgs := append(append([]string{}, fileArgs...), "up", "-d", "--build", "--remove-orphans")
		if c.Compose != nil && c.Compose.Wait > 0 {
			upArgs = append(upArgs, "--wait", "--wait-timeout", strconv.Itoa(c.Compose.Wait))
		}
		if _, err := r.runDockerCompose(ctx, upArgs, "compose_up"); err != nil {
			return Site{}, err
		}
	} else {
		_, _, curState, err := r.composePS(ctx, slug, composeFile)
		if err != nil {
			return Site{}, err
		}
		if curState == "running" {
			if _, err := r.runDockerCompose(ctx, []string{"-p", ManagedComposeProjectName(slug), "stop"}, "stop_failed"); err != nil {
				return Site{}, err
			}
		}
		upArgs := append(append([]string{}, fileArgs...), "up", "--no-start", "--build", "--remove-orphans")
		if _, err := r.runDockerCompose(ctx, upArgs, "compose_up"); err != nil {
			return Site{}, err
		}
	}
	if err := r.writeJSON(ctx, path.Join(root, "state", "release.json"), c.Release, 0o600); err != nil {
		return Site{}, mapWriteRefusal(err, "receipt_write_failed", "release.json")
	}
	if receipt != nil && (receipt.Phase == "publish_intent" || receipt.AwaitingStart) {
		if _, err := r.restoreFinish(ctx, root, receipt, c.Desired == "stopped"); err != nil {
			return Site{}, err
		}
	}
	return r.composeInspect(ctx, root, slug, c, composeFile)
}

func (r *systemdProjectRunner) composeControl(ctx context.Context, root, slug string, c ProjectCommand, composeFile string) (Site, error) {
	exists, err := r.verifyComposeIdentity(ctx, root, c.Identity)
	if err != nil {
		return Site{}, err
	}
	if !exists {
		return Site{}, &projectRefused{reason: "identity_mismatch"}
	}
	receipt, err := r.readRestoreReceipt(ctx, c, root)
	if err != nil {
		return Site{}, err
	}
	if c.Op != "stop" && receipt != nil && receipt.Phase != "consumed" {
		return Site{}, &projectRefused{reason: "result_unknown"}
	}
	args := []string{"-p", ManagedComposeProjectName(slug)}
	if c.Op != "stop" && composeFile != "" {
		if fileArgs, err := r.composeFileArgs(ctx, root, slug, composeFile); err == nil {
			args = fileArgs
		}
	}
	args = append(args, c.Op)
	failReason := "control_failed"
	if c.Op == "stop" {
		failReason = "stop_failed"
	}
	if _, err := r.runDockerCompose(ctx, args, failReason); err != nil {
		return Site{}, err
	}
	if receipt != nil && receipt.AwaitingStart && (c.Op == "start" || c.Op == "restart") {
		if _, err := r.restoreFinish(ctx, root, receipt, false); err != nil {
			return Site{}, err
		}
	}
	return r.composeInspect(ctx, root, slug, c, composeFile)
}

func (r *systemdProjectRunner) composeLogs(ctx context.Context, root, slug string, c ProjectCommand) (Site, error) {
	exists, err := r.verifyComposeIdentity(ctx, root, c.Identity)
	if err != nil {
		return Site{}, err
	}
	if !exists {
		return Site{}, &projectRefused{reason: "identity_mismatch"}
	}
	filter := ""
	if c.Compose != nil {
		filter = c.Compose.Filter
	}
	if filter != "" {
		if !ProjectServiceName.MatchString(filter) {
			return Site{}, &projectRefused{reason: "invalid_service", service: filter}
		}
		_, proof, _, err := r.composePS(ctx, slug, c.Compose.File)
		if err != nil {
			return Site{}, err
		}
		found := false
		for _, s := range proof.Services {
			if s == filter {
				found = true
				break
			}
		}
		if !found {
			return Site{}, &projectRefused{reason: "invalid_service", service: filter}
		}
	}
	lines := c.Lines
	if lines <= 0 {
		lines = 200
	}
	args := []string{"-p", ManagedComposeProjectName(slug), "logs", "--no-color", "--tail", strconv.Itoa(lines)}
	if filter != "" {
		args = append(args, filter)
	}
	out, err := r.runDockerCompose(ctx, args, "logs_failed")
	if err != nil {
		return Site{}, err
	}
	if len(out) > composeLogsMaxBytes {
		out = out[len(out)-composeLogsMaxBytes:]
	}
	return Site{Logs: out}, nil
}

func (r *systemdProjectRunner) composeRemove(ctx context.Context, managedRoot, root, slug string, c ProjectCommand, composeFile string) (Site, error) {
	exists, err := r.verifyComposeIdentity(ctx, root, c.Identity)
	if err != nil {
		return Site{}, err
	}
	if !exists {
		return Site{Exists: false, Unit: "absent", ServiceState: "absent", Compose: &ComposeSite{}}, nil
	}
	full := c.Mode == "full"
	if _, err := r.removalMountTable(ctx, root); err != nil {
		return Site{}, err
	}
	engine, err := r.removalEngine(ctx)
	if err != nil {
		return Site{}, err
	}
	if err := r.removalAutoRemove(ctx, slug); err != nil {
		return Site{}, err
	}
	downArgs := []string{"-p", ManagedComposeProjectName(slug)}
	if composeFile != "" {
		if fileArgs, err := r.composeFileArgs(ctx, root, slug, composeFile); err == nil {
			downArgs = fileArgs
		}
	}
	downArgs = append(downArgs, "down", "--remove-orphans")
	if err := r.removalSameEngine(ctx, engine); err != nil {
		return Site{}, err
	}
	if combined, err := r.runDockerCompose(ctx, downArgs, "down_failed"); err != nil {
		var ref *projectRefused
		if !errors.As(err, &ref) || ref.reason != "down_failed" || !isComposeProjectAbsentOutput(combined) {
			return Site{}, err
		}
	}
	if err := r.removalSameEngine(ctx, engine); err != nil {
		return Site{}, err
	}
	if err := r.removalProjectAbsent(ctx, slug); err != nil {
		return Site{}, err
	}
	if _, err := r.removalMountTable(ctx, root); err != nil {
		return Site{}, err
	}
	if full {
		expected := ManagedWorkloadDir(managedRoot, slug)
		if root != expected || !strings.HasPrefix(root, path.Clean(managedRoot)+"/workloads/") {
			return Site{}, &projectRefused{reason: "invalid_path"}
		}
		if err := r.removalReferences(ctx, root); err != nil {
			return Site{}, err
		}
		// Recheck identity and ancestor paths immediately before the destructive command.
		if err := r.checkComposeHost(ctx, root); err != nil {
			return Site{}, err
		}
		if exists, err := r.verifyComposeIdentity(ctx, root, c.Identity); err != nil {
			return Site{}, err
		} else if !exists {
			return Site{}, &projectRefused{reason: "identity_mismatch"}
		}
		if _, err := r.removalMountTable(ctx, root); err != nil {
			return Site{}, err
		}
		if err := r.removalSameEngine(ctx, engine); err != nil {
			return Site{}, err
		}
		res, err := r.execPrivSh(ctx, "rm -rf --one-file-system -- "+ShellQuote(root))
		if err != nil {
			return Site{}, err
		}
		if res.ExitCode != 0 {
			if isPermissionDeniedOutput(res.Stdout + "\n" + res.Stderr) {
				return Site{}, &projectRefused{reason: "permission_denied"}
			}
			return Site{}, &projectRefused{reason: "remote_verification_failed"}
		}
		return Site{Exists: false, Unit: "absent", ServiceState: "absent", Compose: &ComposeSite{}}, nil
	}

	stateDir := path.Join(root, "state")
	projectDir := path.Join(root, "project")
	var prev RemoteVersion
	hasPrev, err := r.readJSON(ctx, path.Join(stateDir, "version.json"), &prev)
	if err != nil {
		return Site{}, err
	}
	if hasPrev {
		for i := len(prev.Entries) - 1; i >= 0; i-- {
			e := prev.Entries[i]
			p, err := r.safeRelativePath(ctx, projectDir, e.Path)
			if err != nil {
				return Site{}, err
			}
			k, err := r.pathKind(ctx, p)
			if err != nil || k == "" {
				continue
			}
			if k == "directory" {
				_, _ = r.execPrivSh(ctx, "rmdir -- "+ShellQuote(p)+" 2>/dev/null || true")
			} else {
				if err := r.removeFile(ctx, p); err != nil {
					return Site{}, err
				}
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
			return Site{}, err
		} else if k != "" {
			if err := r.removeFile(ctx, p); err != nil {
				return Site{}, err
			}
		}
	}
	return r.composeInspect(ctx, root, slug, c, composeFile)
}
