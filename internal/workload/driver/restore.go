package driver

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"path"
	"strconv"
	"strings"
	"time"
)

const restoreScriptFilename = "restore.sh"

// RestoreSystemdUnitName returns the transient system-level unit name used for
// a single restore.sh execution.
func RestoreSystemdUnitName(restoreID string) string {
	return "stackpier-rs-" + restoreID + ".service"
}

// RestoreExecutionRequest carries validated inputs for steps 2 & 3 of the v2
// four-step restore order. It works uniformly across binary, systemd_service,
// systemd_timer, and docker_compose with zero target-host Python dependency.
type RestoreExecutionRequest struct {
	// Project is the synchronized site for step 3. On success only its
	// inventory advances to the baseline used by the publish preconditions.
	Project          *Site
	RestoreID        string
	BackupID         string
	Version          int64
	Revision         int
	TaskID           string
	ManifestDigest   string
	ApprovalDigest   string
	Identity         ProjectIdentity
	RestoreMode      string // script | extract
	ExtractSubdir    string
	RestoreScriptSHA string
	RunAs            string
	ContainerAccess  bool
	ComposeProject   string
	ComposeEndpoint  string
	Env              map[string]string
	TimeoutSec       int
	MaxBytes         int64
	MaxEntries       int
	ArchiveSHA       string
	ArchiveSize      int64
}

func isValidRestoreExtractSubdir(sub string) bool {
	if sub == "" || strings.HasPrefix(sub, "/") || strings.Contains(sub, "\\") {
		return false
	}
	for _, seg := range strings.Split(sub, "/") {
		if seg == "" || seg == "." || seg == ".." {
			return false
		}
		if reControlChar.MatchString(seg) {
			return false
		}
	}
	return path.Clean(sub) == sub
}

// Validate checks every security and identity invariant before touching the target host.
func (r RestoreExecutionRequest) Validate(ref WorkloadRef) error {
	ns, err := ValidateNamespace(ref.ManagedRoot, ref.Slug, "", ref.WorkloadDir)
	if err != nil {
		return err
	}
	_ = ns
	id := r.Identity
	if ref.Target.HostKeyFingerprint == "" ||
		id.Server == "" || id.Server != ref.Target.ServerID ||
		id.Slug != ref.Slug || id.ID == "" ||
		(id.Template == "") == (id.TemplateID == "") ||
		!reBackupUUID.MatchString(r.RestoreID) ||
		strings.TrimSpace(r.BackupID) == "" ||
		strings.TrimSpace(r.TaskID) == "" ||
		r.Version <= 0 || r.Revision <= 0 ||
		!isBackupHexDigest(r.ManifestDigest) ||
		!isBackupHexDigest(r.ArchiveSHA) || r.ArchiveSize <= 0 ||
		r.MaxBytes <= 0 || r.MaxEntries <= 0 || r.TimeoutSec <= 0 {
		return errInvalidBackupRequest
	}
	if r.ArchiveSize > r.MaxBytes {
		return errInvalidBackupArchive
	}
	if !reBackupRunAs.MatchString(r.RunAs) {
		return errInvalidBackupRequest
	}
	if r.ContainerAccess && id.Type != "docker_compose" {
		return errInvalidBackupRequest
	}
	if r.ComposeProject != "" {
		if id.Type != "docker_compose" || !r.ContainerAccess || r.ComposeProject != ManagedComposeProjectName(id.Slug) {
			return errInvalidBackupRequest
		}
	}
	switch r.RestoreMode {
	case "script":
		if !isBackupHexDigest(r.ApprovalDigest) || !isBackupHexDigest(r.RestoreScriptSHA) {
			return errInvalidBackupRequest
		}
		for k, v := range r.Env {
			if !reBackupEnvName.MatchString(k) || isForbiddenBackupEnvName(k) || strings.ContainsAny(v, "\x00\r\n") {
				return errInvalidBackupRequest
			}
		}
	case "extract":
		if !isValidRestoreExtractSubdir(r.ExtractSubdir) {
			return &projectRefused{reason: "unsafe_target", path: r.ExtractSubdir}
		}
		if r.ContainerAccess || r.ComposeProject != "" || len(r.Env) != 0 {
			return errInvalidBackupRequest
		}
	default:
		return errInvalidBackupRequest
	}
	return nil
}

