package driver

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"path"
	"strconv"
	"strings"
	"time"

	"github.com/kongshan4219/stackpier/internal/apperr"
	"github.com/kongshan4219/stackpier/internal/remote"
)

const (
	defaultCleanupTimeout = 10 * time.Second
	defaultStreamMaxBytes = 0 // 0 selects remote.StreamExecutor default (512 KiB)
)

// ConfigFile describes a text configuration file deployed relative to <workload_dir>.
type ConfigFile struct {
	Path    string
	Content string
	Mode    string
}

// WorkloadRef identifies the target host and StackPier-managed namespace for an operation.
// UnitName, TimerUnitName, ProjectName, and WorkloadDir are optional overrides; when empty
// they derive from ManagedRoot and Slug, and when non-empty they are strictly asserted
// against the managed namespace (SEC-03).
type WorkloadRef struct {
	ComposeEngine *ComposeEngine
	Target        remote.Target
	ManagedRoot   string
	Slug          string
	UnitName      string
	TimerUnitName string
	ProjectName   string
	WorkloadDir   string

	// ComposeDeployTaskIDs identifies deployment sources on this binding;
	// a live post-deploy sample may also include the task about to commit.
	ComposeDeployTaskIDs []string
	// ComposeVolumeContainerIDs are full IDs recorded by this workload's last
	// successful deployment transaction on this Engine, for refresh and
	// retirement. Never populate them from labels or a fresh pre-update list.
	ComposeVolumeContainerIDs []string
}

// DeployBinaryRequest contains inputs for deploying a binary workload.
type DeployBinaryRequest struct {
	WorkloadRef
	BeforeMutation func() error
	TaskID         string
	// Description is a single-line systemd [Unit] Description= value.
	// Control characters, newlines, and trailing line-continuation backslashes ('\') are forbidden;
	// pass a single-line summary or leave empty to use the default StackPier description.
	Description      string
	DesiredState     string
	ArtifactID       string
	ArtifactFilename string
	ArtifactSHA256   string
	ArtifactContent  io.Reader
	Args             []string
	WorkingDir       string
	RunUser          string
	RestartPolicy    string
	ConfigFiles      []ConfigFile
	Env              map[string]string
	Output           io.Writer
}

// DeploySystemdServiceRequest contains inputs for deploying a systemd_service workload.
type DeploySystemdServiceRequest struct {
	WorkloadRef
	BeforeMutation func() error
	TaskID         string
	// Description is a single-line systemd [Unit] Description= value.
	// Control characters, newlines, and trailing line-continuation backslashes ('\') are forbidden;
	// pass a single-line summary or leave empty to use the default StackPier description.
	Description      string
	DesiredState     string
	ExecStart        string
	WorkingDir       string
	RunUser          string
	RestartPolicy    string
	ExtraUnitOptions map[string]string
	Env              map[string]string
	Output           io.Writer
}

// ControlRequest contains inputs for Start, Stop, Restart, and Remove operations.
type ControlRequest struct {
	WorkloadRef
	// Non-named volume attachments from the last successful deployment sample
	// on this binding. For Compose start/restart only, never deletion or up.
	DeployedAnonymousMounts []VolumeMount
	// ProtectedTargets lists mapping targets under <workload_dir> (synced or unknown)
	// preserved during Remove / RemoveTimer / DockerComposeDriver.Remove.
	// When empty, removal uses legacy whole-directory checks and deletion.
	ProtectedTargets []ProtectedMappingTarget
	Output           io.Writer
}

// SyncStatusRequest contains inputs for SyncStatus.
type SyncStatusRequest struct {
	WorkloadRef
	// RequireComposeFiles disallows a model-free project ps when the observation
	// must be attributed to a specific published Compose revision.
	RequireComposeFiles bool
}

// ReadLogsRequest contains inputs for ReadLogs.
// Lines defaults to DefaultLogLines (200) when 0.
// MaxBytes bounds the returned log payload (keeping the tail) and defaults to DefaultLogMaxBytes (512 KiB) when 0.
type ReadLogsRequest struct {
	WorkloadRef
	Lines    int
	MaxBytes int
}

// DeployResult captures the observed remote state and resolved namespace after deployment.
type DeployResult struct {
	ObservedState string
	Namespace     Namespace
}

// SystemdDriver manages remote systemd services for binary and systemd_service workloads.
type SystemdDriver struct{ remoteDriver }

type remoteDriver struct {
	exec           remote.Executor
	streamExec     remote.StreamExecutor
	uploader       remote.Uploader
	cleanupTimeout time.Duration
	randHex        func(nBytes int) (string, error)
}

// NewSystemdDriver constructs a SystemdDriver backed by exec and optional uploader.
// If exec also implements remote.StreamExecutor, streaming execution is preferred for
// action commands; if uploader is nil and exec implements remote.Uploader, it is reused.
func NewSystemdDriver(exec remote.Executor, uploader remote.Uploader) *SystemdDriver {
	return &SystemdDriver{newRemoteDriver(exec, uploader)}
}

func newRemoteDriver(exec remote.Executor, uploader remote.Uploader) remoteDriver {
	d := remoteDriver{
		exec:           exec,
		uploader:       uploader,
		cleanupTimeout: defaultCleanupTimeout,
		randHex:        cryptoRandHex,
	}
	if exec != nil {
		if se, ok := exec.(remote.StreamExecutor); ok {
			d.streamExec = se
		}
		if d.uploader == nil {
			if u, ok := exec.(remote.Uploader); ok {
				d.uploader = u
			}
		}
	}
	return d
}

