package driver

import (
	"bytes"
	"context"
	"encoding/json"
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

// DeployComposeRequest contains inputs for deploying a docker_compose workload.
type DeployComposeRequest struct {
	WorkloadRef
	BeforeMutation func() error
	TaskID         string
	DesiredState   string
	ComposeYAML    string
	PullBeforeUp   bool
	Env            map[string]string
	Output         io.Writer
}

// RemoveComposeRequest contains inputs for removing a docker_compose workload.
type RemoveComposeRequest struct {
	ControlRequest
	PurgeVolumes bool
}

// DockerComposeDriver manages remote Docker Compose v2 workloads under the
// StackPier-managed namespace (<managed_root>/workloads/<slug>, -p stackpier-<slug>).
type DockerComposeDriver struct {
	exec           remote.Executor
	streamExec     remote.StreamExecutor
	uploader       remote.Uploader
	cleanupTimeout time.Duration
	randHex        func(nBytes int) (string, error)
}

// NewDockerComposeDriver constructs a DockerComposeDriver backed by exec and optional uploader.
// If exec also implements remote.StreamExecutor, streaming execution is preferred for
// action commands; if uploader is nil and exec implements remote.Uploader, it is reused.
func NewDockerComposeDriver(exec remote.Executor, uploader remote.Uploader) *DockerComposeDriver {
	d := &DockerComposeDriver{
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

// Deploy validates the compose namespace and inputs, probes Docker Compose v2 availability
// and privileges in a single round trip, checks managed path safety, atomically installs
// compose.yaml (0644) and .env (0600) through a private staging directory (always cleaned
// up), runs optional pull and desired_state activation, and verifies observed state via
// `ps -a --format json`.
func (d *DockerComposeDriver) Deploy(ctx context.Context, req DeployComposeRequest) (DeployResult, error) {
	ns, err := ValidateComposeNamespace(req.ManagedRoot, req.Slug, req.ProjectName, req.WorkloadDir)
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
	if err := validateComposeYAML(req.ComposeYAML); err != nil {
		return DeployResult{}, err
	}
	envContent, err := RenderComposeEnvFile(req.Env)
	if err != nil {
		return DeployResult{}, err
	}
	if err := d.requireExecAndUploader(); err != nil {
		return DeployResult{}, err
	}

	writeOutputLine(req.Output, "[deploy] checking remote docker compose and privileges")
	priv, err := d.probeDocker(ctx, req.Target)
	if err != nil {
		return DeployResult{}, err
	}

	priv, _, err = d.checkComposePaths(ctx, req.Target, priv, ns, true, true, false)
	if err != nil {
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

	mkdirCmd := managedMkdir(priv.fileSudo, ns.WorkloadDir)
	if err := d.runAction(ctx, req.Target, mkdirCmd, "create workload directory", req.Output); err != nil {
		return DeployResult{}, err
	}

	writeOutputLine(req.Output, "[deploy] installing compose.yaml (0644)")
	stageCompose := path.Join(stageDir, "compose.yaml")
	if err := d.uploadFile(ctx, req.Target, stageCompose, strings.NewReader(req.ComposeYAML)); err != nil {
		return DeployResult{}, err
	}
	if err := d.installFromStage(ctx, req.Target, priv.fileSudo, "", stageCompose, ns.ComposePath, "0644", "install compose.yaml", req.Output); err != nil {
		return DeployResult{}, err
	}

	writeOutputLine(req.Output, "[deploy] installing .env (0600)")
	stageEnv := path.Join(stageDir, "env")
	if err := d.uploadFile(ctx, req.Target, stageEnv, strings.NewReader(envContent)); err != nil {
		return DeployResult{}, err
	}
	envOwner := ""
	if priv.fileSudo && !priv.dockerSudo && !priv.isRoot && priv.uid >= 0 {
		// Keep .env readable by the non-root docker compose process while preserving 0600.
		envOwner = strconv.Itoa(priv.uid)
	}
	if err := d.installFromStage(ctx, req.Target, priv.fileSudo, envOwner, stageEnv, ns.EnvPath, "0600", "install .env", req.Output); err != nil {
		return DeployResult{}, err
	}

	if req.PullBeforeUp {
		writeOutputLine(req.Output, fmt.Sprintf("[deploy] pulling images for %s", ns.ProjectName))
		pullCmd := composeFileCmd(priv.dockerSudo, ns, "pull")
		if err := d.runComposeAction(ctx, req.Target, pullCmd, "docker compose pull", req.Output); err != nil {
			return DeployResult{}, err
		}
	}

	writeOutputLine(req.Output, fmt.Sprintf("[deploy] applying desired state (%s)", desiredState))
	if desiredState == DesiredStateRunning {
		upCmd := composeFileCmd(priv.dockerSudo, ns, "up -d --remove-orphans")
		if err := d.runComposeAction(ctx, req.Target, upCmd, "docker compose up", req.Output); err != nil {
			return DeployResult{}, err
		}
	} else {
		createCmd := composeFileCmd(priv.dockerSudo, ns, "up --no-start --remove-orphans")
		if err := d.runComposeAction(ctx, req.Target, createCmd, "docker compose up --no-start", req.Output); err != nil {
			return DeployResult{}, err
		}
		stopCmd := composeFileCmd(priv.dockerSudo, ns, "stop")
		if err := d.runComposeAction(ctx, req.Target, stopCmd, "docker compose stop", req.Output); err != nil {
			return DeployResult{}, err
		}
	}

	observed, err := d.queryComposeState(ctx, req.Target, priv.dockerSudo, ns.ProjectName)
	if err != nil {
		return DeployResult{}, err
	}
	if observed != desiredState {
		return DeployResult{}, apperr.New(
			http.StatusInternalServerError,
			apperr.CodeInternalError,
			fmt.Sprintf("deployment observed %s, expected %s", observed, desiredState),
			nil,
		)
	}

	return DeployResult{
		ObservedState: observed,
		Namespace: Namespace{
			ManagedRoot: ns.ManagedRoot,
			Slug:        ns.Slug,
			WorkloadDir: ns.WorkloadDir,
		},
	}, nil
}

// Start starts the managed Docker Compose project and returns its observed state.
func (d *DockerComposeDriver) Start(ctx context.Context, req ControlRequest) (string, error) {
	return d.control(ctx, req, "start", "docker compose start")
}

// Stop stops the managed Docker Compose project and returns its observed state.
func (d *DockerComposeDriver) Stop(ctx context.Context, req ControlRequest) (string, error) {
	return d.control(ctx, req, "stop", "docker compose stop")
}

// Restart restarts the managed Docker Compose project and returns its observed state.
func (d *DockerComposeDriver) Restart(ctx context.Context, req ControlRequest) (string, error) {
	return d.control(ctx, req, "restart", "docker compose restart")
}

func (d *DockerComposeDriver) control(ctx context.Context, req ControlRequest, subcmd, stepName string) (string, error) {
	ns, err := ValidateComposeNamespace(req.ManagedRoot, req.Slug, req.ProjectName, req.WorkloadDir)
	if err != nil {
		return "", err
	}
	if err := d.requireExec(); err != nil {
		return "", err
	}

	priv, err := d.probeDocker(ctx, req.Target)
	if err != nil {
		return "", err
	}
	priv, _, err = d.checkComposePaths(ctx, req.Target, priv, ns, false, false, false)
	if err != nil {
		return "", err
	}

	cmd := composeFileCmd(priv.dockerSudo, ns, subcmd)
	if err := d.runComposeAction(ctx, req.Target, cmd, stepName, req.Output); err != nil {
		return "", err
	}
	return d.queryComposeState(ctx, req.Target, priv.dockerSudo, ns.ProjectName)
}

// SyncStatus directly queries `docker compose -p stackpier-<slug> ps -a --format json`
// without requiring compose.yaml to exist on disk.
func (d *DockerComposeDriver) SyncStatus(ctx context.Context, req SyncStatusRequest) (string, error) {
	ns, err := ValidateComposeNamespace(req.ManagedRoot, req.Slug, req.ProjectName, req.WorkloadDir)
	if err != nil {
		return "", err
	}
	if err := d.requireExec(); err != nil {
		return "", err
	}

	priv, err := d.probeDocker(ctx, req.Target)
	if err != nil {
		return "", err
	}
	return d.queryComposeState(ctx, req.Target, priv.dockerSudo, ns.ProjectName)
}

// ReadLogs fetches recent `docker compose -p stackpier-<slug> logs --tail <lines> --no-color`
// output with bounded tail truncation (DefaultLogMaxBytes = 512 KiB by default).
func (d *DockerComposeDriver) ReadLogs(ctx context.Context, req ReadLogsRequest) (string, error) {
	ns, err := ValidateComposeNamespace(req.ManagedRoot, req.Slug, req.ProjectName, req.WorkloadDir)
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

	priv, err := d.probeDocker(ctx, req.Target)
	if err != nil {
		return "", err
	}

	cmd := composeProjectCmd(priv.dockerSudo, ns.ProjectName, fmt.Sprintf("logs --tail %d --no-color", lines))
	if d.streamExec != nil {
		tail, exitCode, err := d.streamExec.ExecStream(ctx, req.Target, cmd, nil, maxBytes)
		if err != nil {
			return "", mapRemoteError(err)
		}
		if exitCode != 0 {
			return "", classifyComposeError("docker compose logs", exitCode, tail)
		}
		return truncateTailBytes(tail, maxBytes), nil
	}

	res, err := d.exec.Exec(ctx, req.Target, cmd)
	if err != nil {
		return "", mapRemoteError(err)
	}
	if res.ExitCode != 0 {
		return "", classifyComposeError("docker compose logs", res.ExitCode, res.Stdout+"\n"+res.Stderr)
	}
	return truncateTailBytes(res.Stdout, maxBytes), nil
}

// Remove tears down the managed Docker Compose project (without -v unless PurgeVolumes is true)
// and deletes <workload_dir>. If compose.yaml is missing, cleanup still runs via `-p stackpier-<slug> down [-v]`.
func (d *DockerComposeDriver) Remove(ctx context.Context, req RemoveComposeRequest) error {
	ns, err := ValidateComposeNamespace(req.ManagedRoot, req.Slug, req.ProjectName, req.WorkloadDir)
	if err != nil {
		return err
	}
	if err := d.requireExec(); err != nil {
		return err
	}
	if err := assertComposeDirForDelete(ns); err != nil {
		return err
	}

	priv, err := d.probeDocker(ctx, req.Target)
	if err != nil {
		return err
	}
	priv, pathInfo, err := d.checkComposePaths(ctx, req.Target, priv, ns, false, true, true)
	if err != nil {
		return err
	}

	downSubcmd := "down"
	if req.PurgeVolumes {
		downSubcmd = "down -v"
	}

	var downCmd string
	if pathInfo.composeFileExists {
		if pathInfo.envFileExists {
			downCmd = composeFileCmd(priv.dockerSudo, ns, downSubcmd)
		} else {
			downCmd = cLocaleCmd(fmt.Sprintf(
				"%sdocker compose -p %s -f %s %s",
				sudoPrefix(priv.dockerSudo),
				ShellQuote(ns.ProjectName),
				ShellQuote(ns.ComposePath),
				downSubcmd,
			))
		}
	} else {
		downCmd = composeProjectCmd(priv.dockerSudo, ns.ProjectName, downSubcmd)
	}

	writeOutputLine(req.Output, fmt.Sprintf("[remove] tearing down compose project %s", ns.ProjectName))
	downOut, downCode, err := d.execStreaming(ctx, req.Target, downCmd, req.Output)
	if err != nil {
		return mapRemoteError(err)
	}
	if downCode != 0 {
		if isDockerPermissionDeniedOutput(downOut) {
			return permissionDeniedError("docker_or_passwordless_sudo", "remote permission denied during docker compose down")
		}
		if isDockerUnavailableOutput(downOut) {
			return dockerUnavailableError("docker_unavailable", "docker compose v2 or docker daemon is unavailable on target server")
		}
		if !pathInfo.composeFileExists && isComposeProjectAbsentOutput(downOut) {
			writeOutputLine(req.Output, fmt.Sprintf("[remove] compose project %s already absent, continuing cleanup", ns.ProjectName))
		} else {
			return commandFailedError("docker compose down", downCode, downOut)
		}
	}

	writeOutputLine(req.Output, fmt.Sprintf("[remove] removing workload directory %s", ns.WorkloadDir))
	rmDirCmd := cLocaleCmd(sudoPrefix(priv.fileSudo) + fmt.Sprintf("rm -rf -- %s", ShellQuote(ns.WorkloadDir)))
	if err := d.runAction(ctx, req.Target, rmDirCmd, "remove workload directory", req.Output); err != nil {
		return err
	}
	return nil
}

type composePSContainer struct {
	ID       string `json:"ID"`
	Name     string `json:"Name"`
	Service  string `json:"Service"`
	State    string `json:"State"`
	Status   string `json:"Status"`
	ExitCode int    `json:"ExitCode"`
}

// ParseComposePSJSON parses `docker compose ps -a --format json` output in either
// JSON array format (Compose v2.0-v2.20) or NDJSON format (Compose v2.21+) and maps
// container states to StackPier observed_state (running, stopped, or failed).
func ParseComposePSJSON(output string) (string, error) {
	trimmed := strings.TrimSpace(output)
	if trimmed == "" {
		return ObservedStateStopped, nil
	}

	var containers []composePSContainer
	switch trimmed[0] {
	case '[':
		dec := json.NewDecoder(strings.NewReader(trimmed))
		var rawItems []json.RawMessage
		if err := dec.Decode(&rawItems); err != nil {
			return "", fmt.Errorf("invalid docker compose ps json array: %w", err)
		}
		var extra any
		if err := dec.Decode(&extra); err != io.EOF {
			return "", errors.New("unexpected trailing data after docker compose ps json array")
		}
		containers = make([]composePSContainer, 0, len(rawItems))
		for i, raw := range rawItems {
			itemTrimmed := bytes.TrimSpace(raw)
			if len(itemTrimmed) == 0 || itemTrimmed[0] != '{' {
				return "", fmt.Errorf("docker compose ps json element %d is not an object", i)
			}
			var c composePSContainer
			if err := json.Unmarshal(itemTrimmed, &c); err != nil {
				return "", fmt.Errorf("invalid docker compose ps json element %d: %w", i, err)
			}
			containers = append(containers, c)
		}
	case '{':
		dec := json.NewDecoder(strings.NewReader(trimmed))
		for {
			var raw json.RawMessage
			err := dec.Decode(&raw)
			if errors.Is(err, io.EOF) {
				break
			}
			if err != nil {
				return "", fmt.Errorf("invalid docker compose ps ndjson: %w", err)
			}
			itemTrimmed := bytes.TrimSpace(raw)
			if len(itemTrimmed) == 0 || itemTrimmed[0] != '{' {
				return "", errors.New("docker compose ps ndjson entry is not an object")
			}
			var c composePSContainer
			if err := json.Unmarshal(itemTrimmed, &c); err != nil {
				return "", fmt.Errorf("invalid docker compose ps ndjson object: %w", err)
			}
			containers = append(containers, c)
		}
	default:
		return "", errors.New("invalid docker compose ps json output: expected array or object stream")
	}

	if len(containers) == 0 {
		return ObservedStateStopped, nil
	}

	var runningCount, stoppedCount, failedCount int
	for _, c := range containers {
		state := strings.ToLower(strings.TrimSpace(c.State))
		switch state {
		case "running":
			runningCount++
		case "exited":
			if c.ExitCode == 0 {
				stoppedCount++
			} else {
				failedCount++
			}
		case "stopped", "created":
			stoppedCount++
		default:
			failedCount++
		}
	}

	if failedCount > 0 {
		return ObservedStateFailed, nil
	}
	if runningCount == len(containers) {
		return ObservedStateRunning, nil
	}
	if stoppedCount == len(containers) {
		return ObservedStateStopped, nil
	}
	// Mixed running and stopped/exited(0)/created containers indicate degraded/failed state.
	return ObservedStateFailed, nil
}

type dockerPrivilege struct {
	uid          int
	isRoot       bool
	hasSudo      bool
	dockerSudo   bool
	fileSudo     bool
	sudoDockerOK bool
}

type composePathInfo struct {
	composeFileExists bool
	envFileExists     bool
}

func (d *DockerComposeDriver) probeDocker(ctx context.Context, target remote.Target) (dockerPrivilege, error) {
	const probeNoSudo = `LC_ALL=C sh -c '
UID_VAL=$(id -u 2>/dev/null || echo -1)
printf "UID=%s\n" "$UID_VAL"
if [ "$UID_VAL" = "0" ]; then
  printf "CAP_SUDO=true\n"
else
  printf "CAP_SUDO=false\n"
fi
if command -v docker >/dev/null 2>&1; then
  printf "DOCKER_BIN=true\n"
else
  printf "DOCKER_BIN=false\n"
fi
COMP_ERR=$({ docker compose version; } 2>&1 >/dev/null)
if [ $? -eq 0 ]; then
  printf "DIRECT_COMPOSE=true\n"
else
  printf "DIRECT_COMPOSE=false\n"
  printf "DIRECT_COMPOSE_ERR=%s\n" "$(printf "%s" "$COMP_ERR" | tr "\r\n" "  ")"
fi
INFO_ERR=$({ docker info; } 2>&1 >/dev/null)
if [ $? -eq 0 ]; then
  printf "DIRECT_INFO=ok\n"
else
  printf "DIRECT_INFO=fail\n"
  printf "DIRECT_INFO_ERR=%s\n" "$(printf "%s" "$INFO_ERR" | tr "\r\n" "  ")"
fi
'`
	const probeWithSudo = `LC_ALL=C sh -c '
UID_VAL=$(id -u 2>/dev/null || echo -1)
printf "UID=%s\n" "$UID_VAL"
if command -v docker >/dev/null 2>&1; then
  printf "DOCKER_BIN=true\n"
else
  printf "DOCKER_BIN=false\n"
fi
COMP_ERR=$({ docker compose version; } 2>&1 >/dev/null)
if [ $? -eq 0 ]; then
  printf "DIRECT_COMPOSE=true\n"
else
  printf "DIRECT_COMPOSE=false\n"
  printf "DIRECT_COMPOSE_ERR=%s\n" "$(printf "%s" "$COMP_ERR" | tr "\r\n" "  ")"
fi
INFO_ERR=$({ docker info; } 2>&1 >/dev/null)
if [ $? -eq 0 ]; then
  printf "DIRECT_INFO=ok\n"
else
  printf "DIRECT_INFO=fail\n"
  printf "DIRECT_INFO_ERR=%s\n" "$(printf "%s" "$INFO_ERR" | tr "\r\n" "  ")"
fi
if [ "$UID_VAL" = "0" ]; then
  printf "CAP_SUDO=true\n"
elif sudo -n true >/dev/null 2>&1; then
  printf "CAP_SUDO=true\n"
  SCOMP_ERR=$({ sudo -n docker compose version; } 2>&1 >/dev/null)
  if [ $? -eq 0 ]; then
    printf "SUDO_COMPOSE=true\n"
  else
    printf "SUDO_COMPOSE=false\n"
    printf "SUDO_COMPOSE_ERR=%s\n" "$(printf "%s" "$SCOMP_ERR" | tr "\r\n" "  ")"
  fi
  SINFO_ERR=$({ sudo -n docker info; } 2>&1 >/dev/null)
  if [ $? -eq 0 ]; then
    printf "SUDO_INFO=ok\n"
  else
    printf "SUDO_INFO=fail\n"
    printf "SUDO_INFO_ERR=%s\n" "$(printf "%s" "$SINFO_ERR" | tr "\r\n" "  ")"
  fi
else
  printf "CAP_SUDO=false\n"
fi
'`
	probeCmd := probeNoSudo
	if target.UseSudo {
		probeCmd = probeWithSudo
	}
	res, err := d.exec.Exec(ctx, target, probeCmd)
	if err != nil {
		return dockerPrivilege{}, mapRemoteError(err)
	}
	if res.ExitCode != 0 {
		combined := res.Stdout + "\n" + res.Stderr
		if isHostPermissionDeniedOutput(combined) {
			return dockerPrivilege{}, permissionDeniedError("docker_or_passwordless_sudo", "remote permission denied while probing docker compose")
		}
		return dockerPrivilege{}, commandFailedError("docker preflight check", res.ExitCode, combined)
	}

	var (
		uid              = -1
		hasSudo          bool
		dockerBin        bool
		hasDockerBinKey  bool
		directCompose    bool
		directComposeErr string
		directInfoOK     bool
		directInfoErr    string
		sudoCompose      bool
		sudoComposeErr   string
		sudoInfoOK       bool
		sudoInfoErr      string
	)
	for _, raw := range strings.Split(res.Stdout, "\n") {
		line := strings.TrimSpace(strings.TrimSuffix(raw, "\r"))
		k, v, ok := strings.Cut(line, "=")
		if !ok {
			continue
		}
		switch k {
		case "UID":
			if parsed, parseErr := strconv.Atoi(v); parseErr == nil {
				uid = parsed
			}
		case "CAP_SUDO":
			hasSudo = v == "true"
		case "DOCKER_BIN":
			hasDockerBinKey = true
			dockerBin = v == "true"
		case "DIRECT_COMPOSE":
			directCompose = v == "true"
		case "DIRECT_COMPOSE_ERR":
			directComposeErr = v
		case "DIRECT_INFO":
			directInfoOK = v == "ok"
		case "DIRECT_INFO_ERR":
			directInfoErr = v
		case "SUDO_COMPOSE":
			sudoCompose = v == "true"
		case "SUDO_COMPOSE_ERR":
			sudoComposeErr = v
		case "SUDO_INFO":
			sudoInfoOK = v == "ok"
		case "SUDO_INFO_ERR":
			sudoInfoErr = v
		}
	}

	isRoot := uid == 0
	if isRoot {
		if !directCompose {
			return dockerPrivilege{}, dockerUnavailableError("docker_compose_missing", "docker compose v2 is not installed on target server")
		}
		if !directInfoOK {
			return dockerPrivilege{}, dockerUnavailableError("docker_daemon_unavailable", "docker daemon is not running or unreachable on target server")
		}
		return dockerPrivilege{
			uid:          0,
			isRoot:       true,
			hasSudo:      true,
			dockerSudo:   false,
			fileSudo:     false,
			sudoDockerOK: true,
		}, nil
	}

	// Non-root user with direct Docker Compose v2 and daemon access: do NOT prefix sudo -n.
	if directCompose && directInfoOK {
		return dockerPrivilege{
			uid:          uid,
			isRoot:       false,
			hasSudo:      hasSudo,
			dockerSudo:   false,
			fileSudo:     false,
			sudoDockerOK: sudoCompose && sudoInfoOK,
		}, nil
	}

	// Non-root user cannot access Docker directly; evaluate sudo fallback if enabled.
	if target.UseSudo && hasSudo {
		if sudoCompose && sudoInfoOK {
			return dockerPrivilege{
				uid:          uid,
				isRoot:       false,
				hasSudo:      true,
				dockerSudo:   true,
				fileSudo:     true,
				sudoDockerOK: true,
			}, nil
		}
		if !sudoCompose {
			if isDockerPermissionDeniedOutput(sudoComposeErr) {
				return dockerPrivilege{}, permissionDeniedError("docker_or_passwordless_sudo", "passwordless sudo is not permitted to run docker compose")
			}
			return dockerPrivilege{}, dockerUnavailableError("docker_compose_missing", "docker compose v2 is not installed on target server")
		}
		if isDockerPermissionDeniedOutput(sudoInfoErr) {
			return dockerPrivilege{}, permissionDeniedError("docker_or_passwordless_sudo", "passwordless sudo is not permitted to access docker daemon")
		}
		return dockerPrivilege{}, dockerUnavailableError("docker_daemon_unavailable", "docker daemon is not running or unreachable on target server")
	}

	// Direct access failed and either use_sudo is false or passwordless sudo is unavailable.
	if !directCompose {
		if isDockerPermissionDeniedOutput(directComposeErr) {
			return dockerPrivilege{}, permissionDeniedError("docker_or_passwordless_sudo", "remote permission denied while checking docker compose")
		}
		if hasDockerBinKey && !dockerBin {
			return dockerPrivilege{}, dockerUnavailableError("docker_not_installed", "docker is not installed on target server")
		}
		return dockerPrivilege{}, dockerUnavailableError("docker_compose_missing", "docker compose v2 is not installed on target server")
	}

	// docker compose v2 binary exists, but `docker info` failed.
	if isDockerPermissionDeniedOutput(directInfoErr) {
		return dockerPrivilege{}, permissionDeniedError("docker_or_passwordless_sudo", "target server requires docker socket permission or passwordless sudo")
	}
	if isDockerDaemonUnavailableOutput(directInfoErr) {
		return dockerPrivilege{}, dockerUnavailableError("docker_daemon_unavailable", "docker daemon is not running or unreachable on target server")
	}
	if target.UseSudo && !hasSudo {
		return dockerPrivilege{}, permissionDeniedError("docker_or_passwordless_sudo", "target server requires docker socket permission or passwordless sudo")
	}
	return dockerPrivilege{}, dockerUnavailableError("docker_daemon_unavailable", "docker daemon is not running or unreachable on target server")
}

func (d *DockerComposeDriver) checkComposePaths(
	ctx context.Context,
	target remote.Target,
	priv dockerPrivilege,
	ns ComposeNamespace,
	checkTmp bool,
	needWrite bool,
	forRemove bool,
) (dockerPrivilege, composePathInfo, error) {
	if priv.isRoot || priv.fileSudo || priv.dockerSudo {
		info, err := d.checkComposePathsStrict(ctx, target, priv.fileSudo || priv.dockerSudo, ns, checkTmp)
		return priv, info, err
	}

	var script strings.Builder
	script.WriteString(composeUserPathChecks)
	script.WriteString("check_dir " + ShellQuote(ns.WorkloadDir) + "\n")
	if checkTmp {
		script.WriteString(`[ ! -L /tmp ] && [ -d /tmp ] && [ "$(stat -c %u -- /tmp)" = 0 ] && [ -k /tmp ] || exit 1` + "\n")
	}
	script.WriteString("check_file " + ShellQuote(ns.ComposePath) + "\n")
	script.WriteString("check_file " + ShellQuote(ns.EnvPath) + "\n")

	if needWrite {
		if forRemove {
			workloadsParent := path.Dir(ns.WorkloadDir)
			script.WriteString("if [ -e " + ShellQuote(ns.WorkloadDir) + " ]; then\n")
			script.WriteString(" if [ ! -w " + ShellQuote(workloadsParent) + " ] || [ ! -w " + ShellQuote(ns.WorkloadDir) + " ]; then\n")
			script.WriteString("  printf 'NEEDS_FILE_SUDO=true\\n'\n")
			script.WriteString(" fi\n")
			script.WriteString("fi\n")
		} else {
			script.WriteString("d=" + ShellQuote(ns.WorkloadDir) + "\n")
			script.WriteString("while [ ! -e \"$d\" ] && [ \"$d\" != / ]; do\n")
			script.WriteString(" d=${d%/*}\n")
			script.WriteString(" d=${d:-/}\n")
			script.WriteString("done\n")
			script.WriteString("if [ ! -w \"$d\" ]; then\n")
			script.WriteString(" printf 'NEEDS_FILE_SUDO=true\\n'\n")
			script.WriteString("fi\n")
		}
	}
	if !needWrite || forRemove {
		script.WriteString("if [ -f " + ShellQuote(ns.ComposePath) + " ] && [ -e " + ShellQuote(ns.EnvPath) + " ] && [ ! -r " + ShellQuote(ns.EnvPath) + " ]; then\n")
		script.WriteString(" printf 'ENV_READABLE=false\\n'\n")
		script.WriteString("fi\n")
	}
	script.WriteString("if [ -f " + ShellQuote(ns.ComposePath) + " ]; then printf 'COMPOSE_FILE_EXISTS=true\\n'; else printf 'COMPOSE_FILE_EXISTS=false\\n'; fi\n")
	script.WriteString("if [ -f " + ShellQuote(ns.EnvPath) + " ]; then printf 'ENV_FILE_EXISTS=true\\n'; else printf 'ENV_FILE_EXISTS=false\\n'; fi\n")

	cmd := cLocaleCompoundCmd("sh -c " + ShellQuote(script.String()))
	res, err := d.exec.Exec(ctx, target, cmd)
	if err != nil {
		return priv, composePathInfo{}, mapRemoteError(err)
	}
	if res.ExitCode != 0 {
		combined := res.Stderr + "\n" + res.Stdout
		if isHostPermissionDeniedOutput(combined) {
			if target.UseSudo && priv.hasSudo && priv.sudoDockerOK {
				priv.fileSudo = true
				priv.dockerSudo = true
				info, strictErr := d.checkComposePathsStrict(ctx, target, true, ns, checkTmp)
				return priv, info, strictErr
			}
			return priv, composePathInfo{}, permissionDeniedError("root_or_passwordless_sudo", "remote permission denied while checking managed compose paths")
		}
		return priv, composePathInfo{}, commandFailedError("check managed compose paths", res.ExitCode, res.Stderr)
	}

	var (
		needsFileSudo     bool
		traverseNeedsSudo bool
		envReadable       = true
		info              composePathInfo
	)
	for _, raw := range strings.Split(res.Stdout, "\n") {
		line := strings.TrimSpace(strings.TrimSuffix(raw, "\r"))
		k, v, ok := strings.Cut(line, "=")
		if !ok {
			continue
		}
		switch k {
		case "NEEDS_FILE_SUDO":
			needsFileSudo = v == "true"
		case "TRAVERSE_NEEDS_SUDO":
			traverseNeedsSudo = v == "true"
		case "ENV_READABLE":
			if v == "false" {
				envReadable = false
			}
		case "COMPOSE_FILE_EXISTS":
			info.composeFileExists = v == "true"
		case "ENV_FILE_EXISTS":
			info.envFileExists = v == "true"
		}
	}

	escalated := false
	needReadEnv := (!needWrite || forRemove) && info.composeFileExists
	if needReadEnv && !envReadable {
		if target.UseSudo && priv.hasSudo && priv.sudoDockerOK {
			priv.dockerSudo = true
			escalated = true
		} else {
			return priv, composePathInfo{}, permissionDeniedError("root_or_passwordless_sudo", "managed compose .env file is not readable by current user")
		}
	}

	if needsFileSudo {
		if !target.UseSudo || !priv.hasSudo {
			return priv, composePathInfo{}, permissionDeniedError("root_or_passwordless_sudo", "managed compose directory requires root or passwordless sudo privileges")
		}
		priv.fileSudo = true
		escalated = true
		if traverseNeedsSudo {
			if !priv.sudoDockerOK {
				return priv, composePathInfo{}, permissionDeniedError("docker_or_passwordless_sudo", "managed compose directory is not traversable without sudo docker compose access")
			}
			priv.dockerSudo = true
		}
	}

	if escalated {
		strictInfo, strictErr := d.checkComposePathsStrict(ctx, target, true, ns, checkTmp)
		return priv, strictInfo, strictErr
	}

	return priv, info, nil
}

func (d *DockerComposeDriver) checkComposePathsStrict(
	ctx context.Context,
	target remote.Target,
	sudo bool,
	ns ComposeNamespace,
	checkTmp bool,
) (composePathInfo, error) {
	var script strings.Builder
	script.WriteString(pathChecks)
	script.WriteString("check_dir " + ShellQuote(ns.WorkloadDir) + "\n")
	if checkTmp {
		script.WriteString(`[ ! -L /tmp ] && [ -d /tmp ] && [ "$(stat -c %u -- /tmp)" = 0 ] && [ -k /tmp ] || exit 1` + "\n")
	}
	script.WriteString("check_file " + ShellQuote(ns.ComposePath) + "\n")
	script.WriteString("check_file " + ShellQuote(ns.EnvPath) + "\n")
	script.WriteString("if [ -f " + ShellQuote(ns.ComposePath) + " ]; then printf 'COMPOSE_FILE_EXISTS=true\\n'; else printf 'COMPOSE_FILE_EXISTS=false\\n'; fi\n")
	script.WriteString("if [ -f " + ShellQuote(ns.EnvPath) + " ]; then printf 'ENV_FILE_EXISTS=true\\n'; else printf 'ENV_FILE_EXISTS=false\\n'; fi\n")

	cmd := cLocaleCompoundCmd(sudoPrefix(sudo) + "sh -c " + ShellQuote(script.String()))
	res, err := d.exec.Exec(ctx, target, cmd)
	if err != nil {
		return composePathInfo{}, mapRemoteError(err)
	}
	if res.ExitCode != 0 {
		combined := res.Stderr + "\n" + res.Stdout
		if isHostPermissionDeniedOutput(combined) {
			return composePathInfo{}, permissionDeniedError("root_or_passwordless_sudo", "remote permission denied while checking managed compose paths")
		}
		return composePathInfo{}, commandFailedError("check managed compose paths", res.ExitCode, res.Stderr)
	}

	var info composePathInfo
	for _, raw := range strings.Split(res.Stdout, "\n") {
		line := strings.TrimSpace(strings.TrimSuffix(raw, "\r"))
		k, v, ok := strings.Cut(line, "=")
		if !ok {
			continue
		}
		switch k {
		case "COMPOSE_FILE_EXISTS":
			info.composeFileExists = v == "true"
		case "ENV_FILE_EXISTS":
			info.envFileExists = v == "true"
		}
	}
	return info, nil
}

func (d *DockerComposeDriver) queryComposeState(ctx context.Context, target remote.Target, dockerSudo bool, projectName string) (string, error) {
	cmd := composeProjectCmd(dockerSudo, projectName, "ps -a --format json")
	res, err := d.exec.Exec(ctx, target, cmd)
	if err != nil {
		return "", mapRemoteError(err)
	}
	if res.ExitCode != 0 {
		return "", classifyComposeError("docker compose ps", res.ExitCode, res.Stdout+"\n"+res.Stderr)
	}
	state, err := ParseComposePSJSON(res.Stdout)
	if err != nil {
		return "", apperr.New(http.StatusInternalServerError, apperr.CodeInternalError, fmt.Sprintf("failed to parse docker compose ps output: %v", err), nil)
	}
	return state, nil
}

func (d *DockerComposeDriver) newStageDir(taskID string) (string, error) {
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

func (d *DockerComposeDriver) createStageDir(ctx context.Context, target remote.Target, stageDir string, output io.Writer) error {
	if !isSafeStageDir(stageDir) {
		return validationError("stage_dir", "invalid_stage_dir", "invalid staging directory path")
	}
	cmd := cLocaleCompoundCmd(fmt.Sprintf("umask 077 && mkdir -m 0700 -- %s", ShellQuote(stageDir)))
	return d.runAction(ctx, target, cmd, "create staging directory", output)
}

func (d *DockerComposeDriver) cleanupStageDir(ctx context.Context, target remote.Target, stageDir string, output io.Writer) {
	if !isSafeStageDir(stageDir) {
		return
	}
	cleanupCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), d.cleanupTimeout)
	defer cancel()

	cmd := cLocaleCmd(fmt.Sprintf("rm -rf -- %s", ShellQuote(stageDir)))
	res, err := d.exec.Exec(cleanupCtx, target, cmd)
	if err != nil || res.ExitCode != 0 {
		writeOutputLine(output, "[deploy] warning: failed to remove remote staging directory")
	}
}

func (d *DockerComposeDriver) installFromStage(
	ctx context.Context,
	target remote.Target,
	needSudo bool,
	owner string,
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
	ownerFlag := ""
	if owner != "" {
		ownerFlag = fmt.Sprintf("-o %s ", owner)
	}
	cmd := cLocaleCompoundCmd(fmt.Sprintf(
		"%stest ! -e %s && %stest ! -L %s || exit 1; %sinstall %s-m %s -T -- %s %s && %smv -Tf -- %s %s || { %srm -f -- %s; exit 1; }",
		sp, ShellQuote(destTmp), sp, ShellQuote(destTmp), sp, ownerFlag, mode, ShellQuote(stageFile), ShellQuote(destTmp),
		sp, ShellQuote(destTmp), ShellQuote(destPath),
		sp, ShellQuote(destTmp),
	))
	return d.runAction(ctx, target, cmd, stepName, output)
}

func (d *DockerComposeDriver) uploadFile(ctx context.Context, target remote.Target, remotePath string, src io.Reader) error {
	if err := d.uploader.Upload(ctx, target, remotePath, src); err != nil {
		return mapRemoteError(err)
	}
	return nil
}

func (d *DockerComposeDriver) runAction(ctx context.Context, target remote.Target, cmd, stepName string, output io.Writer) error {
	combined, exitCode, err := d.execStreaming(ctx, target, cmd, output)
	if err != nil {
		return mapRemoteError(err)
	}
	if exitCode != 0 {
		if isHostPermissionDeniedOutput(combined) {
			return permissionDeniedError("root_or_passwordless_sudo", fmt.Sprintf("remote permission denied during %s", stepName))
		}
		return commandFailedError(stepName, exitCode, combined)
	}
	return nil
}

func (d *DockerComposeDriver) runComposeAction(ctx context.Context, target remote.Target, cmd, stepName string, output io.Writer) error {
	combined, exitCode, err := d.execStreaming(ctx, target, cmd, output)
	if err != nil {
		return mapRemoteError(err)
	}
	if exitCode != 0 {
		return classifyComposeError(stepName, exitCode, combined)
	}
	return nil
}

func (d *DockerComposeDriver) execStreaming(ctx context.Context, target remote.Target, cmd string, output io.Writer) (string, int, error) {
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

func (d *DockerComposeDriver) requireExec() error {
	if d == nil || d.exec == nil {
		return apperr.New(http.StatusInternalServerError, apperr.CodeInternalError, "remote executor is not configured", nil)
	}
	return nil
}

func (d *DockerComposeDriver) requireExecAndUploader() error {
	if err := d.requireExec(); err != nil {
		return err
	}
	if d.uploader == nil {
		return apperr.New(http.StatusInternalServerError, apperr.CodeInternalError, "remote uploader is not configured", nil)
	}
	return nil
}

func composeFileCmd(dockerSudo bool, ns ComposeNamespace, subcmd string) string {
	return cLocaleCmd(fmt.Sprintf(
		"%sdocker compose -p %s -f %s --env-file %s %s",
		sudoPrefix(dockerSudo),
		ShellQuote(ns.ProjectName),
		ShellQuote(ns.ComposePath),
		ShellQuote(ns.EnvPath),
		subcmd,
	))
}

func composeProjectCmd(dockerSudo bool, projectName, subcmd string) string {
	return cLocaleCmd(fmt.Sprintf(
		"%sdocker compose -p %s %s",
		sudoPrefix(dockerSudo),
		ShellQuote(projectName),
		subcmd,
	))
}

func validateComposeYAML(raw string) error {
	if strings.ContainsRune(raw, '\x00') {
		return validationError("compose_yaml", "invalid_characters", "compose_yaml must not contain NUL bytes")
	}
	if strings.TrimSpace(raw) == "" {
		return validationError("compose_yaml", "required", "compose_yaml must not be empty")
	}
	return nil
}

func assertComposeDirForDelete(ns ComposeNamespace) error {
	checked, err := ValidateComposeNamespace(ns.ManagedRoot, ns.Slug, ns.ProjectName, ns.WorkloadDir)
	if err != nil {
		return err
	}
	if !strings.HasPrefix(checked.ProjectName, ManagedUnitPrefix) ||
		checked.ProjectName != ManagedComposeProjectName(checked.Slug) {
		return validationError("project_name", "unmanaged_project", "refusing to remove non-managed compose project")
	}
	if checked.WorkloadDir == "" ||
		checked.WorkloadDir == "/" ||
		checked.WorkloadDir != ManagedWorkloadDir(checked.ManagedRoot, checked.Slug) ||
		!strings.HasPrefix(checked.WorkloadDir, checked.ManagedRoot+"/workloads/") {
		return validationError("workload_dir", "unmanaged_dir", "refusing to delete non-managed workload directory")
	}
	return nil
}

func dockerUnavailableError(reason, message string) *apperr.AppError {
	return apperr.New(http.StatusUnprocessableEntity, apperr.CodeDockerUnavailable, message, map[string]any{
		"reason": reason,
	})
}

func classifyComposeError(stepName string, exitCode int, output string) *apperr.AppError {
	if isDockerPermissionDeniedOutput(output) {
		return permissionDeniedError("docker_or_passwordless_sudo", fmt.Sprintf("remote permission denied during %s", stepName))
	}
	if isDockerUnavailableOutput(output) {
		return dockerUnavailableError("docker_unavailable", "docker compose v2 or docker daemon is unavailable on target server")
	}
	return commandFailedError(stepName, exitCode, output)
}

func isSudoPermissionDeniedOutput(output string) bool {
	lower := strings.ToLower(output)
	for _, needle := range []string{
		"a password is required",
		"no tty present",
		"not in the sudoers file",
		"not allowed to execute",
		"may not run sudo",
		"interactive authentication required",
		"sudo: command not found",
		"sudo: not found",
	} {
		if strings.Contains(lower, needle) {
			return true
		}
	}
	return false
}

func isHostPermissionDeniedOutput(output string) bool {
	return isSudoPermissionDeniedOutput(output) || isPermissionDeniedOutput(output)
}

func isDockerPermissionDeniedOutput(output string) bool {
	if isSudoPermissionDeniedOutput(output) {
		return true
	}
	for _, rawLine := range strings.Split(output, "\n") {
		line := strings.ToLower(strings.TrimSpace(strings.TrimSuffix(rawLine, "\r")))
		if line == "" {
			continue
		}
		// Daemon/registry/container errors mean Docker CLI already reached the daemon
		// and reflect image pull or container runtime failures rather than host permissions.
		if strings.Contains(line, "error response from daemon:") ||
			strings.Contains(line, "pull access denied") ||
			strings.Contains(line, "requested access to the resource is denied") {
			continue
		}
		if strings.Contains(line, "permission denied while trying to connect to the docker daemon socket") {
			return true
		}
		if (strings.Contains(line, "docker.sock") || strings.Contains(line, "docker daemon socket")) &&
			(strings.Contains(line, "permission denied") || strings.Contains(line, "operation not permitted") || strings.Contains(line, "access denied")) {
			return true
		}
		hasPerm := strings.Contains(line, "permission denied") || strings.Contains(line, "operation not permitted")
		if !hasPerm {
			continue
		}
		if strings.Contains(line, "cannot connect to the docker daemon") ||
			strings.Contains(line, "error during connect") ||
			(strings.Contains(line, "dial unix") && strings.Contains(line, "connect: permission denied")) ||
			strings.Contains(line, "docker: permission denied") ||
			strings.Contains(line, "docker-compose: permission denied") ||
			strings.Contains(line, "cli-plugins/docker-compose") ||
			strings.Contains(line, "/.docker") ||
			strings.Contains(line, "/etc/docker/") ||
			strings.Contains(line, "compose.yaml") ||
			strings.Contains(line, "compose.yml") ||
			strings.Contains(line, "docker-compose.yml") ||
			strings.Contains(line, "docker-compose.yaml") ||
			strings.Contains(line, "/.env:") ||
			strings.Contains(line, "/.env ") ||
			strings.Contains(line, "/.env'") ||
			strings.Contains(line, "/.env\"") ||
			strings.HasSuffix(line, "/.env") {
			return true
		}
	}
	return false
}

func isDockerDaemonUnavailableOutput(output string) bool {
	lower := strings.ToLower(output)
	for _, needle := range []string{
		"cannot connect to the docker daemon",
		"is the docker daemon running",
		"docker daemon is not running",
		"connection refused",
		"no such file or directory",
		"dial unix",
	} {
		if strings.Contains(lower, needle) {
			return true
		}
	}
	return false
}

func isDockerUnavailableOutput(output string) bool {
	lower := strings.ToLower(output)
	for _, needle := range []string{
		"docker: command not found",
		"docker: not found",
		"docker: 'compose' is not a docker command",
		"'compose' is not a docker command",
		"is not a docker command",
		"unknown shorthand flag",
		"cannot connect to the docker daemon",
		"is the docker daemon running",
		"docker daemon is not running",
		"error during connect",
	} {
		if strings.Contains(lower, needle) {
			return true
		}
	}
	return false
}

func isComposeProjectAbsentOutput(output string) bool {
	lower := strings.ToLower(output)
	for _, needle := range []string{
		"no configuration file provided",
		"no resource found to remove",
		"no such project",
	} {
		if strings.Contains(lower, needle) {
			return true
		}
	}
	return false
}