func restoreAttemptPaths(root, restoreID string) (backupBase, restoreDir, archivePath, envPath, runnerPath, workDir, dataDir, receiptPath string) {
	backupBase = path.Join(root, backupDirName)
	restoreDir = path.Join(backupBase, "restore-"+restoreID)
	archivePath = path.Join(restoreDir, "archive.tar.gz")
	envPath = path.Join(restoreDir, "env.file")
	runnerPath = path.Join(restoreDir, "runner.sh")
	workDir = path.Join(restoreDir, "work")
	dataDir = path.Join(workDir, "data")
	receiptPath = path.Join(workDir, "receipt.json")
	return
}

func (r RestoreExecutionRequest) binding() RestoreBinding {
	return RestoreBinding{
		ID:             r.RestoreID,
		BackupID:       r.BackupID,
		Version:        r.Version,
		Revision:       r.Revision,
		Task:           r.TaskID,
		ManifestDigest: r.ManifestDigest,
		ApprovalDigest: r.ApprovalDigest,
		RestoreMode:    r.RestoreMode,
		ExtractSubdir:  r.ExtractSubdir,
	}
}

func (r *systemdProjectRunner) verifyRestorePrePublish(ctx context.Context, root string, req RestoreExecutionRequest) error {
	if err := r.verifyBackupIdentity(ctx, root, req.Identity); err != nil {
		return err
	}
	stateDir := path.Join(root, "state")
	if relKind, err := r.pathKind(ctx, path.Join(stateDir, "release.json")); err != nil {
		return err
	} else if relKind != "" {
		return &projectRefused{reason: "restore_consumed"}
	}
	var ver RemoteVersion
	ok, err := r.readJSON(ctx, path.Join(stateDir, "version.json"), &ver)
	if err != nil {
		return err
	}
	if !ok || ver.ID != req.Identity.ID || ver.Version != req.Version {
		return &projectRefused{reason: "result_unknown"}
	}
	return nil
}