// DeployBinary deploys a binary artifact workload with remote SHA-256 verification,
// private staging cleanup, 0600 .env rendering, atomic symlink switching, and systemd activation.
func (d *SystemdDriver) DeployBinary(ctx context.Context, req DeployBinaryRequest) (DeployResult, error) {
	ns, err := ValidateNamespace(req.ManagedRoot, req.Slug, req.UnitName, req.WorkloadDir)
	if err != nil {
		return DeployResult{}, err
	}
	taskID, err := validateTaskID(req.TaskID)
	if err != nil {
		return DeployResult{}, err
	}
	desiredState, err := validateDesiredState(req.DesiredState)
	if err != nil {
		return DeployResult{}, err
	}
	expectedSHA, err := validateArtifactMeta(req.ArtifactID, req.ArtifactFilename, req.ArtifactSHA256, req.ArtifactContent)
	if err != nil {
		return DeployResult{}, err
	}
	if err := validateBinaryArgs(req.Args); err != nil {
		return DeployResult{}, err
	}
	workingDir, err := validateWorkingDir(req.WorkingDir)
	if err != nil {
		return DeployResult{}, err
	}
	if workingDir == "" {
		workingDir = ns.WorkloadDir
	}
	runUser, err := validateRunUser(req.RunUser)
	if err != nil {
		return DeployResult{}, err
	}
	restartPolicy, err := validateRestartPolicy(req.RestartPolicy)
	if err != nil {
		return DeployResult{}, err
	}
	configFiles, err := validateConfigFiles(req.ConfigFiles, ns.WorkloadDir)
	if err != nil {
		return DeployResult{}, err
	}
	description, err := validateUnitDescription(req.Description, ns.Slug)
	if err != nil {
		return DeployResult{}, err
	}
	envContent, err := RenderEnvFile(req.Env)
	if err != nil {
		return DeployResult{}, err
	}

	execParts := make([]string, 0, 1+len(req.Args))
	execParts = append(execParts, quoteSystemdExecArg(path.Join(ns.WorkloadDir, "current")))
	for _, arg := range req.Args {
		execParts = append(execParts, quoteSystemdExecArg(arg))
	}
	unitContent, err := renderSystemdUnit(unitRenderConfig{
		Description:   description,
		WorkingDir:    workingDir,
		RunUser:       runUser,
		EnvFilePath:   path.Join(ns.WorkloadDir, ".env"),
		ExecStart:     strings.Join(execParts, " "),
		RestartPolicy: restartPolicy,
	})
	if err != nil {
		return DeployResult{}, err
	}

	if err := d.requireExecAndUploader(); err != nil {
		return DeployResult{}, err
	}

	writeOutputLine(req.Output, "[deploy] checking remote systemd and privileges")
	needSudo, err := d.preflight(ctx, req.Target)
	if err != nil {
		return DeployResult{}, err
	}

	releaseDir := path.Join(ns.WorkloadDir, "releases", req.ArtifactID)
	releasePath := path.Join(releaseDir, req.ArtifactFilename)
	if !strings.HasPrefix(releasePath, ns.WorkloadDir+"/releases/") {
		return DeployResult{}, validationError("artifact", "path_traversal", "artifact release path escapes workload directory")
	}

	files := []string{releasePath, path.Join(ns.WorkloadDir, ".env")}
	for _, cf := range configFiles {
		files = append(files, path.Join(ns.WorkloadDir, cf.Path))
	}
	if err := d.checkManaged(ctx, req.Target, needSudo, ns, true, files, true); err != nil {
		return DeployResult{}, err
	}
	if req.BeforeMutation != nil {
		if err := req.BeforeMutation(); err != nil {
			return DeployResult{}, err
		}
	}
	stageDir, err := d.newStageDir(taskID)
	if err != nil {
		return DeployResult{}, err
	}
	if err := d.createStageDir(ctx, req.Target, stageDir, req.Output); err != nil {
		return DeployResult{}, err
	}
	defer d.cleanupStageDir(ctx, req.Target, stageDir, req.Output)

	// Ensure managed workload and release directories exist.
	mkdirCmd := managedMkdir(needSudo, releaseDir)
	if err := d.runAction(ctx, req.Target, mkdirCmd, "create workload directories", req.Output); err != nil {
		return DeployResult{}, err
	}

	// Upload binary artifact into private staging directory and verify remote sha256sum
	// before installing to releases/ or touching current/unit.
	stageArtifact := path.Join(stageDir, "artifact")
	writeOutputLine(req.Output, fmt.Sprintf("[deploy] uploading artifact %s", req.ArtifactFilename))
	if err := d.uploadFile(ctx, req.Target, stageArtifact, req.ArtifactContent); err != nil {
		return DeployResult{}, err
	}

	writeOutputLine(req.Output, "[deploy] verifying remote artifact sha256")
	if err := d.verifyRemoteSHA256(ctx, req.Target, stageArtifact, expectedSHA); err != nil {
		return DeployResult{}, err
	}

	// Atomically install binary artifact to releases/<artifact_id>/<filename> with mode 0755.
	writeOutputLine(req.Output, fmt.Sprintf("[deploy] installing release %s/%s (0755)", req.ArtifactID, req.ArtifactFilename))
	if err := d.installFromStage(ctx, req.Target, needSudo, stageArtifact, releasePath, "0755", "install binary artifact", req.Output); err != nil {
		return DeployResult{}, err
	}

	// Upload and atomically install config_files.
	for i, cf := range configFiles {
		dstPath := path.Join(ns.WorkloadDir, cf.Path)
		if !strings.HasPrefix(dstPath, ns.WorkloadDir+"/") {
			return DeployResult{}, validationError("config_files", "path_traversal", "config file escapes workload directory")
		}
		dstDir := path.Dir(dstPath)
		if dstDir != ns.WorkloadDir {
			dirCmd := managedMkdir(needSudo, dstDir)
			if err := d.runAction(ctx, req.Target, dirCmd, "create config directory", req.Output); err != nil {
				return DeployResult{}, err
			}
		}
		stageCfg := path.Join(stageDir, fmt.Sprintf("cfg-%d", i))
		if err := d.uploadFile(ctx, req.Target, stageCfg, strings.NewReader(cf.Content)); err != nil {
			return DeployResult{}, err
		}
		if err := d.installFromStage(ctx, req.Target, needSudo, stageCfg, dstPath, cf.Mode, "install config file", req.Output); err != nil {
			return DeployResult{}, err
		}
	}

	// Upload and atomically install .env (0600).
	writeOutputLine(req.Output, "[deploy] installing .env (0600)")
	stageEnv := path.Join(stageDir, "env")
	if err := d.uploadFile(ctx, req.Target, stageEnv, strings.NewReader(envContent)); err != nil {
		return DeployResult{}, err
	}
	if err := d.installFromStage(ctx, req.Target, needSudo, stageEnv, path.Join(ns.WorkloadDir, ".env"), "0600", "install .env", req.Output); err != nil {
		return DeployResult{}, err
	}

	// Atomically switch current symlink -> releases/<artifact_id>/<filename> using temp symlink + mv -Tf.
	writeOutputLine(req.Output, "[deploy] switching current symlink")
	if err := d.switchCurrentSymlink(ctx, req.Target, needSudo, ns.WorkloadDir, path.Join("releases", req.ArtifactID, req.ArtifactFilename), req.Output); err != nil {
		return DeployResult{}, err
	}

	// Upload and atomically install systemd unit (0644), reload daemon, apply desired state, and sync status.
	observed, err := d.installAndActivateUnit(ctx, req.Target, needSudo, ns, stageDir, unitContent, desiredState, req.Output)
	if err != nil {
		return DeployResult{}, err
	}

	return DeployResult{
		ObservedState: observed,
		Namespace:     ns,
	}, nil
}

