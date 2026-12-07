package driver

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"path"
	"strings"

	"github.com/kongshan4219/stackpier/internal/apperr"
	"github.com/kongshan4219/stackpier/internal/remote"
)

// DeploySystemdTimerRequest contains inputs for deploying a systemd_timer workload.
type DeploySystemdTimerRequest struct {
	WorkloadRef
	BeforeMutation func() error
	TaskID         string
	// Description is a single-line systemd [Unit] Description= value.
	// Control characters, newlines, and trailing line-continuation backslashes ('\') are forbidden;
	// pass a single-line summary or leave empty to use the default StackPier description.
	Description   string
	DesiredState  string
	ExecStart     string
	ScriptContent string
	OnCalendars   []string
	Persistent    bool
	WorkingDir    string
	RunUser       string
	Env           map[string]string
	Output        io.Writer
}

// DeploySystemdTimer validates schedule expressions remotely via systemd-analyze calendar
// before mutating the target host, installs optional run.sh (0755) and .env (0600),
// atomically deploys managed .service (Type=oneshot) and .timer units, reloads systemd,
// applies desired_state (enabled/disabled) on the .timer unit, and verifies observed state.
func (d *SystemdDriver) DeploySystemdTimer(ctx context.Context, req DeploySystemdTimerRequest) (DeployResult, error) {
	tns, err := ValidateTimerNamespace(req.ManagedRoot, req.Slug, req.UnitName, req.TimerUnitName, req.WorkloadDir)
	if err != nil {
		return DeployResult{}, err
	}
	taskID, err := validateTaskID(req.TaskID)
	if err != nil {
		return DeployResult{}, err
	}
	desiredState, err := validateTimerDesiredState(req.DesiredState)
	if err != nil {
		return DeployResult{}, err
	}
	onCalendars, err := validateOnCalendars(req.OnCalendars)
	if err != nil {
		return DeployResult{}, err
	}
	execStart, scriptContent, hasScript, err := validateTimerExecAndScript(req.ExecStart, req.ScriptContent, tns.WorkloadDir)
	if err != nil {
		return DeployResult{}, err
	}
	workingDir, err := validateWorkingDir(req.WorkingDir)
	if err != nil {
		return DeployResult{}, err
	}
	if workingDir == "" {
		workingDir = tns.WorkloadDir
	}
	runUser, err := validateRunUser(req.RunUser)
	if err != nil {
		return DeployResult{}, err
	}
	description, err := validateTimerDescription(req.Description, tns.Slug)
	if err != nil {
		return DeployResult{}, err
	}
	envContent, err := RenderEnvFile(req.Env)
	if err != nil {
		return DeployResult{}, err
	}

	envPath := path.Join(tns.WorkloadDir, ".env")
	runScriptPath := path.Join(tns.WorkloadDir, "run.sh")
	if !strings.HasPrefix(runScriptPath, tns.WorkloadDir+"/") {
		return DeployResult{}, validationError("script_content", "path_traversal", "script path escapes workload directory")
	}

	serviceUnitContent, err := renderTimerServiceUnit(timerServiceRenderConfig{
		Description: description,
		WorkingDir:  workingDir,
		RunUser:     runUser,
		EnvFilePath: envPath,
		ExecStart:   execStart,
	})
	if err != nil {
		return DeployResult{}, err
	}
	timerUnitContent, err := renderTimerUnit(timerUnitRenderConfig{
		Description: description,
		OnCalendars: onCalendars,
		Persistent:  req.Persistent,
		ServiceUnit: tns.UnitName,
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

	// Validate every OnCalendar expression on the target host BEFORE BeforeMutation
	// and BEFORE touching the remote filesystem or creating any staging directory.
	for _, expr := range onCalendars {
		writeOutputLine(req.Output, fmt.Sprintf("[deploy] validating OnCalendar schedule %q", expr))
		if err := d.validateRemoteOnCalendar(ctx, req.Target, expr); err != nil {
			return DeployResult{}, err
		}
	}

	if err := d.checkManagedTimer(ctx, req.Target, needSudo, tns, true, []string{envPath, runScriptPath}, true); err != nil {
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

	mkdirCmd := managedMkdir(needSudo, tns.WorkloadDir)
	if err := d.runAction(ctx, req.Target, mkdirCmd, "create workload directory", req.Output); err != nil {
		return DeployResult{}, err
	}

	if hasScript {
		writeOutputLine(req.Output, "[deploy] installing run.sh (0755)")
		stageScript := path.Join(stageDir, "run.sh")
		if err := d.uploadFile(ctx, req.Target, stageScript, strings.NewReader(scriptContent)); err != nil {
			return DeployResult{}, err
		}
		if err := d.installFromStage(ctx, req.Target, needSudo, stageScript, runScriptPath, "0755", "install run.sh", req.Output); err != nil {
			return DeployResult{}, err
		}
	}

	writeOutputLine(req.Output, "[deploy] installing .env (0600)")
	stageEnv := path.Join(stageDir, "env")
	if err := d.uploadFile(ctx, req.Target, stageEnv, strings.NewReader(envContent)); err != nil {
		return DeployResult{}, err
	}
	if err := d.installFromStage(ctx, req.Target, needSudo, stageEnv, envPath, "0600", "install .env", req.Output); err != nil {
		return DeployResult{}, err
	}

	observed, err := d.installAndActivateTimerUnits(ctx, req.Target, needSudo, tns, stageDir, serviceUnitContent, timerUnitContent, desiredState, req.Output)
	if err != nil {
		return DeployResult{}, err
	}

	if !hasScript {
		writeOutputLine(req.Output, "[deploy] cleaning up stale run.sh if present")
		rmScriptCmd := cLocaleCmd(sudoPrefix(needSudo) + fmt.Sprintf("rm -f -- %s", ShellQuote(runScriptPath)))
		if err := d.runAction(ctx, req.Target, rmScriptCmd, "remove stale run.sh", req.Output); err != nil {
			return DeployResult{}, err
		}
	}

	return DeployResult{
		ObservedState: observed,
		Namespace:     tns.Namespace,
	}, nil
}

// StartTimer enables and starts the managed systemd .timer unit and returns its observed state.
func (d *SystemdDriver) StartTimer(ctx context.Context, req ControlRequest) (string, error) {
	return d.controlTimerUnit(ctx, req, "enable --now", "systemctl enable --now")
}

// StopTimer disables and stops the managed systemd .timer unit and returns its observed state.
func (d *SystemdDriver) StopTimer(ctx context.Context, req ControlRequest) (string, error) {
	return d.controlTimerUnit(ctx, req, "disable --now", "systemctl disable --now")
}

func (d *SystemdDriver) controlTimerUnit(ctx context.Context, req ControlRequest, subcmd, stepName string) (string, error) {
	tns, err := ValidateTimerNamespace(req.ManagedRoot, req.Slug, req.UnitName, req.TimerUnitName, req.WorkloadDir)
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

	if err := d.checkManagedTimer(ctx, req.Target, needSudo, tns, true, nil, true); err != nil {
		return "", err
	}
	cmd := cLocaleCmd(sudoPrefix(needSudo) + fmt.Sprintf("systemctl %s -- %s", subcmd, ShellQuote(tns.TimerUnitName)))
	if err := d.runAction(ctx, req.Target, cmd, stepName, req.Output); err != nil {
		return "", err
	}

	return d.queryTimerState(ctx, req.Target, tns.TimerUnitName)
}

// TriggerTimer immediately starts the managed oneshot .service unit and returns the
// observed state of the managed .timer unit (preserving enabled/disabled state).
func (d *SystemdDriver) TriggerTimer(ctx context.Context, req ControlRequest) (string, error) {
	tns, err := ValidateTimerNamespace(req.ManagedRoot, req.Slug, req.UnitName, req.TimerUnitName, req.WorkloadDir)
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

	if err := d.checkManagedTimer(ctx, req.Target, needSudo, tns, true, nil, true); err != nil {
		return "", err
	}
	cmd := cLocaleCmd(sudoPrefix(needSudo) + fmt.Sprintf("systemctl start -- %s", ShellQuote(tns.UnitName)))
	if err := d.runAction(ctx, req.Target, cmd, "systemctl start", req.Output); err != nil {
		return "", err
	}

	return d.queryTimerState(ctx, req.Target, tns.TimerUnitName)
}

// SyncTimerStatus queries systemctl show for the managed .timer unit and maps it
// to a StackPier observed_state (enabled/disabled/failed/deploying/unknown).
func (d *SystemdDriver) SyncTimerStatus(ctx context.Context, req SyncStatusRequest) (string, error) {
	tns, err := ValidateTimerNamespace(req.ManagedRoot, req.Slug, req.UnitName, req.TimerUnitName, req.WorkloadDir)
	if err != nil {
		return "", err
	}
	if err := d.requireExec(); err != nil {
		return "", err
	}
	cmd := cLocaleCmd("systemctl show --all -p Id -p FragmentPath -p LoadState -p ActiveState -p SubState -- " + ShellQuote(tns.TimerUnitName))
	res, err := d.exec.Exec(ctx, req.Target, cmd)
	if err != nil {
		return "", mapRemoteError(err)
	}
	if _, err := validateManagedSingleUnit(res, tns.TimerUnitName, tns.TimerUnitPath, "timer_unit_name", true); err != nil {
		return "", err
	}
	return ParseSystemdTimerShow(res.Stdout), nil
}

// RemoveTimer disables the managed .timer, stops the managed .service, deletes both
// unit files, reloads systemd, and deletes <workload_dir>.
func (d *SystemdDriver) RemoveTimer(ctx context.Context, req ControlRequest) error {
	tns, err := ValidateTimerNamespace(req.ManagedRoot, req.Slug, req.UnitName, req.TimerUnitName, req.WorkloadDir)
	if err != nil {
		return err
	}
	if err := d.requireExec(); err != nil {
		return err
	}
	if err := assertTimerUnitsAndDirForDelete(tns); err != nil {
		return err
	}
	cleanupPlan, err := buildWorkloadCleanupPlan(tns.WorkloadDir, req.ProtectedTargets)
	if err != nil {
		return err
	}

	needSudo, err := d.preflight(ctx, req.Target)
	if err != nil {
		return err
	}
	if err := d.checkManagedTimer(ctx, req.Target, needSudo, tns, true, nil, true); err != nil {
		return err
	}

	preDeleteTargets, err := d.resolveCleanupDeleteTargets(ctx, req.Target, needSudo, cleanupPlan)
	if err != nil {
		return err
	}
	if err := d.checkPathsMounts(ctx, req.Target, needSudo, tns.WorkloadDir, preDeleteTargets); err != nil {
		return err
	}
	sp := sudoPrefix(needSudo)

	// Step 1: disable --now .timer (tolerate already-absent unit, never swallow permission/transport errors).
	writeOutputLine(req.Output, fmt.Sprintf("[remove] disabling %s", tns.TimerUnitName))
	if err := d.timerRemovalAction(ctx, req, needSudo, "systemctl disable --now", tns.TimerUnitName, tns.TimerUnitPath, "timer_unit_name"); err != nil {
		return err
	}

	// Step 2: stop .service (tolerate already-absent unit, never swallow permission/transport errors).
	writeOutputLine(req.Output, fmt.Sprintf("[remove] stopping %s", tns.UnitName))
	if err := d.timerRemovalAction(ctx, req, needSudo, "systemctl stop", tns.UnitName, tns.UnitPath, "unit_name"); err != nil {
		return err
	}

	// Step 3: remove the validated .timer and .service unit files.
	writeOutputLine(req.Output, fmt.Sprintf("[remove] removing unit files %s and %s", tns.TimerUnitPath, tns.UnitPath))
	rmUnitsCmd := cLocaleCmd(sp + fmt.Sprintf("rm -f -- %s %s", ShellQuote(tns.TimerUnitPath), ShellQuote(tns.UnitPath)))
	if err := d.runAction(ctx, req.Target, rmUnitsCmd, "remove unit files", req.Output); err != nil {
		return err
	}

	// Step 4: reload systemd daemon.
	writeOutputLine(req.Output, "[remove] reloading systemd daemon")
	reloadCmd := cLocaleCmd(sp + "systemctl daemon-reload")
	if err := d.runAction(ctx, req.Target, reloadCmd, "systemctl daemon-reload", req.Output); err != nil {
		return err
	}

	// Step 5: re-enumerate and recheck mounts after teardown before removing non-mapped paths.
	postDeleteTargets, err := d.resolveCleanupDeleteTargets(ctx, req.Target, needSudo, cleanupPlan)
	if err != nil {
		return err
	}
	if err := d.checkPathsMounts(ctx, req.Target, needSudo, tns.WorkloadDir, postDeleteTargets); err != nil {
		return err
	}
	if err := d.removeWorkloadDirectory(ctx, req.Target, needSudo, cleanupPlan, postDeleteTargets, req.Output, true, d.runAction); err != nil {
		return err
	}

	return nil
}

func (d *SystemdDriver) timerRemovalAction(ctx context.Context, req ControlRequest, sudo bool, action, unitName, unitPath, field string) error {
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

// ParseSystemdTimerShow maps `systemctl show -p LoadState -p ActiveState -p SubState -- <unit>.timer`
// output to a StackPier timer observed_state string (enabled/disabled/failed/deploying/unknown).
func ParseSystemdTimerShow(output string) string {
	switch ParseSystemdShow(output) {
	case ObservedStateRunning:
		return ObservedStateEnabled
	case ObservedStateStopped:
		return ObservedStateDisabled
	case ObservedStateFailed:
		return ObservedStateFailed
	case ObservedStateDeploying:
		return ObservedStateDeploying
	default:
		return ObservedStateUnknown
	}
}

func (d *SystemdDriver) installAndActivateTimerUnits(
	ctx context.Context,
	target remote.Target,
	needSudo bool,
	tns TimerNamespace,
	stageDir string,
	serviceUnitContent string,
	timerUnitContent string,
	desiredState string,
	output io.Writer,
) (string, error) {
	writeOutputLine(output, fmt.Sprintf("[deploy] installing systemd service unit %s (0644)", tns.UnitName))
	stageService := path.Join(stageDir, "unit.service")
	if err := d.uploadFile(ctx, target, stageService, strings.NewReader(serviceUnitContent)); err != nil {
		return "", err
	}
	if err := d.installFromStage(ctx, target, needSudo, stageService, tns.UnitPath, "0644", "install systemd service unit", output); err != nil {
		return "", err
	}

	writeOutputLine(output, fmt.Sprintf("[deploy] installing systemd timer unit %s (0644)", tns.TimerUnitName))
	stageTimer := path.Join(stageDir, "unit.timer")
	if err := d.uploadFile(ctx, target, stageTimer, strings.NewReader(timerUnitContent)); err != nil {
		return "", err
	}
	if err := d.installFromStage(ctx, target, needSudo, stageTimer, tns.TimerUnitPath, "0644", "install systemd timer unit", output); err != nil {
		return "", err
	}

	writeOutputLine(output, "[deploy] reloading systemd daemon")
	sp := sudoPrefix(needSudo)
	reloadCmd := cLocaleCmd(sp + "systemctl daemon-reload")
	if err := d.runAction(ctx, target, reloadCmd, "systemctl daemon-reload", output); err != nil {
		return "", err
	}

	if err := d.checkManagedTimer(ctx, target, needSudo, tns, false, nil, false); err != nil {
		return "", err
	}

	writeOutputLine(output, fmt.Sprintf("[deploy] applying desired state (%s)", desiredState))
	quotedTimer := ShellQuote(tns.TimerUnitName)
	var stateCmd string
	if desiredState == DesiredStateEnabled {
		stateCmd = cLocaleCmd(fmt.Sprintf("%ssystemctl enable --now -- %s", sp, quotedTimer))
	} else {
		stateCmd = cLocaleCmd(fmt.Sprintf("%ssystemctl disable --now -- %s", sp, quotedTimer))
	}
	if err := d.runAction(ctx, target, stateCmd, "apply desired_state", output); err != nil {
		return "", err
	}

	observed, err := d.queryTimerState(ctx, target, tns.TimerUnitName)
	if err == nil && observed != desiredState {
		err = apperr.New(http.StatusInternalServerError, apperr.CodeInternalError, fmt.Sprintf("deployment observed %s, expected %s", observed, desiredState), nil)
	}
	return observed, err
}

func (d *SystemdDriver) validateRemoteOnCalendar(ctx context.Context, target remote.Target, expr string) error {
	cmd := cLocaleCmd("systemd-analyze calendar -- " + ShellQuote(expr))
	res, err := d.exec.Exec(ctx, target, cmd)
	if err != nil {
		return mapRemoteError(err)
	}
	if res.ExitCode != 0 {
		if res.ExitCode == 126 {
			return permissionDeniedError("systemd", "remote permission denied while running systemd-analyze calendar")
		}
		if res.ExitCode == 127 {
			return permissionDeniedError("systemd", "systemd-analyze is unavailable on target server")
		}
		combined := res.Stdout + "\n" + res.Stderr
		if isCalendarParseErrorOutput(combined) {
			return validationError("spec.schedule", "invalid_on_calendar", fmt.Sprintf("invalid systemd OnCalendar expression %q", expr))
		}
		if isPermissionDeniedOutput(combined) {
			return permissionDeniedError("systemd", "remote permission denied while running systemd-analyze calendar")
		}
		if isSystemdMissingOutput(combined) {
			return permissionDeniedError("systemd", "systemd-analyze is unavailable on target server")
		}
		return validationError("spec.schedule", "invalid_on_calendar", fmt.Sprintf("invalid systemd OnCalendar expression %q", expr))
	}
	return nil
}

func isCalendarParseErrorOutput(output string) bool {
	return strings.Contains(strings.ToLower(output), "failed to parse calendar specification")
}

func (d *SystemdDriver) queryTimerState(ctx context.Context, target remote.Target, timerUnitName string) (string, error) {
	cmd := cLocaleCmd(fmt.Sprintf("systemctl show -p LoadState -p ActiveState -p SubState -- %s", ShellQuote(timerUnitName)))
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
	return ParseSystemdTimerShow(res.Stdout), nil
}

func validateTimerDesiredState(raw string) (string, error) {
	if raw == "" {
		return DesiredStateEnabled, nil
	}
	if raw != DesiredStateEnabled && raw != DesiredStateDisabled {
		return "", validationError("desired_state", "invalid_value", "desired_state must be 'enabled' or 'disabled'")
	}
	return raw, nil
}

func validateTimerDescription(raw, slug string) (string, error) {
	if raw == "" {
		return fmt.Sprintf("StackPier managed timer (%s)", slug), nil
	}
	if containsControlChar(raw) {
		return "", validationError("description", "invalid_characters", "description must not contain control characters or newlines")
	}
	if hasTrailingBackslash(raw) {
		return "", validationError("description", "trailing_backslash", "description must not end with a line-continuation backslash")
	}
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return fmt.Sprintf("StackPier managed timer (%s)", slug), nil
	}
	if hasTrailingBackslash(trimmed) {
		return "", validationError("description", "trailing_backslash", "description must not end with a line-continuation backslash")
	}
	return trimmed, nil
}

func validateOnCalendars(exprs []string) ([]string, error) {
	if len(exprs) == 0 {
		return nil, validationError("spec.schedule", "required", "at least one OnCalendar expression is required")
	}
	out := make([]string, 0, len(exprs))
	for _, raw := range exprs {
		if containsControlChar(raw) {
			return nil, validationError("spec.schedule", "invalid_characters", "OnCalendar expression must not contain control characters or newlines")
		}
		if hasTrailingBackslash(raw) {
			return nil, validationError("spec.schedule", "trailing_backslash", "OnCalendar expression must not end with a line-continuation backslash")
		}
		trimmed := strings.TrimSpace(raw)
		if trimmed == "" {
			return nil, validationError("spec.schedule", "required", "OnCalendar expression must not be empty")
		}
		if hasTrailingBackslash(trimmed) {
			return nil, validationError("spec.schedule", "trailing_backslash", "OnCalendar expression must not end with a line-continuation backslash")
		}
		out = append(out, trimmed)
	}
	return out, nil
}

func validateTimerExecAndScript(rawExecStart, rawScriptContent, workloadDir string) (execStart, normalizedScript string, hasScript bool, err error) {
	if rawScriptContent != "" {
		if strings.ContainsRune(rawScriptContent, '\x00') {
			return "", "", false, validationError("script_content", "invalid_characters", "script_content must not contain NUL bytes")
		}
		normalizedScript = strings.ReplaceAll(rawScriptContent, "\r\n", "\n")
		if strings.TrimSpace(normalizedScript) == "" {
			return "", "", false, validationError("script_content", "required", "script_content must not be whitespace-only")
		}
		hasScript = true
	}

	if rawExecStart != "" {
		execStart, err = validateSystemdExecStart(rawExecStart)
		if err != nil {
			return "", "", false, err
		}
		return execStart, normalizedScript, hasScript, nil
	}

	if !hasScript {
		return "", "", false, validationError("exec_start", "required", "either exec_start or script_content must be provided")
	}

	runPath := path.Join(workloadDir, "run.sh")
	quotedRunPath := quoteSystemdExecArg(runPath)
	if strings.HasPrefix(normalizedScript, "#!") {
		return quotedRunPath, normalizedScript, true, nil
	}
	return "/bin/sh " + quotedRunPath, normalizedScript, true, nil
}

type timerServiceRenderConfig struct {
	Description string
	WorkingDir  string
	RunUser     string
	EnvFilePath string
	ExecStart   string
}

func renderTimerServiceUnit(cfg timerServiceRenderConfig) (string, error) {
	lines := make([]string, 0, 10)
	lines = append(lines,
		"[Unit]",
		"Description="+cfg.Description,
		"After=network-online.target",
		"",
		"[Service]",
		"Type=oneshot",
		"WorkingDirectory="+cfg.WorkingDir,
	)
	if cfg.RunUser != "" {
		lines = append(lines, "User="+cfg.RunUser)
	}
	lines = append(lines,
		"EnvironmentFile="+cfg.EnvFilePath,
		"ExecStart="+cfg.ExecStart,
	)
	if err := checkRenderedUnitLines(lines); err != nil {
		return "", err
	}
	return strings.Join(lines, "\n") + "\n", nil
}

type timerUnitRenderConfig struct {
	Description string
	OnCalendars []string
	Persistent  bool
	ServiceUnit string
}

func renderTimerUnit(cfg timerUnitRenderConfig) (string, error) {
	if len(cfg.OnCalendars) == 0 {
		return "", validationError("spec.schedule", "required", "at least one OnCalendar expression is required")
	}
	persistentVal := "false"
	if cfg.Persistent {
		persistentVal = "true"
	}

	lines := make([]string, 0, 8+len(cfg.OnCalendars))
	lines = append(lines,
		"[Unit]",
		"Description="+cfg.Description,
		"",
		"[Timer]",
	)
	for _, expr := range cfg.OnCalendars {
		lines = append(lines, "OnCalendar="+expr)
	}
	lines = append(lines,
		"Persistent="+persistentVal,
		"Unit="+cfg.ServiceUnit,
		"",
		"[Install]",
		"WantedBy=timers.target",
	)
	if err := checkRenderedUnitLines(lines); err != nil {
		return "", err
	}
	return strings.Join(lines, "\n") + "\n", nil
}

func checkRenderedUnitLines(lines []string) error {
	for _, line := range lines {
		if strings.ContainsAny(line, "\x00\r\n") {
			return validationError("unit", "invalid_characters", "rendered systemd unit line contains disallowed control characters")
		}
		if hasTrailingBackslash(line) {
			return validationError("unit", "trailing_backslash", "rendered systemd unit line must not end with a line-continuation backslash")
		}
	}
	return nil
}

func assertTimerUnitsAndDirForDelete(tns TimerNamespace) error {
	checked, err := ValidateTimerNamespace(tns.ManagedRoot, tns.Slug, tns.UnitName, tns.TimerUnitName, tns.WorkloadDir)
	if err != nil {
		return err
	}
	if err := assertWorkloadDirForDelete(checked.Namespace); err != nil {
		return err
	}
	if !strings.HasPrefix(checked.UnitName, ManagedUnitPrefix) ||
		!strings.HasSuffix(checked.UnitName, ManagedServiceExt) ||
		checked.UnitPath != ManagedUnitPath(checked.Slug) {
		return validationError("unit_name", "unmanaged_unit", "refusing to delete non-managed systemd service unit")
	}
	if !strings.HasPrefix(checked.TimerUnitName, ManagedUnitPrefix) ||
		!strings.HasSuffix(checked.TimerUnitName, ManagedTimerExt) ||
		checked.TimerUnitPath != ManagedTimerUnitPath(checked.Slug) {
		return validationError("timer_unit_name", "unmanaged_unit", "refusing to delete non-managed systemd timer unit")
	}
	return nil
}