// UploadRestoreArchive executes step 2 of the v2 restore order: uploads the
// backup tarball via SFTP (or base64 fallback when uploader is nil in unit
// tests), verifies exact size and SHA-256 on the target host, moves it into
// <workload_dir>/backup/restore-<restore_id>/archive.tar.gz (0600 root:root),
// removes the temporary upload, and records state/restore.json phase="uploading".
func (d *SystemdDriver) UploadRestoreArchive(ctx context.Context, ref WorkloadRef, req RestoreExecutionRequest, src io.Reader) error {
	if err := req.Validate(ref); err != nil {
		return err
	}
	if src == nil {
		return errInvalidBackupRequest
	}
	ns, err := ValidateNamespace(ref.ManagedRoot, ref.Slug, "", ref.WorkloadDir)
	if err != nil {
		return err
	}
	root := ns.WorkloadDir
	serviceUnit := path.Join("/etc/systemd/system", "stackpier-"+req.Identity.Slug+".service")
	r, err := d.newBackupRunner(ref)
	if err != nil {
		return err
	}
	if err := r.checkHost(ctx, root, serviceUnit); err != nil {
		return mapRemoteError(err)
	}
	if err := r.verifyRestorePrePublish(ctx, root, req); err != nil {
		return mapRemoteError(err)
	}

	backupBase, restoreDir, archivePath, _, _, _, _, _ := restoreAttemptPaths(root, req.RestoreID)
	prepScript := fmt.Sprintf(
		"set -e; "+
			"if [ -L %s ]; then exit 41; fi; "+
			"if [ ! -e %s ]; then mkdir -m 0711 -- %s; chown 0:0 -- %s; fi; "+
			"if [ ! -d %s ] || [ -L %s ]; then exit 41; fi; "+
			"if [ -e %s ] || [ -L %s ]; then exit 42; fi; "+
			"mkdir -m 0711 -- %s && chown 0:0 -- %s",
		ShellQuote(backupBase),
		ShellQuote(backupBase), ShellQuote(backupBase), ShellQuote(backupBase),
		ShellQuote(backupBase), ShellQuote(backupBase),
		ShellQuote(restoreDir), ShellQuote(restoreDir),
		ShellQuote(restoreDir), ShellQuote(restoreDir),
	)
	if res, err := r.execPrivSh(ctx, prepScript); err != nil {
		return mapRemoteError(err)
	} else if res.ExitCode == 42 {
		return &projectRefused{reason: "result_unknown"}
	} else if res.ExitCode != 0 {
		return &projectRefused{reason: "permission_denied"}
	}

	cleanupOnFail := func() {
		_, _ = r.execPrivSh(context.WithoutCancel(ctx), fmt.Sprintf("rm -rf -- %s; rmdir -- %s >/dev/null 2>&1 || true", ShellQuote(restoreDir), ShellQuote(backupBase)))
	}

	if d.uploader != nil {
		suffix, err := d.randHex(8)
		if err != nil {
			cleanupOnFail()
			return err
		}
		tmpUpload := path.Join("/tmp", ".stackpier-restore-"+suffix)
		hasher := sha256.New()
		var counted int64
		lr := io.LimitReader(src, req.ArchiveSize+1)
		tee := io.TeeReader(lr, &countHashWriter{hasher: hasher, n: &counted})
		if err := d.uploadFile(ctx, ref.Target, tmpUpload, tee); err != nil {
			_, _ = r.execLoginSh(context.WithoutCancel(ctx), "rm -f -- "+ShellQuote(tmpUpload))
			cleanupOnFail()
			return mapRemoteError(err)
		}
		if counted != req.ArchiveSize || hex.EncodeToString(hasher.Sum(nil)) != req.ArchiveSHA {
			_, _ = r.execLoginSh(context.WithoutCancel(ctx), "rm -f -- "+ShellQuote(tmpUpload))
			cleanupOnFail()
			return errInvalidBackupArchive
		}
		installScript := fmt.Sprintf(
			"set -e; "+
				"actual_size=$(stat -c '%%s' -- %s); "+
				"actual_sha=$(sha256sum -- %s | awk '{print $1}'); "+
				"[ \"$actual_size\" = %q ] && [ \"$actual_sha\" = %q ]; "+
				"install -m 0600 -o 0 -g 0 -- %s %s; "+
				"rm -f -- %s",
			ShellQuote(tmpUpload), ShellQuote(tmpUpload),
			fmt.Sprintf("%d", req.ArchiveSize), req.ArchiveSHA,
			ShellQuote(tmpUpload), ShellQuote(archivePath),
			ShellQuote(tmpUpload),
		)
		res, err := r.execPrivSh(ctx, installScript)
		if err != nil || res.ExitCode != 0 {
			_, _ = r.execPrivSh(context.WithoutCancel(ctx), "rm -f -- "+ShellQuote(tmpUpload))
			cleanupOnFail()
			if err != nil {
				return mapRemoteError(err)
			}
			return errInvalidBackupArchive
		}
	} else {
		data, err := io.ReadAll(io.LimitReader(src, req.ArchiveSize+1))
		if err != nil {
			cleanupOnFail()
			return err
		}
		sum := sha256.Sum256(data)
		if int64(len(data)) != req.ArchiveSize || hex.EncodeToString(sum[:]) != req.ArchiveSHA {
			cleanupOnFail()
			return errInvalidBackupArchive
		}
		tmpDst := archivePath + ".tmp"
		b64 := base64.StdEncoding.EncodeToString(data)
		script := fmt.Sprintf(
			"umask 077 && printf '%%s' %s | base64 -d > %s && chmod 0600 -- %s && chown 0:0 -- %s && mv -Tf -- %s %s || { rm -f -- %s; exit 1; }",
			ShellQuote(b64), ShellQuote(tmpDst), ShellQuote(tmpDst), ShellQuote(tmpDst),
			ShellQuote(tmpDst), ShellQuote(archivePath), ShellQuote(tmpDst),
		)
		res, err := r.execPrivSh(ctx, script)
		if err != nil || res.ExitCode != 0 {
			cleanupOnFail()
			if err != nil {
				return mapRemoteError(err)
			}
			return &projectRefused{reason: "transfer_mismatch"}
		}
	}

	identClean := req.Identity
	identClean.RestoreID, identClean.RestoreBackupID = "", ""
	receipt := RestoreReceipt{
		RestoreBinding: req.binding(),
		Identity:       identClean,
		Phase:          "uploading",
	}
	if err := r.writeJSON(ctx, path.Join(root, "state", "restore.json"), receipt, 0o600); err != nil {
		cleanupOnFail()
		return mapRemoteError(err)
	}
	return nil
}

type countHashWriter struct {
	hasher interface{ Write([]byte) (int, error) }
	n      *int64
}

func (c *countHashWriter) Write(p []byte) (int, error) {
	n, err := c.hasher.Write(p)
	*c.n += int64(n)
	return n, err
}