// DeploySystemdService deploys a custom systemd_service workload sharing the same
// managed directory, 0600 .env, unit template, daemon-reload, and activation lifecycle
// without artifact upload or current symlink management.
func (d *SystemdDriver) DeploySystemdService(ctx context.Context, req DeploySystemdServiceRequest) (DeployResult, error) {
	ns, err := ValidateNamespace(req.ManagedRoot, req.Slug, req.UnitName, req.WorkloadDir)
	if err != nil {
		return DeployResult{}, err
	}
	taskID, err := validateTaskID(req.TaskID)
	if err != nil {
		return DeployResult{}, err
	}
	desiredState, err := validateDesiredState(req.DesiredState)
	if err != nil {
		return DeployResult{}, err
	}
	execStart, err := validateSystemdExecStart(req.ExecStart)
	if err != nil {
		return DeployResult{}, err
	}
	workingDir, err := validateWorkingDir(req.WorkingDir)
	if err != nil {
		return DeployResult{}, err
	}
	if workingDir == "" {
		workingDir = ns.WorkloadDir
	}
	runUser, err := validateRunUser(req.RunUser)
	if err != nil {
		return DeployResult{}, err
	}
	restartPolicy, err := validateRestartPolicy(req.RestartPolicy)
	if err != nil {
		return DeployResult{}, err
	}
	extraOpts, err := validateExtraUnitOptions(req.ExtraUnitOptions)
	if err != nil {
		return DeployResult{}, err
	}
	description, err := validateUnitDescription(req.Description, ns.Slug)
	if err != nil {
		return DeployResult{}, err
	}
	envContent, err := RenderEnvFile(req.Env)
	if err != nil {
		return DeployResult{}, err
	}
	unitContent, err := renderSystemdUnit(unitRenderConfig{
		Description:      description,
		WorkingDir:       workingDir,
		RunUser:          runUser,
		EnvFilePath:      path.Join(ns.WorkloadDir, ".env"),
		ExecStart:        execStart,
		RestartPolicy:    restartPolicy,
		ExtraUnitOptions: extraOpts,
	})
	if err != nil {
		return DeployResult{}, err
	}

	if err := d.requireExecAndUploader(); err != nil {
		return DeployResult{}, err
	}

	writeOutputLine(req.Output, "[deploy] checking remote systemd and privileges")
	needSudo, err := d.preflight(ctx, req.Target)
	if err != nil {
		return DeployResult{}, err
	}

	if err := d.checkManaged(ctx, req.Target, needSudo, ns, true, []string{path.Join(ns.WorkloadDir, ".env")}, true); err != nil {
		return DeployResult{}, err
	}
	if req.BeforeMutation != nil {
		if err := req.BeforeMutation(); err != nil {
			return DeployResult{}, err
		}
	}
	stageDir, err := d.newStageDir(taskID)
	if err != nil {
		return DeployResult{}, err
	}
	if err := d.createStageDir(ctx, req.Target, stageDir, req.Output); err != nil {
		return DeployResult{}, err
	}
	defer d.cleanupStageDir(ctx, req.Target, stageDir, req.Output)

	mkdirCmd := managedMkdir(needSudo, ns.WorkloadDir)
	if err := d.runAction(ctx, req.Target, mkdirCmd, "create workload directory", req.Output); err != nil {
		return DeployResult{}, err
	}

	writeOutputLine(req.Output, "[deploy] installing .env (0600)")
	stageEnv := path.Join(stageDir, "env")
	if err := d.uploadFile(ctx, req.Target, stageEnv, strings.NewReader(envContent)); err != nil {
		return DeployResult{}, err
	}
	if err := d.installFromStage(ctx, req.Target, needSudo, stageEnv, path.Join(ns.WorkloadDir, ".env"), "0600", "install .env", req.Output); err != nil {
		return DeployResult{}, err
	}

	observed, err := d.installAndActivateUnit(ctx, req.Target, needSudo, ns, stageDir, unitContent, desiredState, req.Output)
	if err != nil {
		return DeployResult{}, err
	}

	return DeployResult{
		ObservedState: observed,
		Namespace:     ns,
	}, nil
}

// Start starts the managed systemd service unit and returns the refreshed observed state.
func (d *SystemdDriver) Start(ctx context.Context, req ControlRequest) (string, error) {
	return d.controlUnit(ctx, req, "start")
}

// Stop stops the managed systemd service unit and returns the refreshed observed state.
func (d *SystemdDriver) Stop(ctx context.Context, req ControlRequest) (string, error) {
	return d.controlUnit(ctx, req, "stop")
}

// Restart restarts the managed systemd service unit and returns the refreshed observed state.
func (d *SystemdDriver) Restart(ctx context.Context, req ControlRequest) (string, error) {
	return d.controlUnit(ctx, req, "restart")
}

func (d *SystemdDriver) controlUnit(ctx context.Context, req ControlRequest, action string) (string, error) {
	ns, err := ValidateNamespace(req.ManagedRoot, req.Slug, req.UnitName, req.WorkloadDir)
	if err != nil {
		return "", err
	}
	if err := d.requireExec(); err != nil {
		return "", err
	}

	needSudo, err := d.preflight(ctx, req.Target)
	if err != nil {
		return "", err
	}

	if err := d.checkManaged(ctx, req.Target, needSudo, ns, true, nil, true); err != nil {
		return "", err
	}
	cmd := cLocaleCmd(sudoPrefix(needSudo) + fmt.Sprintf("systemctl %s -- %s", action, ShellQuote(ns.UnitName)))
	if err := d.runAction(ctx, req.Target, cmd, "systemctl "+action, req.Output); err != nil {
		return "", err
	}

	return d.queryUnitState(ctx, req.Target, ns.UnitName)
}

// SyncStatus queries systemctl show for the managed unit and maps it to a StackPier observed_state.
func (d *SystemdDriver) SyncStatus(ctx context.Context, req SyncStatusRequest) (string, error) {
	ns, err := ValidateNamespace(req.ManagedRoot, req.Slug, req.UnitName, req.WorkloadDir)
	if err != nil {
		return "", err
	}
	if err := d.requireExec(); err != nil {
		return "", err
	}
	cmd := cLocaleCmd("systemctl show --all -p Id -p FragmentPath -p LoadState -p ActiveState -p SubState -- " + ShellQuote(ns.UnitName))
	res, err := d.exec.Exec(ctx, req.Target, cmd)
	if err != nil {
		return "", mapRemoteError(err)
	}
	if err := validateManagedUnit(res, ns, true); err != nil {
		return "", err
	}
	return ParseSystemdShow(res.Stdout), nil
}