func buildRestoreRunnerScript(projectDir, dataDir, archivePath, receiptPath string, maxBytes int64, maxEntries int) string {
	return fmt.Sprintf(`#!/bin/sh
set -u
export LC_ALL=C

PROJECT_DIR=%s
DATA_DIR=%s
ARCHIVE_PATH=%s
RECEIPT_PATH=%s
SCRIPT_PATH="$PROJECT_DIR/%s"
MAX_BYTES=%d
MAX_ENTRIES=%d

write_result() {
  status="$1"
  reason="$2"
  tmp="$RECEIPT_PATH.tmp.$$"
  umask 077
  printf '{"status":"%%s","reason":"%%s"}\n' "$status" "$reason" > "$tmp" && mv -Tf -- "$tmp" "$RECEIPT_PATH"
}

if [ ! -f "$SCRIPT_PATH" ] || [ -L "$SCRIPT_PATH" ]; then
  write_result "failed" "unsafe_script"
  exit 1
fi

if ! tar -xzf "$ARCHIVE_PATH" -C "$DATA_DIR" --no-same-owner --no-same-permissions >/dev/null 2>&1; then
  write_result "failed" "unsafe_entry"
  exit 1
fi

# Secondary safety scan inside run_as context before executing restore.sh.
if find "$DATA_DIR" -mindepth 1 \( -type l -o -type b -o -type c -o -type p -o -type s \) -print -quit 2>/dev/null | grep -q .; then
  write_result "failed" "unsafe_entry"
  exit 1
fi
if find "$DATA_DIR" -mindepth 1 -type f -links +1 -print -quit 2>/dev/null | grep -q .; then
  write_result "failed" "unsafe_entry"
  exit 1
fi
if find "$DATA_DIR" -mindepth 1 ! -type f ! -type d -print -quit 2>/dev/null | grep -q .; then
  write_result "failed" "unsafe_entry"
  exit 1
fi
entry_count=$(find "$DATA_DIR" -mindepth 1 2>/dev/null | wc -l | tr -d ' ')
if [ -z "$entry_count" ] || [ "$entry_count" -eq 0 ]; then
  write_result "failed" "empty_backup"
  exit 1
fi
if [ "$entry_count" -gt "$MAX_ENTRIES" ]; then
  write_result "failed" "entry_limit"
  exit 1
fi
total_bytes=$(find "$DATA_DIR" -mindepth 1 -type f -exec stat -c '%%s' {} + 2>/dev/null | awk '{s+=$1} END {print s+0}')
if [ -z "$total_bytes" ] || [ "$total_bytes" -gt "$MAX_BYTES" ]; then
  write_result "failed" "size_limit"
  exit 1
fi

if [ -x "$SCRIPT_PATH" ] && [ "$(head -c 2 -- "$SCRIPT_PATH" 2>/dev/null)" = "#!" ]; then
  "$SCRIPT_PATH" >/dev/null 2>&1
  rc=$?
else
  /bin/sh "$SCRIPT_PATH" >/dev/null 2>&1
  rc=$?
fi

if [ "$rc" -ne 0 ]; then
  write_result "failed" "restore_failed"
  exit "$rc"
fi

write_result "restored" ""
exit 0
`, ShellQuote(projectDir), ShellQuote(dataDir), ShellQuote(archivePath), ShellQuote(receiptPath), restoreScriptFilename, maxBytes, maxEntries)
}

// cleanupComposeRestoreResidue removes ONLY containers and networks carrying
// the exact com.docker.compose.project label for this newly created instance.
// It NEVER passes -v, NEVER runs docker volume rm, and NEVER touches external
// volumes or pre-existing resources.
func (r *systemdProjectRunner) cleanupComposeRestoreResidue(ctx context.Context, composeProject, composeEndpoint string) {
	if composeProject == "" || !strings.HasPrefix(composeProject, "stackpier-") {
		return
	}
	dockerPrefix := "docker "
	if composeEndpoint != "" {
		dockerPrefix = "docker -H " + ShellQuote(composeEndpoint) + " "
	}
	label := ShellQuote("label=com.docker.compose.project=" + composeProject)
	script := fmt.Sprintf(
		"cids=$(%sps -aq --filter %s 2>/dev/null || true); "+
			"if [ -n \"$cids\" ]; then %srm -f -- $cids >/dev/null 2>&1 || true; fi; "+
			"nids=$(%snetwork ls -q --filter %s 2>/dev/null || true); "+
			"if [ -n \"$nids\" ]; then %snetwork rm -- $nids >/dev/null 2>&1 || true; fi",
		dockerPrefix, label,
		dockerPrefix,
		dockerPrefix, label,
		dockerPrefix,
	)
	_, _ = r.execPrivSh(context.WithoutCancel(ctx), script)
}