// ReadLogs fetches recent journalctl logs for the managed systemd service unit
// with bounded memory usage (DefaultLogMaxBytes = 512 KiB by default).
func (d *SystemdDriver) ReadLogs(ctx context.Context, req ReadLogsRequest) (string, error) {
	ns, err := ValidateNamespace(req.ManagedRoot, req.Slug, req.UnitName, req.WorkloadDir)
	if err != nil {
		return "", err
	}
	lines, err := validateLogLines(req.Lines)
	if err != nil {
		return "", err
	}
	maxBytes, err := validateLogMaxBytes(req.MaxBytes)
	if err != nil {
		return "", err
	}
	if err := d.requireExec(); err != nil {
		return "", err
	}

	priv, err := d.resolvePrivilege(ctx, req.Target, false)
	if err != nil {
		return "", err
	}

	if err := d.checkManaged(ctx, req.Target, priv.needSudo, ns, false, nil, true); err != nil {
		return "", err
	}
	cmd := cLocaleCmd(sudoPrefix(priv.needSudo) + fmt.Sprintf("journalctl -u %s -n %d --no-pager", ShellQuote(ns.UnitName), lines))

	if d.streamExec != nil {
		tail, exitCode, err := d.streamExec.ExecStream(ctx, req.Target, cmd, nil, maxBytes)
		if err != nil {
			return "", mapRemoteError(err)
		}
		if exitCode != 0 {
			if isPermissionDeniedOutput(tail) || isJournalctlPermissionHint(tail) {
				return "", permissionDeniedError("root_or_passwordless_sudo", "remote permission denied while reading journalctl logs")
			}
			if isSystemdMissingOutput(tail) {
				return "", permissionDeniedError("systemd", "systemd/journalctl is unavailable on target server")
			}
			return "", commandFailedError("journalctl", exitCode, tail)
		}
		if isJournalctlPermissionHint(tail) && (!hasJournalLogContent(tail) || (!priv.isRoot && !priv.needSudo)) {
			return "", permissionDeniedError("root_or_passwordless_sudo", "remote permission denied while reading journalctl logs")
		}
		return truncateTailBytes(tail, maxBytes), nil
	}

	res, err := d.exec.Exec(ctx, req.Target, cmd)
	if err != nil {
		return "", mapRemoteError(err)
	}
	if res.ExitCode != 0 {
		combined := res.Stdout + "\n" + res.Stderr
		if isPermissionDeniedOutput(combined) || isJournalctlPermissionHint(combined) {
			return "", permissionDeniedError("root_or_passwordless_sudo", "remote permission denied while reading journalctl logs")
		}
		if isSystemdMissingOutput(combined) {
			return "", permissionDeniedError("systemd", "systemd/journalctl is unavailable on target server")
		}
		return "", commandFailedError("journalctl", res.ExitCode, combined)
	}
	if isJournalctlPermissionHint(res.Stderr) && (!hasJournalLogContent(res.Stdout) || (!priv.isRoot && !priv.needSudo)) {
		return "", permissionDeniedError("root_or_passwordless_sudo", "remote permission denied while reading journalctl logs")
	}
	return truncateTailBytes(res.Stdout, maxBytes), nil
}

// Remove disables and deletes the managed systemd unit, reloads systemd, and deletes <workload_dir>.
// Any critical remote failure returns an error so the caller preserves the workload database record.
func (d *SystemdDriver) Remove(ctx context.Context, req ControlRequest) error {
	ns, err := ValidateNamespace(req.ManagedRoot, req.Slug, req.UnitName, req.WorkloadDir)
	if err != nil {
		return err
	}
	if err := d.requireExec(); err != nil {
		return err
	}

	if err := assertWorkloadDirForDelete(ns); err != nil {
		return err
	}
	cleanupPlan, err := buildWorkloadCleanupPlan(ns.WorkloadDir, req.ProtectedTargets)
	if err != nil {
		return err
	}
	needSudo, err := d.preflight(ctx, req.Target)
	if err != nil {
		return err
	}
	if err := d.checkManaged(ctx, req.Target, needSudo, ns, true, nil, true); err != nil {
		return err
	}

	preDeleteTargets, err := d.resolveCleanupDeleteTargets(ctx, req.Target, needSudo, cleanupPlan)
	if err != nil {
		return err
	}
	if err := d.checkPathsMounts(ctx, req.Target, needSudo, ns.WorkloadDir, preDeleteTargets); err != nil {
		return err
	}

	// Step 1: disable --now (tolerate already-absent unit, never swallow permission/transport errors).
	writeOutputLine(req.Output, fmt.Sprintf("[remove] disabling %s", ns.UnitName))
	if err := d.runRemovalAction(ctx, req, needSudo, "systemctl disable --now", ns.UnitName, ns.UnitPath, "unit_name"); err != nil {
		return err
	}

	// Step 2: remove the validated unit file.
	writeOutputLine(req.Output, fmt.Sprintf("[remove] removing unit file %s", ns.UnitPath))
	rmUnitCmd := cLocaleCmd(sudoPrefix(needSudo) + fmt.Sprintf("rm -f -- %s", ShellQuote(ns.UnitPath)))
	if err := d.runAction(ctx, req.Target, rmUnitCmd, "remove unit file", req.Output); err != nil {
		return err
	}

	// Step 3: reload systemd daemon.
	writeOutputLine(req.Output, "[remove] reloading systemd daemon")
	reloadCmd := cLocaleCmd(sudoPrefix(needSudo) + "systemctl daemon-reload")
	if err := d.runAction(ctx, req.Target, reloadCmd, "systemctl daemon-reload", req.Output); err != nil {
		return err
	}

	// Step 4: re-enumerate and recheck mounts after teardown before removing non-mapped paths.
	postDeleteTargets, err := d.resolveCleanupDeleteTargets(ctx, req.Target, needSudo, cleanupPlan)
	if err != nil {
		return err
	}
	if err := d.checkPathsMounts(ctx, req.Target, needSudo, ns.WorkloadDir, postDeleteTargets); err != nil {
		return err
	}
	if err := d.removeWorkloadDirectory(ctx, req.Target, needSudo, cleanupPlan, postDeleteTargets, req.Output, true, d.runAction); err != nil {
		return err
	}

	return nil
}

func (d *SystemdDriver) runRemovalAction(ctx context.Context, req ControlRequest, sudo bool, action, unitName, unitPath, field string) error {
	unit := ShellQuote(unitName)
	cmd := cLocaleCmd(sudoPrefix(sudo) + action + " -- " + unit)
	out, code, err := d.execStreaming(ctx, req.Target, cmd, req.Output)
	if err != nil {
		return mapRemoteError(err)
	}
	if code == 0 {
		return nil
	}
	if isHostPermissionDeniedOutput(out) {
		return permissionDeniedError("root_or_passwordless_sudo", "remote permission denied during "+action)
	}
	if isSystemdMissingOutput(out) {
		return permissionDeniedError("systemd", "target server does not have an active systemd runtime")
	}
	if code == 126 || code == 127 || !isUnitNotFoundOutput(out) {
		return commandFailedError(action, code, out)
	}

	// The diagnostic may refer to a missing dependency. Only the manager's
	// current identity for the action's own unit can authorize cleanup.
	show := cLocaleCmd(sudoPrefix(sudo) + "systemctl show --all -p Id -p FragmentPath -p LoadState -- " + unit)
	res, err := d.exec.Exec(ctx, req.Target, show)
	if err != nil {
		return mapRemoteError(err)
	}
	absent, err := validateManagedSingleUnit(res, unitName, unitPath, field, true)
	if err != nil {
		return err
	}
	if !absent {
		return commandFailedError(action, code, out)
	}
	writeOutputLine(req.Output, fmt.Sprintf("[remove] unit %s already absent, continuing cleanup", unitName))
	return nil
}

// ParseSystemdShow maps `systemctl show -p LoadState -p ActiveState -p SubState -- <unit>`
// Key=Value output (and legacy value-only lines) to a StackPier observed_state string.
func ParseSystemdShow(output string) string {
	var loadState, activeState, subState string
	lines := make([]string, 0, 3)
	hasKeyValue := false
	for _, raw := range strings.Split(output, "\n") {
		line := strings.TrimSpace(strings.TrimSuffix(raw, "\r"))
		if line == "" {
			continue
		}
		if strings.ContainsRune(line, '=') {
			hasKeyValue = true
		}
		lines = append(lines, line)
	}
	if len(lines) == 0 {
		return ObservedStateUnknown
	}

	if hasKeyValue {
		for _, line := range lines {
			k, v, ok := strings.Cut(line, "=")
			if !ok {
				continue
			}
			switch strings.TrimSpace(k) {
			case "LoadState":
				loadState = strings.TrimSpace(v)
			case "ActiveState":
				activeState = strings.TrimSpace(v)
			case "SubState":
				subState = strings.TrimSpace(v)
			}
		}
	} else {
		loadState = lines[0]
		if len(lines) >= 2 {
			activeState = lines[1]
		}
		if len(lines) >= 3 {
			subState = lines[2]
		}
	}

	switch loadState {
	case "not-found":
		return ObservedStateUnknown
	case "error", "bad-setting":
		return ObservedStateFailed
	}

	switch activeState {
	case "active":
		if subState == "failed" {
			return ObservedStateFailed
		}
		return ObservedStateRunning
	case "inactive":
		if loadState == "loaded" || loadState == "masked" || loadState == "" {
			return ObservedStateStopped
		}
		return ObservedStateUnknown
	case "failed":
		return ObservedStateFailed
	case "activating", "reloading":
		return ObservedStateDeploying
	default:
		return ObservedStateUnknown
	}
}

func (d *SystemdDriver) installAndActivateUnit(
	ctx context.Context,
	target remote.Target,
	needSudo bool,
	ns Namespace,
	stageDir string,
	unitContent string,
	desiredState string,
	output io.Writer,
) (string, error) {
	writeOutputLine(output, fmt.Sprintf("[deploy] installing systemd unit %s (0644)", ns.UnitName))
	stageUnit := path.Join(stageDir, "unit.service")
	if err := d.uploadFile(ctx, target, stageUnit, strings.NewReader(unitContent)); err != nil {
		return "", err
	}
	if err := d.installFromStage(ctx, target, needSudo, stageUnit, ns.UnitPath, "0644", "install systemd unit", output); err != nil {
		return "", err
	}

	writeOutputLine(output, "[deploy] reloading systemd daemon")
	reloadCmd := cLocaleCmd(sudoPrefix(needSudo) + "systemctl daemon-reload")
	if err := d.runAction(ctx, target, reloadCmd, "systemctl daemon-reload", output); err != nil {
		return "", err
	}

	if err := d.checkManaged(ctx, target, needSudo, ns, false, nil, false); err != nil {
		return "", err
	}
	writeOutputLine(output, fmt.Sprintf("[deploy] applying desired state (%s)", desiredState))
	var stateCmd string
	quotedUnit := ShellQuote(ns.UnitName)
	sp := sudoPrefix(needSudo)
	if desiredState == DesiredStateRunning {
		stateCmd = cLocaleCompoundCmd(fmt.Sprintf(
			"%ssystemctl enable -- %s && %ssystemctl restart -- %s",
			sp, quotedUnit, sp, quotedUnit,
		))
	} else {
		stateCmd = cLocaleCmd(fmt.Sprintf("%ssystemctl disable --now -- %s", sp, quotedUnit))
	}
	if err := d.runAction(ctx, target, stateCmd, "apply desired_state", output); err != nil {
		return "", err
	}

	observed, err := d.queryUnitState(ctx, target, ns.UnitName)
	if err == nil && observed != desiredState {
		err = apperr.New(http.StatusInternalServerError, apperr.CodeInternalError, fmt.Sprintf("deployment observed %s, expected %s", observed, desiredState), nil)
	}
	return observed, err
}

type privilegeInfo struct {
	isRoot   bool
	needSudo bool
}

func (d *SystemdDriver) preflight(ctx context.Context, target remote.Target) (bool, error) {
	priv, err := d.resolvePrivilege(ctx, target, true)
	if err != nil {
		return false, err
	}
	return priv.needSudo, nil
}