// Bracket step 3 with the same inventory used by publish. Only new unmanaged
// roots may be restore output. Keep all pre-existing entries and the original
// manifest, release, unit and environment preconditions pinned.
func (r *systemdProjectRunner) checkRestoreInventory(ctx context.Context, dir string, req RestoreExecutionRequest, restored bool) error {
	site := req.Project
	if site == nil {
		return nil
	}
	if site.Manifest == nil || site.Manifest.Version != req.Version {
		return projectSiteError(Site{Error: "preview_stale"})
	}
	owned := make(map[string]bool)
	for _, e := range site.Manifest.Entries {
		owned[firstSegment(e.Path)] = true
	}
	current, err := r.inventory(ctx, dir, owned)
	if err != nil {
		return err
	}
	remaining := entriesMap(site.Entries)
	for _, e := range current {
		old, exists := remaining[e.Path]
		if exists && old == e {
			delete(remaining, e.Path)
			continue
		}
		if !restored || exists || owned[firstSegment(e.Path)] ||
			(req.RestoreMode == "extract" && (e.Path != firstSegment(req.ExtractSubdir) || e.Type != "directory")) {
			return projectSiteError(Site{Error: "preview_stale", Path: e.Path})
		}
	}
	if len(remaining) != 0 {
		return projectSiteError(Site{Error: "preview_stale"})
	}
	if restored {
		site.Entries = current
	}
	return nil
}