func (d *SystemdDriver) resolvePrivilege(ctx context.Context, target remote.Target, requireElevated bool) (privilegeInfo, error) {
	const checkCmdWithSudo = `LC_ALL=C sh -c '
if command -v systemctl >/dev/null 2>&1 && [ -d /run/systemd/system ]; then
  printf "CAP_SYSTEMD=true\n"
else
  printf "CAP_SYSTEMD=false\n"
fi
UID_VAL=$(id -u 2>/dev/null || echo -1)
printf "UID=%s\n" "$UID_VAL"
if [ "$UID_VAL" = "0" ]; then
  printf "CAP_SUDO=true\n"
elif sudo -n true >/dev/null 2>&1; then
  printf "CAP_SUDO=true\n"
else
  printf "CAP_SUDO=false\n"
fi
'`
	const checkCmdNoSudo = `LC_ALL=C sh -c '
if command -v systemctl >/dev/null 2>&1 && [ -d /run/systemd/system ]; then
  printf "CAP_SYSTEMD=true\n"
else
  printf "CAP_SYSTEMD=false\n"
fi
UID_VAL=$(id -u 2>/dev/null || echo -1)
printf "UID=%s\n" "$UID_VAL"
if [ "$UID_VAL" = "0" ]; then
  printf "CAP_SUDO=true\n"
else
  printf "CAP_SUDO=false\n"
fi
'`
	checkCmd := checkCmdNoSudo
	if target.UseSudo {
		checkCmd = checkCmdWithSudo
	}
	res, err := d.exec.Exec(ctx, target, checkCmd)
	if err != nil {
		return privilegeInfo{}, mapRemoteError(err)
	}
	if res.ExitCode != 0 {
		return privilegeInfo{}, commandFailedError("preflight check", res.ExitCode, res.Stdout+"\n"+res.Stderr)
	}

	var hasSystemd, hasSudo bool
	uid := -1
	for _, raw := range strings.Split(res.Stdout, "\n") {
		line := strings.TrimSpace(strings.TrimSuffix(raw, "\r"))
		k, v, ok := strings.Cut(line, "=")
		if !ok {
			continue
		}
		switch k {
		case "CAP_SYSTEMD":
			hasSystemd = v == "true"
		case "CAP_SUDO":
			hasSudo = v == "true"
		case "UID":
			if parsed, err := strconv.Atoi(v); err == nil {
				uid = parsed
			}
		}
	}

	if !hasSystemd {
		return privilegeInfo{}, permissionDeniedError("systemd", "target server does not have an active systemd runtime")
	}
	if uid == 0 {
		return privilegeInfo{isRoot: true, needSudo: false}, nil
	}
	if target.UseSudo {
		if !hasSudo {
			return privilegeInfo{}, permissionDeniedError("root_or_passwordless_sudo", "target server requires root or passwordless sudo privileges")
		}
		return privilegeInfo{isRoot: false, needSudo: true}, nil
	}
	if requireElevated {
		return privilegeInfo{}, permissionDeniedError("root_or_passwordless_sudo", "target server requires root or passwordless sudo privileges")
	}
	return privilegeInfo{isRoot: false, needSudo: false}, nil
}

func (d *SystemdDriver) queryUnitState(ctx context.Context, target remote.Target, unitName string) (string, error) {
	cmd := cLocaleCmd(fmt.Sprintf("systemctl show -p LoadState -p ActiveState -p SubState -- %s", ShellQuote(unitName)))
	res, err := d.exec.Exec(ctx, target, cmd)
	if err != nil {
		return "", mapRemoteError(err)
	}
	if res.ExitCode != 0 {
		combined := res.Stdout + "\n" + res.Stderr
		if isSystemdMissingOutput(combined) {
			return "", permissionDeniedError("systemd", "target server does not have an active systemd runtime")
		}
		return "", commandFailedError("systemctl show", res.ExitCode, combined)
	}
	return ParseSystemdShow(res.Stdout), nil
}

func (d *SystemdDriver) verifyRemoteSHA256(ctx context.Context, target remote.Target, remotePath, expectedSHA string) error {
	cmd := cLocaleCmd(fmt.Sprintf("sha256sum -- %s", ShellQuote(remotePath)))
	res, err := d.exec.Exec(ctx, target, cmd)
	if err != nil {
		return mapRemoteError(err)
	}
	if res.ExitCode != 0 {
		return commandFailedError("sha256sum", res.ExitCode, res.Stdout+"\n"+res.Stderr)
	}
	fields := strings.Fields(res.Stdout)
	if len(fields) == 0 {
		return apperr.New(http.StatusInternalServerError, apperr.CodeInternalError, "failed to parse remote sha256sum output", nil)
	}
	actual := strings.ToLower(strings.TrimPrefix(fields[0], `\`))
	if actual != expectedSHA {
		return apperr.New(http.StatusInternalServerError, apperr.CodeInternalError, "remote artifact sha256 mismatch", map[string]any{
			"expected_sha256": expectedSHA,
			"actual_sha256":   actual,
		})
	}
	return nil
}

func (d *remoteDriver) newStageDir(taskID string) (string, error) {
	suffix, err := d.randHex(8)
	if err != nil {
		return "", apperr.New(http.StatusInternalServerError, apperr.CodeInternalError, "failed to generate staging directory token", nil)
	}
	dir := StageDirPrefix + taskID + "-" + suffix
	if !isSafeStageDir(dir) {
		return "", validationError("stage_dir", "invalid_stage_dir", "invalid staging directory path")
	}
	return dir, nil
}

func (d *remoteDriver) createStageDir(ctx context.Context, target remote.Target, stageDir string, output io.Writer) error {
	return d.createStageDirUsing(ctx, target, stageDir, output, func(cmd string) (string, int, error) {
		return d.execStreaming(ctx, target, cmd, output)
	})
}

// run selects the command output policy. Collision checks and ownership-guarded
// cleanup on lost acknowledgement are the same for every workload type.
func (d *remoteDriver) createStageDirUsing(ctx context.Context, target remote.Target, stageDir string, output io.Writer, run func(string) (string, int, error)) error {
	token, err := d.randHex(16)
	if err != nil {
		return err
	}
	return d.createOwnedStage(ctx, target, stageDir, token, output, run)
}

func (d *remoteDriver) createOwnedStage(ctx context.Context, target remote.Target, stageDir, token string, output io.Writer, run func(string) (string, int, error)) error {
	if !isSafeStageDir(stageDir) {
		return validationError("stage_dir", "invalid_stage_dir", "invalid staging directory path")
	}
	marker := ShellQuote(path.Join(stageDir, ".owner-"+token))
	// Roll back only after exclusive mkdir succeeds. Isolate the redirection:
	// a failed redirection on ':' can terminate a non-interactive POSIX shell.
	// Without a marker we may only remove the newly created, empty directory.
	cmd := cLocaleCompoundCmd(fmt.Sprintf("umask 077 && mkdir -m 0700 -- %[1]s || exit 1; (: > %[2]s) || { rmdir -- %[1]s; exit 1; }", ShellQuote(stageDir), marker))
	text, code, err := run(cmd)
	if err != nil {
		// A lost acknowledgement can also hide EEXIST. Only our marker proves creation.
		guard := fmt.Sprintf(`[ ! -L %s ] && [ "$(stat -c %%u:%%a -- %s)" = "$(id -u):700" ] && [ -f %s ] && `, ShellQuote(stageDir), ShellQuote(stageDir), marker)
		d.removeStageDir(ctx, target, stageDir, guard, output)
		return mapRemoteError(err)
	}
	if code != 0 {
		if isHostPermissionDeniedOutput(text) {
			return permissionDeniedError("root_or_passwordless_sudo", "remote permission denied creating staging directory")
		}
		return commandFailedError("create staging directory", code, text)
	}
	return nil
}

func (d *remoteDriver) cleanupStageDir(ctx context.Context, target remote.Target, stageDir string, output io.Writer) {
	d.removeStageDir(ctx, target, stageDir, "", output)
}

func (d *remoteDriver) removeStageDir(ctx context.Context, target remote.Target, stageDir, guard string, output io.Writer) {
	if !isSafeStageDir(stageDir) {
		return
	}
	cleanupCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), d.cleanupTimeout)
	defer cancel()

	cmd := cLocaleCmd(guard + fmt.Sprintf("rm -rf -- %s", ShellQuote(stageDir)))
	res, err := d.exec.Exec(cleanupCtx, target, cmd)
	if err != nil || res.ExitCode != 0 {
		writeOutputLine(output, "[deploy] warning: failed to remove remote staging directory")
	}
}

func (d *SystemdDriver) installFromStage(
	ctx context.Context,
	target remote.Target,
	needSudo bool,
	stageFile string,
	destPath string,
	mode string,
	stepName string,
	output io.Writer,
) error {
	suffix, err := d.randHex(6)
	if err != nil {
		return apperr.New(http.StatusInternalServerError, apperr.CodeInternalError, "failed to generate temp install token", nil)
	}
	destTmp := path.Join(path.Dir(destPath), ".stackpier.tmp."+suffix)
	sp := sudoPrefix(needSudo)
	cmd := cLocaleCompoundCmd(fmt.Sprintf(
		"%stest ! -e %s && %stest ! -L %s || exit 1; %sinstall -m %s -T -- %s %s && %smv -Tf -- %s %s || { %srm -f -- %s; exit 1; }",
		sp, ShellQuote(destTmp), sp, ShellQuote(destTmp), sp, mode, ShellQuote(stageFile), ShellQuote(destTmp),
		sp, ShellQuote(destTmp), ShellQuote(destPath),
		sp, ShellQuote(destTmp),
	))
	return d.runAction(ctx, target, cmd, stepName, output)
}

func (d *SystemdDriver) switchCurrentSymlink(
	ctx context.Context,
	target remote.Target,
	needSudo bool,
	workloadDir string,
	relTarget string,
	output io.Writer,
) error {
	suffix, err := d.randHex(6)
	if err != nil {
		return apperr.New(http.StatusInternalServerError, apperr.CodeInternalError, "failed to generate temp symlink token", nil)
	}
	tmpLink := path.Join(workloadDir, ".current.tmp."+suffix)
	currentLink := path.Join(workloadDir, "current")
	sp := sudoPrefix(needSudo)
	cmd := cLocaleCompoundCmd(fmt.Sprintf(
		"%stest ! -e %s && %stest ! -L %s || exit 1; %sln -sfn -- %s %s && %smv -Tf -- %s %s || { %srm -f -- %s; exit 1; }",
		sp, ShellQuote(tmpLink), sp, ShellQuote(tmpLink), sp, ShellQuote(relTarget), ShellQuote(tmpLink),
		sp, ShellQuote(tmpLink), ShellQuote(currentLink),
		sp, ShellQuote(tmpLink),
	))
	return d.runAction(ctx, target, cmd, "switch current symlink", output)
}

func (d *remoteDriver) uploadFile(ctx context.Context, target remote.Target, remotePath string, src io.Reader) error {
	if err := d.uploader.Upload(ctx, target, remotePath, src); err != nil {
		return mapRemoteError(err)
	}
	return nil
}

func (d *SystemdDriver) runAction(ctx context.Context, target remote.Target, cmd, stepName string, output io.Writer) error {
	combined, exitCode, err := d.execStreaming(ctx, target, cmd, output)
	if err != nil {
		return mapRemoteError(err)
	}
	if exitCode != 0 {
		if isPermissionDeniedOutput(combined) {
			return permissionDeniedError("root_or_passwordless_sudo", fmt.Sprintf("remote permission denied during %s", stepName))
		}
		return commandFailedError(stepName, exitCode, combined)
	}
	return nil
}

func (d *remoteDriver) execStreaming(ctx context.Context, target remote.Target, cmd string, output io.Writer) (string, int, error) {
	if d.streamExec != nil {
		return d.streamExec.ExecStream(ctx, target, cmd, output, defaultStreamMaxBytes)
	}
	res, err := d.exec.Exec(ctx, target, cmd)
	if output != nil {
		if res.Stdout != "" {
			_, _ = io.WriteString(output, res.Stdout)
		}
		if res.Stderr != "" {
			_, _ = io.WriteString(output, res.Stderr)
		}
	}
	combined := res.Stdout
	if res.Stderr != "" {
		if combined != "" && !strings.HasSuffix(combined, "\n") {
			combined += "\n"
		}
		combined += res.Stderr
	}
	return combined, res.ExitCode, err
}

func (d *SystemdDriver) requireExec() error {
	if d == nil || d.exec == nil {
		return apperr.New(http.StatusInternalServerError, apperr.CodeInternalError, "remote executor is not configured", nil)
	}
	return nil
}

func (d *SystemdDriver) requireExecAndUploader() error {
	if err := d.requireExec(); err != nil {
		return err
	}
	if d.uploader == nil {
		return apperr.New(http.StatusInternalServerError, apperr.CodeInternalError, "remote uploader is not configured", nil)
	}
	return nil
}

func assertWorkloadDirForDelete(ns Namespace) error {
	checked, err := ValidateNamespace(ns.ManagedRoot, ns.Slug, ns.UnitName, ns.WorkloadDir)
	if err != nil {
		return err
	}
	if checked.WorkloadDir == "" ||
		checked.WorkloadDir == "/" ||
		checked.WorkloadDir != ManagedWorkloadDir(checked.ManagedRoot, checked.Slug) ||
		!strings.HasPrefix(checked.WorkloadDir, checked.ManagedRoot+"/workloads/") {
		return validationError("workload_dir", "unmanaged_dir", "refusing to delete non-managed workload directory")
	}
	return nil
}

func isSafeStageDir(dir string) bool {
	if !strings.HasPrefix(dir, StageDirPrefix) || len(dir) <= len(StageDirPrefix) {
		return false
	}
	if strings.Contains(dir, "..") || containsControlChar(dir) || containsWhitespace(dir) {
		return false
	}
	rest := strings.TrimPrefix(dir, StageDirPrefix)
	return !strings.ContainsAny(rest, `/\`)
}

func managedMkdir(sudo bool, dir string) string {
	return cLocaleCompoundCmd(sudoPrefix(sudo) + `sh -c 'umask 022; exec "$@"' sh mkdir -p -- ` + ShellQuote(dir))
}

func sudoPrefix(needSudo bool) string {
	if needSudo {
		return "sudo -n "
	}
	return ""
}

func cLocaleCmd(cmd string) string {
	return "LC_ALL=C " + cmd
}

func cLocaleCompoundCmd(cmd string) string {
	return "export LC_ALL=C; " + cmd
}

func truncateTailBytes(s string, maxBytes int) string {
	if maxBytes <= 0 || len(s) <= maxBytes {
		return s
	}
	return s[len(s)-maxBytes:]
}

func writeOutputLine(w io.Writer, line string) {
	if w == nil {
		return
	}
	_, _ = io.WriteString(w, line+"\n")
}

func cryptoRandHex(nBytes int) (string, error) {
	buf := make([]byte, nBytes)
	if _, err := rand.Read(buf); err != nil {
		return "", err
	}
	return hex.EncodeToString(buf), nil
}

func permissionDeniedError(required, message string) *apperr.AppError {
	return apperr.New(http.StatusUnprocessableEntity, apperr.CodeRemotePermissionDenied, message, map[string]any{
		"required": required,
	})
}

func commandFailedError(stepName string, exitCode int, _ string) *apperr.AppError {
	return apperr.New(
		http.StatusInternalServerError,
		apperr.CodeInternalError,
		fmt.Sprintf("remote command %s failed (exit code %d)", stepName, exitCode),
		map[string]any{
			"step":      stepName,
			"exit_code": exitCode,
		},
	)
}

func mapRemoteError(err error) error {
	if err == nil {
		return nil
	}
	var appErr *apperr.AppError
	if errors.As(err, &appErr) && appErr != nil {
		return appErr
	}
	var hostKeyErr *remote.HostKeyMismatchError
	if errors.As(err, &hostKeyErr) {
		return apperr.New(http.StatusConflict, apperr.CodeSSHHostKeyMismatch, "ssh host key mismatch", map[string]any{
			"expected_fingerprint": hostKeyErr.ExpectedFingerprint,
			"observed_fingerprint": hostKeyErr.ObservedFingerprint,
		})
	}
	var authErr *remote.AuthError
	if errors.As(err, &authErr) {
		return apperr.New(http.StatusBadGateway, apperr.CodeSSHAuthFailed, authErr.Error(), nil)
	}
	var timeoutErr *remote.TimeoutError
	if errors.As(err, &timeoutErr) {
		return apperr.New(http.StatusGatewayTimeout, apperr.CodeSSHTimeout, timeoutErr.Error(), nil)
	}
	var connectErr *remote.ConnectError
	if errors.As(err, &connectErr) {
		return apperr.New(http.StatusBadGateway, apperr.CodeSSHConnectFailed, connectErr.Error(), nil)
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return apperr.New(http.StatusGatewayTimeout, apperr.CodeSSHTimeout, "remote operation timed out", nil)
	}
	if errors.Is(err, context.Canceled) {
		return err
	}
	return apperr.New(http.StatusInternalServerError, apperr.CodeInternalError, err.Error(), nil)
}

func isPermissionDeniedOutput(output string) bool {
	lower := strings.ToLower(output)
	for _, needle := range []string{
		"a password is required",
		"no tty present",
		"not in the sudoers file",
		"interactive authentication required",
		"insufficient permissions",
		"access denied",
		"permission denied",
		"operation not permitted",
		"sudo: command not found",
		"sudo: not found",
	} {
		if strings.Contains(lower, needle) {
			return true
		}
	}
	return false
}

func isJournalctlPermissionHintLine(line string) bool {
	lower := strings.ToLower(strings.TrimSpace(strings.TrimSuffix(line, "\r")))
	return strings.HasPrefix(lower, "hint: you are currently not seeing messages from other users and the system") ||
		strings.HasPrefix(lower, "you are currently not seeing messages from other users and the system")
}

func isJournalctlPermissionHint(output string) bool {
	for _, raw := range strings.Split(output, "\n") {
		if isJournalctlPermissionHintLine(raw) {
			return true
		}
	}
	return false
}

func hasJournalLogContent(output string) bool {
	for _, raw := range strings.Split(output, "\n") {
		line := strings.TrimSpace(strings.TrimSuffix(raw, "\r"))
		if line == "" {
			continue
		}
		lower := strings.ToLower(line)
		if isJournalctlPermissionHintLine(line) ||
			((strings.HasPrefix(lower, "users in groups ") || strings.HasPrefix(lower, "users in group ")) && strings.Contains(lower, "can see all messages")) ||
			strings.HasPrefix(lower, "pass -q to turn off this notice") ||
			lower == "-- no entries --" ||
			(strings.HasPrefix(lower, "-- logs begin at ") && strings.HasSuffix(lower, " --")) ||
			(strings.HasPrefix(lower, "-- journal begins at ") && strings.HasSuffix(lower, " --")) {
			continue
		}
		return true
	}
	return false
}

func isSystemdMissingOutput(output string) bool {
	lower := strings.ToLower(output)
	for _, needle := range []string{
		"system has not been booted with systemd",
		"systemctl: command not found",
		"journalctl: command not found",
		"systemd-analyze: command not found",
		"systemctl: not found",
		"journalctl: not found",
		"systemd-analyze: not found",
	} {
		if strings.Contains(lower, needle) {
			return true
		}
	}
	return false
}

func isUnitNotFoundOutput(output string) bool {
	lower := strings.ToLower(output)
	for _, needle := range []string{
		"does not exist",
		"not loaded",
		"could not be found",
		"no such file or directory",
		"not-found",
	} {
		if strings.Contains(lower, needle) {
			return true
		}
	}
	return false
}