// ExecuteRestoreScript executes step 3A (restore.sh script mode) via system-level
// systemd-run with symmetric env/permission contract, explicit transient unit and
// 0600 env.file cleanup on every exit path, and strict Compose failure cleanup
// scoped exclusively to this instance's STACKPIER_COMPOSE_PROJECT containers and
// networks.
func (d *SystemdDriver) ExecuteRestoreScript(ctx context.Context, ref WorkloadRef, req RestoreExecutionRequest) error {
	if req.RestoreMode != "script" {
		return errInvalidBackupRequest
	}
	if err := req.Validate(ref); err != nil {
		return err
	}
	ns, err := ValidateNamespace(ref.ManagedRoot, ref.Slug, "", ref.WorkloadDir)
	if err != nil {
		return err
	}
	root := ns.WorkloadDir
	serviceUnit := path.Join("/etc/systemd/system", "stackpier-"+req.Identity.Slug+".service")
	unitName := RestoreSystemdUnitName(req.RestoreID)
	r, err := d.newBackupRunner(ref)
	if err != nil {
		return err
	}
	if err := r.checkHost(ctx, root, serviceUnit); err != nil {
		return mapRemoteError(err)
	}
	if err := r.verifyRestorePrePublish(ctx, root, req); err != nil {
		return mapRemoteError(err)
	}

	backupBase, restoreDir, archivePath, envPath, runnerPath, workDir, dataDir, receiptPath := restoreAttemptPaths(root, req.RestoreID)

	// Verify restore.sh is a regular non-symlink single-link file, not group/other writable, matching expected SHA-256.
	scriptPath := path.Join(root, "project", restoreScriptFilename)
	statRes, err := r.execPrivSh(ctx, "stat -c '%F|%h|%a' -- "+ShellQuote(scriptPath))
	if err != nil {
		return mapRemoteError(err)
	}
	parts := strings.Split(strings.TrimSpace(statRes.Stdout), "|")
	if statRes.ExitCode != 0 || len(parts) != 3 || parts[0] != "regular file" || parts[1] != "1" {
		return &projectRefused{reason: "unsafe_script"}
	}
	modeVal, err := strconv.ParseUint(parts[2], 8, 32)
	if err != nil || modeVal&0o022 != 0 {
		return &projectRefused{reason: "unsafe_script"}
	}
	if sha, err := r.fileSHA256(ctx, scriptPath); err != nil {
		return mapRemoteError(err)
	} else if sha != req.RestoreScriptSHA {
		return &projectRefused{reason: "method_changed"}
	}

	uid, gid, err := r.restoreOwner(ctx, req.RunAs)
	if err != nil {
		return &projectRefused{reason: "method_changed"}
	}

	identClean := req.Identity
	identClean.RestoreID, identClean.RestoreBackupID = "", ""
	receipt := RestoreReceipt{
		RestoreBinding: req.binding(),
		Identity:       identClean,
		Phase:          "restoring",
	}
	stateRestorePath := path.Join(root, "state", "restore.json")
	if err := r.writeJSON(ctx, stateRestorePath, receipt, 0o600); err != nil {
		return mapRemoteError(err)
	}

	cleanupAlways := func() {
		_ = r.cleanupBackupAttempt(context.WithoutCancel(ctx), backupBase, restoreDir, envPath, unitName)
	}
	defer cleanupAlways()

	markFailed := func() {
		receipt.Phase = "failed"
		_ = r.writeJSON(context.WithoutCancel(ctx), stateRestorePath, receipt, 0o600)
		if req.Identity.Type == "docker_compose" && req.ContainerAccess && req.ComposeProject != "" {
			r.cleanupComposeRestoreResidue(ctx, req.ComposeProject, req.ComposeEndpoint)
		}
	}

	// Copy archive into work/ owned by run_as so tar extraction runs strictly inside run_as context.
	workArchive := path.Join(workDir, "archive.tar.gz")
	prepWork := fmt.Sprintf(
		"set -e; "+
			"mkdir -m 0700 -- %s && chown %d:%d -- %s; "+
			"mkdir -m 0700 -- %s && chown %d:%d -- %s; "+
			"cp -- %s %s && chown %d:%d -- %s && chmod 0600 -- %s; "+
			"rm -f -- %s",
		ShellQuote(workDir), uid, gid, ShellQuote(workDir),
		ShellQuote(dataDir), uid, gid, ShellQuote(dataDir),
		ShellQuote(archivePath), ShellQuote(workArchive), uid, gid, ShellQuote(workArchive), ShellQuote(workArchive),
		ShellQuote(archivePath),
	)
	if res, err := r.execPrivSh(ctx, prepWork); err != nil || res.ExitCode != 0 {
		markFailed()
		if err != nil {
			return mapRemoteError(err)
		}
		return &projectRefused{reason: "restore_failed"}
	}

	projectDir := path.Join(root, "project")
	envBytes, err := renderSystemdEnvFile(projectDir, dataDir, req.ComposeProject, req.Env)
	if err != nil {
		markFailed()
		return err
	}
	if err := r.writeFileAtomic(ctx, envPath, envBytes, 0o600); err != nil {
		markFailed()
		return mapRemoteError(err)
	}
	runnerScript := buildRestoreRunnerScript(projectDir, dataDir, workArchive, receiptPath, req.MaxBytes, req.MaxEntries)
	if err := r.writeFileAtomic(ctx, runnerPath, []byte(runnerScript), 0o755); err != nil {
		markFailed()
		return mapRemoteError(err)
	}
	if res, err := r.execPrivSh(ctx, fmt.Sprintf("chown 0:0 -- %s %s", ShellQuote(envPath), ShellQuote(runnerPath))); err != nil || res.ExitCode != 0 {
		markFailed()
		if err != nil {
			return mapRemoteError(err)
		}
		return &projectRefused{reason: "permission_denied"}
	}

	if err := r.checkRestoreInventory(ctx, projectDir, req, false); err != nil {
		markFailed()
		return err
	}
	launchCmd := fmt.Sprintf(
		"systemd-run --unit=%s --property=User=%s --property=WorkingDirectory=%s --property=RuntimeMaxSec=%d --property=KillMode=control-group --property=TimeoutStopSec=15 --property=EnvironmentFile=%s -- /bin/sh %s",
		ShellQuote(unitName),
		ShellQuote(req.RunAs),
		ShellQuote(projectDir),
		req.TimeoutSec,
		ShellQuote(envPath),
		ShellQuote(runnerPath),
	)
	res, err := r.execPrivSh(ctx, launchCmd)
	if err != nil || res.ExitCode != 0 {
		markFailed()
		if err != nil {
			return mapRemoteError(err)
		}
		return &projectRefused{reason: "restore_failed"}
	}

	// Poll transient unit until completion.
	pollCtx, cancel := context.WithTimeout(ctx, time.Duration(req.TimeoutSec+30)*time.Second)
	defer cancel()
	delays := []time.Duration{200 * time.Millisecond, 500 * time.Millisecond, time.Second, 2 * time.Second}
	idx := 0
	var unitResult string
	for {
		_, activeState, _, ur, qerr := r.queryTransientUnit(pollCtx, unitName)
		if qerr != nil {
			markFailed()
			return mapRemoteError(qerr)
		}
		unitResult = ur
		if activeState != "activating" && activeState != "active" && activeState != "deactivating" {
			break
		}
		wait := delays[idx]
		if idx < len(delays)-1 {
			idx++
		}
		select {
		case <-pollCtx.Done():
			markFailed()
			return &projectRefused{reason: "timeout"}
		case <-time.After(wait):
		}
	}

	// Remove 0600 env.file immediately before reading receipt.
	_, _ = r.execPrivSh(context.WithoutCancel(ctx), "rm -f -- "+ShellQuote(envPath))

	raw, found, err := r.readFile(ctx, receiptPath)
	if err != nil || !found {
		markFailed()
		if unitResult == "timeout" {
			return &projectRefused{reason: "timeout"}
		}
		return &projectRefused{reason: "restore_failed"}
	}
	var rr struct {
		Status string `json:"status"`
		Reason string `json:"reason"`
	}
	if json.Unmarshal(raw, &rr) != nil || rr.Status != "restored" {
		markFailed()
		reason := "restore_failed"
		if rr.Reason != "" {
			reason = rr.Reason
		}
		return &projectRefused{reason: reason}
	}

	if err := r.checkRestoreInventory(ctx, projectDir, req, true); err != nil {
		markFailed()
		return err
	}
	receipt.Phase = "restored"
	if err := r.writeJSON(ctx, stateRestorePath, receipt, 0o600); err != nil {
		return mapRemoteError(err)
	}
	return nil
}

// ExecuteRestoreExtract executes step 3B (safe extraction when restore.sh is
// absent). Target subdirectory must be a non-empty relative path inside
// project/ that does not already exist. Directories are forced to 0700, regular
// files have execute bits stripped (a-x), and ownership is assigned to the
// workload's configured run_user (default root).
func (d *SystemdDriver) ExecuteRestoreExtract(ctx context.Context, ref WorkloadRef, req RestoreExecutionRequest) error {
	if req.RestoreMode != "extract" {
		return errInvalidBackupRequest
	}
	if err := req.Validate(ref); err != nil {
		return err
	}
	ns, err := ValidateNamespace(ref.ManagedRoot, ref.Slug, "", ref.WorkloadDir)
	if err != nil {
		return err
	}
	root := ns.WorkloadDir
	serviceUnit := path.Join("/etc/systemd/system", "stackpier-"+req.Identity.Slug+".service")
	r, err := d.newBackupRunner(ref)
	if err != nil {
		return err
	}
	if err := r.checkHost(ctx, root, serviceUnit); err != nil {
		return mapRemoteError(err)
	}
	if err := r.verifyRestorePrePublish(ctx, root, req); err != nil {
		return mapRemoteError(err)
	}

	backupBase, restoreDir, archivePath, _, _, _, _, _ := restoreAttemptPaths(root, req.RestoreID)
	projectDir := path.Join(root, "project")
	destPath := path.Join(projectDir, req.ExtractSubdir)
	parentDest := path.Dir(destPath)
	extractStage := path.Join(restoreDir, "extract")

	// Reject existing target or symlinked ancestors before extracting anything.
	if err := r.checkRestoreInventory(ctx, projectDir, req, false); err != nil {
		return err
	}
	if k, err := r.pathKind(ctx, destPath); err != nil {
		return mapRemoteError(err)
	} else if k != "" {
		return &projectRefused{reason: "unsafe_target", path: req.ExtractSubdir}
	}

	uid, gid, err := r.restoreOwner(ctx, req.RunAs)
	if err != nil {
		return &projectRefused{reason: "method_changed"}
	}

	identClean := req.Identity
	identClean.RestoreID, identClean.RestoreBackupID = "", ""
	receipt := RestoreReceipt{
		RestoreBinding: req.binding(),
		Identity:       identClean,
		Phase:          "restoring",
	}
	stateRestorePath := path.Join(root, "state", "restore.json")
	if err := r.writeJSON(ctx, stateRestorePath, receipt, 0o600); err != nil {
		return mapRemoteError(err)
	}

	defer func() {
		_, _ = r.execPrivSh(context.WithoutCancel(ctx), fmt.Sprintf("rm -rf -- %s; rmdir -- %s >/dev/null 2>&1 || true", ShellQuote(restoreDir), ShellQuote(backupBase)))
	}()

	extractScript := fmt.Sprintf(`set -e
export LC_ALL=C
DEST=%s
PARENT=%s
STAGE=%s
ARCHIVE=%s
MAX_BYTES=%d
MAX_ENTRIES=%d
UID_VAL=%d
GID_VAL=%d

if [ -e "$DEST" ] || [ -L "$DEST" ]; then exit 42; fi
mkdir -m 0700 -- "$STAGE"
tar -xzf "$ARCHIVE" -C "$STAGE" --no-same-owner --no-same-permissions
if find "$STAGE" -mindepth 1 \( -type l -o -type b -o -type c -o -type p -o -type s \) -print -quit | grep -q .; then exit 43; fi
if find "$STAGE" -mindepth 1 -type f -links +1 -print -quit | grep -q .; then exit 43; fi
if find "$STAGE" -mindepth 1 ! -type f ! -type d -print -quit | grep -q .; then exit 43; fi
count=$(find "$STAGE" -mindepth 1 | wc -l | tr -d ' ')
if [ -z "$count" ] || [ "$count" -eq 0 ]; then exit 44; fi
if [ "$count" -gt "$MAX_ENTRIES" ]; then exit 45; fi
bytes=$(find "$STAGE" -mindepth 1 -type f -exec stat -c '%%s' {} + | awk '{s+=$1} END {print s+0}')
if [ -z "$bytes" ] || [ "$bytes" -gt "$MAX_BYTES" ]; then exit 46; fi
find "$STAGE" -type d -exec chmod 0700 -- {} +
find "$STAGE" -type f -exec chmod a-x,go-rwx -- {} +
chown -hR "$UID_VAL:$GID_VAL" -- "$STAGE"
mkdir -p -m 0700 -- "$PARENT"
if [ -L "$PARENT" ] || [ -e "$DEST" ] || [ -L "$DEST" ]; then exit 42; fi
mv -T -- "$STAGE" "$DEST"
`, ShellQuote(destPath), ShellQuote(parentDest), ShellQuote(extractStage), ShellQuote(archivePath), req.MaxBytes, req.MaxEntries, uid, gid)

	res, err := r.execPrivSh(ctx, extractScript)
	if err != nil || res.ExitCode != 0 {
		receipt.Phase = "failed"
		_ = r.writeJSON(context.WithoutCancel(ctx), stateRestorePath, receipt, 0o600)
		if err != nil {
			return mapRemoteError(err)
		}
		switch res.ExitCode {
		case 42:
			return &projectRefused{reason: "unsafe_target", path: req.ExtractSubdir}
		case 43:
			return &projectRefused{reason: "unsafe_entry"}
		case 44:
			return &projectRefused{reason: "empty_backup"}
		case 45:
			return &projectRefused{reason: "entry_limit"}
		case 46:
			return &projectRefused{reason: "size_limit"}
		default:
			return &projectRefused{reason: "restore_failed"}
		}
	}

	if err := r.checkRestoreInventory(ctx, projectDir, req, true); err != nil {
		receipt.Phase = "failed"
		_ = r.writeJSON(context.WithoutCancel(ctx), stateRestorePath, receipt, 0o600)
		return err
	}
	receipt.Phase = "restored"
	if err := r.writeJSON(ctx, stateRestorePath, receipt, 0o600); err != nil {
		return mapRemoteError(err)
	}
	return nil
}

// ReconcileRestoreState is called on resume/reconcile to verify state/restore.json
// without re-running restore.sh or overwriting data.
func (d *SystemdDriver) ReconcileRestoreState(ctx context.Context, ref WorkloadRef, ident ProjectIdentity) (*RestoreReceipt, error) {
	ns, err := ValidateNamespace(ref.ManagedRoot, ref.Slug, "", ref.WorkloadDir)
	if err != nil {
		return nil, err
	}
	r, err := d.newBackupRunner(ref)
	if err != nil {
		return nil, err
	}
	serviceUnit := path.Join("/etc/systemd/system", "stackpier-"+ident.Slug+".service")
	if err := r.checkHost(ctx, ns.WorkloadDir, serviceUnit); err != nil {
		return nil, mapRemoteError(err)
	}
	c := ProjectCommand{Identity: ident, RestoreID: ident.RestoreID, RestoreBackupID: ident.RestoreBackupID}
	return r.readRestoreReceipt(ctx, c, ns.WorkloadDir)
}
