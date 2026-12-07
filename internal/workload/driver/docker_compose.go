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

	"github.com/kongshan4219/stackpier/internal/apperr"
	"github.com/kongshan4219/stackpier/internal/remote"
)

// ComposeEngine binds a workload to one host-local daemon.
type ComposeEngine struct{ Endpoint, ID string }

// DeployComposeRequest contains inputs for deploying a docker_compose workload.
type DeployComposeRequest struct {
	WorkloadRef
	BindEngine func(ComposeEngine) error
	// PrepareVolumes journals the actual model before publication or activation.
	// Its completion function acknowledges this live attempt only after success.
	PrepareVolumes func(context.Context, ComposeEngine, []ComposeVolumeUse) (func(context.Context) error, error)
	// PreviousVolumeBindings supplies the direct named mounts from this workload's
	// last successfully published revision on this Engine, never a history union.
	PreviousVolumeBindings func(context.Context, ComposeEngine, int) ([]ComposeVolumeBinding, error)
	// PublishedVolumeBindings lets the caller save the declarations with the
	// successful revision. These are not actual mount observations or ownership.
	PublishedVolumeBindings func([]ComposeVolumeBinding)
	// For updates, retain the previous controls until the task's durable
	// completion decision. First-deploy controls remain available for remove.
	OnPublication      func(finish func(context.Context, bool) error)
	DeployedRevision   int
	DataMappingsSynced bool
	BeforeMutation     func() error
	TaskID             string
	DesiredState       string
	ComposeYAML        string
	PullBeforeUp       bool
	Env                map[string]string
	Output             io.Writer
}

// RemoveComposeRequest contains inputs for removing a docker_compose workload.
type RemoveComposeRequest struct {
	ControlRequest
	PurgeVolumes bool // Legacy callers must receive an explicit rejection for true.
	// Previously observed actual volume names on this server and bound Engine.
	// Used only to protect backing paths during directory removal.
	ObservedVolumes []string
	// MappingDraft is true only when remote_touched was set by data_mappings sync on an
	// unbound draft with no deployed revision, allowing cleanup even after protected targets
	// were deleted via the mapping-targets API.
	MappingDraft bool
}

// DockerComposeDriver manages remote Docker Compose v2 workloads under the
// StackPier-managed namespace (<managed_root>/workloads/<slug>, -p stackpier-<slug>).
type DockerComposeDriver struct{ remoteDriver }

// NewDockerComposeDriver constructs a DockerComposeDriver backed by exec and optional uploader.
// If exec also implements remote.StreamExecutor, streaming execution is preferred for
// action commands; if uploader is nil and exec implements remote.Uploader, it is reused.
func NewDockerComposeDriver(exec remote.Executor, uploader remote.Uploader) *DockerComposeDriver {
	return &DockerComposeDriver{newRemoteDriver(exec, uploader)}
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
	priv, err := d.probeDocker(ctx, req.WorkloadRef)
	if err != nil {
		return DeployResult{}, err
	}

	priv, existing, err := d.checkComposePaths(ctx, req.Target, priv, ns, true, true, false)
	if err != nil {
		return DeployResult{}, err
	}

	if req.DeployedRevision > 0 && req.OnPublication != nil {
		// A tracked update needs a directory lock and content check at publish
		// and restore. Detect missing tools before changing any containers.
		cmd := cLocaleCompoundCmd(sudoPrefix(priv.fileSudo) + "sh -c 'command -v flock >/dev/null && command -v sha256sum >/dev/null'")
		if err := d.runAction(ctx, req.Target, cmd, "check compose publication tools", nil); err != nil {
			return DeployResult{}, err
		}
	}
	if req.ComposeEngine.ID == "" {
		if !req.DataMappingsSynced {
			if err := d.CheckWorkloadDirEmpty(ctx, req.Target, ns.ManagedRoot, ns.Slug, ns.WorkloadDir); err != nil {
				return DeployResult{}, err
			}
		}
		if existing.composeFileExists || existing.envFileExists {
			return DeployResult{}, dockerUnavailableError("docker_engine_unconfirmed", "cannot bind Docker Engine when Compose control files already exist")
		}
		if err := d.confirmProjectAbsent(ctx, req.Target, priv, ns.ProjectName, true); err != nil {
			return DeployResult{}, err
		}
		if req.BindEngine == nil {
			return DeployResult{}, dockerUnavailableError("docker_engine_unconfirmed", "cannot bind Docker Engine to draft")
		}
		if err := req.BindEngine(priv.engine); err != nil {
			return DeployResult{}, err
		}
		*req.ComposeEngine = priv.engine
	}
	if req.BeforeMutation != nil {
		if err := req.BeforeMutation(); err != nil {
			return DeployResult{}, err
		}
	}

	stageDir, err := d.openComposeStage(ctx, req.Target, taskID, req.Output)
	if err != nil {
		return DeployResult{}, err
	}
	defer d.cleanupComposeStage(ctx, req.Target, stageDir, req.Output)

	writeOutputLine(req.Output, "[deploy] validating candidate configuration")
	stageCompose := path.Join(stageDir, "compose.yaml")
	if err := d.uploadFile(ctx, req.Target, stageCompose, strings.NewReader(req.ComposeYAML)); err != nil {
		return DeployResult{}, err
	}
	stageEnv := path.Join(stageDir, "env")
	if err := d.uploadFile(ctx, req.Target, stageEnv, strings.NewReader(envContent)); err != nil {
		return DeployResult{}, err
	}
	candidate := ns
	candidate.ComposePath, candidate.EnvPath = stageCompose, stageEnv
	input, err := d.prepareCandidate(ctx, req.Target, priv, candidate, req.ComposeYAML)
	if err != nil {
		return DeployResult{}, err
	}
	modelPath := path.Join(stageDir, "resolved.json")
	cfg, err := d.effectiveConfig(ctx, req.Target, priv, input.ns, modelPath)
	if err != nil {
		return DeployResult{}, err
	}
	if err := cfg.requirePrebuiltImages(); err != nil {
		return DeployResult{}, err
	}
	if err := cfg.checkVolumeRoles(); err != nil {
		return DeployResult{}, err
	}
	if err := d.checkBindSources(ctx, req.Target, priv, ns, cfg, stageDir, nil); err != nil {
		return DeployResult{}, err
	}
	bindings, err := cfg.deployBindings(input.checkedResourceFile)
	if err != nil {
		return DeployResult{}, err
	}
	var prior *previousDeployment
	if req.DeployedRevision > 0 && req.PreviousVolumeBindings != nil {
		prior = &previousDeployment{loadBindings: func() ([]ComposeVolumeBinding, error) {
			return req.PreviousVolumeBindings(ctx, priv.engine, req.DeployedRevision)
		}}
		if existing.composeFileExists && existing.envFileExists {
			prior.tasks, prior.containers = req.successfulDeployTasks(), req.enrolledContainers()
		}
	}
	retire, err := d.checkDeployVolumeMounts(ctx, req.Target, priv, ns, bindings, prior)
	if err != nil {
		return DeployResult{}, err
	}
	if req.PrepareVolumes == nil {
		return DeployResult{}, apperr.New(http.StatusInternalServerError, apperr.CodeInternalError, "compose volume journal is not configured", nil)
	}
	confirmVolumes, err := req.PrepareVolumes(ctx, priv.engine, cfg.volumeUses())
	if err != nil {
		return DeployResult{}, err
	}
	if confirmVolumes == nil {
		return DeployResult{}, apperr.New(http.StatusInternalServerError, apperr.CodeInternalError, "compose volume journal did not provide a confirmation callback", nil)
	}
	if err := d.runAction(ctx, req.Target, managedMkdir(priv.fileSudo, ns.WorkloadDir), "create workload directory", req.Output); err != nil {
		return DeployResult{}, err
	}
	envOwner := ""
	if priv.fileSudo && !priv.dockerSudo && !priv.isRoot && priv.uid >= 0 {
		// Keep .env readable by the non-root docker compose process while preserving 0600.
		envOwner = strconv.Itoa(priv.uid)
	}
	publish := func() error {
		return d.publishCompose(ctx, req, priv, ns, candidate, envOwner, existing.envFileExists)
	}
	// On first deploy retain the validated configuration for removal of partial resources.
	// On update keep the previous control files available throughout pull/up/ps.
	firstPublish := req.DeployedRevision == 0 && !existing.composeFileExists && !existing.envFileExists
	if firstPublish {
		if err := publish(); err != nil {
			return DeployResult{}, err
		}
	}

	if req.PullBeforeUp {
		writeOutputLine(req.Output, fmt.Sprintf("[deploy] pulling images for %s", ns.ProjectName))
		pullCmd := cfg.model.command(priv, ns, "pull")
		if err := d.runComposeAction(ctx, req.Target, pullCmd, "docker compose pull", req.Output); err != nil {
			return DeployResult{}, err
		}
	}

	// Pull and journal failures must not stop the old service. Retire only
	// inspected full IDs, without volume removal or loading old control files.
	if len(retire) != 0 {
		for _, id := range retire {
			for _, action := range []string{"stop", "rm"} {
				cmd := cLocaleCmd(priv.dockerEnv() + "docker container " + action + " -- " + ShellQuote(id))
				if err := d.runComposeAction(ctx, req.Target, cmd, "docker container "+action, req.Output); err != nil {
					return DeployResult{}, err
				}
			}
		}
		// Keep the old declarations as vetoes (even for a now-mountless
		// lookalike), but no IDs may be retired on this second pass.
		veto := previousDeployment{loadBindings: prior.loadBindings}
		if _, err := d.checkDeployVolumeMounts(ctx, req.Target, priv, ns, bindings, &veto); err != nil {
			return DeployResult{}, err
		}
	}

	writeOutputLine(req.Output, fmt.Sprintf("[deploy] applying desired state (%s)", desiredState))
	if desiredState == DesiredStateRunning {
		upCmd := cfg.model.command(priv, ns, "up -d --remove-orphans --no-build")
		if err := d.runComposeAction(ctx, req.Target, upCmd, "docker compose up", req.Output); err != nil {
			return DeployResult{}, err
		}
	} else {
		createCmd := cfg.model.command(priv, ns, "up --no-start --remove-orphans --no-build")
		if err := d.runComposeAction(ctx, req.Target, createCmd, "docker compose up --no-start", req.Output); err != nil {
			return DeployResult{}, err
		}
		stopCmd := cfg.model.command(priv, ns, "stop")
		if err := d.runComposeAction(ctx, req.Target, stopCmd, "docker compose stop", req.Output); err != nil {
			return DeployResult{}, err
		}
	}

	observed, err := d.queryComposeState(ctx, req.Target, priv, ns.ProjectName, cfg.expectedServices())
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

	// A receipt acknowledges the successful Engine action, not publication. On
	// updates a journal failure must leave the previous control files in place.
	if err := confirmVolumes(ctx); err != nil {
		return DeployResult{}, err
	}
	if !firstPublish {
		if err := publish(); err != nil {
			return DeployResult{}, err
		}
	}
	if req.PublishedVolumeBindings != nil {
		req.PublishedVolumeBindings(bindings.namedVolumes())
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

	priv, err := d.probeDocker(ctx, req.WorkloadRef)
	if err != nil {
		return "", err
	}
	priv, _, err = d.checkComposePaths(ctx, req.Target, priv, ns, true, false, false)
	if err != nil {
		return "", err
	}

	if req.ComposeEngine.ID == "" {
		return "", dockerUnavailableError("docker_engine_unconfirmed", "no Docker Engine bound to workload")
	}
	stage, err := d.openComposeStage(ctx, req.Target, "control", req.Output)
	if err != nil {
		return "", err
	}
	defer d.cleanupComposeStage(ctx, req.Target, stage, req.Output)
	modelPath := path.Join(stage, "resolved.json")
	cfg, err := d.effectiveConfig(ctx, req.Target, priv, ns, modelPath)
	if err != nil {
		return "", err
	}
	checkExisting := subcmd == "start" || subcmd == "restart"
	if checkExisting {
		if err := cfg.requirePrebuiltImages(); err != nil {
			return "", err
		}
	}
	if err := d.checkBindSources(ctx, req.Target, priv, ns, cfg, stage, nil); err != nil {
		return "", err
	}
	if checkExisting {
		if err := d.checkControlMounts(ctx, req.Target, priv, ns, subcmd, cfg, req.DeployedAnonymousMounts); err != nil {
			return "", err
		}
	}
	cmd := cfg.model.command(priv, ns, subcmd)
	if err := d.runComposeAction(ctx, req.Target, cmd, stepName, req.Output); err != nil {
		return "", err
	}
	return d.queryComposeState(ctx, req.Target, priv, ns.ProjectName, cfg.expectedServices())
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

	priv, err := d.probeDocker(ctx, req.WorkloadRef)
	if err != nil {
		return "", err
	}
	priv, info, err := d.checkComposePaths(ctx, req.Target, priv, ns, false, false, false)
	if err != nil {
		return "", err
	}
	if req.RequireComposeFiles && (req.ComposeEngine.ID == "" || !info.composeFileExists || !info.envFileExists) {
		return "", validationError("workload_dir", "published_model_unconfirmed", "cannot observe the restored Compose model")
	}
	if req.ComposeEngine.ID == "" {
		return ObservedStateStopped, d.confirmDraftEmpty(ctx, req.Target, priv, ns)
	}
	var expected map[string]bool
	if info.composeFileExists {
		if !info.envFileExists {
			ns.EnvPath = ""
		}
		cfg, err := d.effectiveConfig(ctx, req.Target, priv, ns, "")
		if err != nil {
			return "", err
		}
		expected = cfg.expectedServices()
	}
	return d.queryComposeState(ctx, req.Target, priv, ns.ProjectName, expected)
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

	priv, err := d.probeDocker(ctx, req.WorkloadRef)
	if err != nil {
		return "", err
	}

	if req.ComposeEngine.ID == "" {
		return "", d.confirmDraftEmpty(ctx, req.Target, priv, ns)
	}
	cmd := composeProjectCmd(priv, ns.ProjectName, fmt.Sprintf("logs --tail %d --no-color", lines))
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

// Remove tears down the project, never its volumes.
func (d *DockerComposeDriver) Remove(ctx context.Context, req RemoveComposeRequest) error {
	if req.PurgeVolumes {
		return validationError("purge_volumes", "unsupported", "uninstall preserves volumes; use the server's docker-volumes resource")
	}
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
	cleanupPlan, err := buildWorkloadCleanupPlan(ns.WorkloadDir, req.ProtectedTargets)
	if err != nil {
		return err
	}

	priv, err := d.probeDocker(ctx, req.WorkloadRef)
	if err != nil {
		return err
	}
	priv, pathInfo, err := d.checkComposePaths(ctx, req.Target, priv, ns, true, true, true)
	if err != nil {
		return err
	}

	if req.ComposeEngine.ID == "" {
		if !cleanupPlan.hasProtected() && !req.MappingDraft {
			return d.confirmDraftEmpty(ctx, req.Target, priv, ns)
		}
		if pathInfo.composeFileExists || pathInfo.envFileExists {
			return dockerUnavailableError("docker_engine_unconfirmed", "cannot remove published Compose files without a bound Engine identity")
		}
		if err := d.confirmProjectAbsent(ctx, req.Target, priv, ns.ProjectName, true); err != nil {
			return err
		}
		deleteTargets, err := d.resolveCleanupDeleteTargets(ctx, req.Target, priv.fileSudo, cleanupPlan)
		if err != nil {
			return err
		}
		if len(deleteTargets) > 0 {
			if err := d.checkGlobalDirectoryInventoryForPaths(ctx, req.Target, priv, deleteTargets, map[string]bool{}); err != nil {
				return err
			}
		}
		if err := d.checkPathsMounts(ctx, req.Target, priv.fileSudo, ns.WorkloadDir, deleteTargets); err != nil {
			return err
		}
		return d.removeWorkloadDirectory(ctx, req.Target, priv.fileSudo, cleanupPlan, deleteTargets, req.Output, false, d.runAction)
	}
	preDeleteTargets, err := d.resolveCleanupDeleteTargets(ctx, req.Target, priv.fileSudo, cleanupPlan)
	if err != nil {
		return err
	}
	if err := d.checkPathsMounts(ctx, req.Target, priv.fileSudo, ns.WorkloadDir, preDeleteTargets); err != nil {
		return err
	}
	var downCmd string
	if pathInfo.composeFileExists {
		if !pathInfo.envFileExists {
			ns.EnvPath = ""
		}
		stage, err := d.openComposeStage(ctx, req.Target, "remove", req.Output)
		if err != nil {
			return err
		}
		defer d.cleanupComposeStage(ctx, req.Target, stage, req.Output)
		modelPath := path.Join(stage, "resolved.json")
		cfg, err := d.effectiveConfig(ctx, req.Target, priv, ns, modelPath)
		if err != nil {
			return err
		}
		downCmd = cfg.model.command(priv, ns, "down --remove-orphans")
	} else {
		// Keep name-only down narrow. It can leave a one-off; the project
		// absence check below (including stopped containers) must then veto rm.
		downCmd = composeProjectCmd(priv, ns.ProjectName, "down")
	}

	attached := make(map[string]bool)
	if err := d.checkPlainDownMounts(ctx, req.Target, priv, ns.ProjectName, attached); err != nil {
		return err
	}
	// Do not discard the last mount evidence for a volume whose bind device
	// would prevent directory cleanup, even if a later retry has no YAML.
	if len(attached) != 0 && len(preDeleteTargets) > 0 {
		if err := d.checkDirectoryInventoryForPaths(ctx, req.Target, priv, preDeleteTargets, attached, ""); err != nil {
			return err
		}
	}
	for _, name := range req.ObservedVolumes {
		if _, live := attached[name]; !live {
			attached[name] = false
		}
	}
	writeOutputLine(req.Output, fmt.Sprintf("[remove] tearing down compose project %s", ns.ProjectName))
	downOut, downCode, err := d.execComposeCommand(ctx, req.Target, downCmd, "docker compose down", req.Output)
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

	postDeleteTargets, err := d.resolveCleanupDeleteTargets(ctx, req.Target, priv.fileSudo, cleanupPlan)
	if err != nil {
		return err
	}
	if err := d.checkDirectoryInventoryForPaths(ctx, req.Target, priv, postDeleteTargets, attached, ns.ProjectName); err != nil {
		return err
	}
	if err := d.checkPathsMounts(ctx, req.Target, priv.fileSudo, ns.WorkloadDir, postDeleteTargets); err != nil {
		return err
	}
	return d.removeWorkloadDirectory(ctx, req.Target, priv.fileSudo, cleanupPlan, postDeleteTargets, req.Output, false, d.runAction)
}

type composePSContainer struct {
	ID       string             `json:"ID"`
	Name     string             `json:"Name"`
	Service  string             `json:"Service"`
	State    string             `json:"State"`
	Status   string             `json:"Status"`
	ExitCode int                `json:"ExitCode"`
	OneOff   composeOneOffLabel `json:"Labels"`
}

type composeOneOffLabel string

func (v *composeOneOffLabel) UnmarshalJSON(data []byte) error {
	const key = "com.docker.compose.oneoff"
	if len(data) > 0 && data[0] == '{' {
		var labels map[string]string
		if err := json.Unmarshal(data, &labels); err != nil {
			return err
		}
		*v = composeOneOffLabel(strings.ToLower(labels[key]))
		return nil
	}
	var list string
	if err := json.Unmarshal(data, &list); err != nil {
		return err
	}
	for _, label := range strings.Split(list, ",") {
		if value, ok := strings.CutPrefix(label, key+"="); ok {
			*v = composeOneOffLabel(strings.ToLower(value))
			if *v == "true" {
				break
			}
		}
	}
	return nil
}

// ParseComposePSJSON parses `docker compose ps -a --format json` output in either
// JSON array format (Compose v2.0-v2.20) or NDJSON format (Compose v2.21+) and maps
// container states to StackPier observed_state (running, stopped, or failed).
func ParseComposePSJSON(output string) (string, error) {
	return parseComposePSJSON(output, nil, nil)
}

func parseComposePSJSON(output string, expected map[string]bool, regularContainer func(string) (bool, error)) (string, error) {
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
		if c.OneOff == "true" {
			continue
		}
		if c.OneOff != "false" && regularContainer != nil {
			regular, err := regularContainer(c.ID)
			if err != nil {
				return "", err
			}
			if !regular {
				continue
			}
		}
		state := strings.ToLower(strings.TrimSpace(c.State))
		switch state {
		case "":
			return "", errors.New("docker compose ps object lacks State")
		case "running":
			delete(expected, c.Service)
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
	if runningCount > 0 && stoppedCount == 0 && len(expected) == 0 {
		return ObservedStateRunning, nil
	}
	if runningCount == 0 {
		return ObservedStateStopped, nil
	}
	// Mixed running and stopped/exited(0)/created containers indicate degraded/failed state.
	return ObservedStateFailed, nil
}

type dockerPrivilege struct {
	engine       ComposeEngine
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

func (d *DockerComposeDriver) confirmDraftEmpty(ctx context.Context, target remote.Target, priv dockerPrivilege, ns ComposeNamespace) error {
	res, err := d.exec.Exec(ctx, target, cLocaleCmd(sudoPrefix(priv.fileSudo)+"test ! -e "+ShellQuote(ns.WorkloadDir)))
	if err != nil {
		return mapRemoteError(err)
	}
	if res.ExitCode != 0 {
		return dockerUnavailableError("docker_engine_unconfirmed", "cannot confirm workload directory is absent for an unbound draft")
	}
	return d.confirmProjectAbsent(ctx, target, priv, ns.ProjectName, true)
}

func (d *DockerComposeDriver) probeDocker(ctx context.Context, ref WorkloadRef) (dockerPrivilege, error) {
	if ref.ComposeEngine == nil || (ref.ComposeEngine.ID == "") != (ref.ComposeEngine.Endpoint == "") {
		return dockerPrivilege{}, dockerUnavailableError("docker_engine_unconfirmed", "missing workload Engine identity")
	}
	priv, err := d.resolveDocker(ctx, ref.Target)
	if err != nil {
		return dockerPrivilege{}, err
	}
	if ref.ComposeEngine.ID != "" && *ref.ComposeEngine != priv.engine {
		return dockerPrivilege{}, dockerUnavailableError("docker_engine_changed", "Docker Engine differs from the workload deployment")
	}
	return priv, nil
}

func (d *DockerComposeDriver) resolveDocker(ctx context.Context, target remote.Target) (dockerPrivilege, error) {
	// Resolve with the client's own environment. Context inspection only reads CLI
	// metadata. Never contact an Engine until we have an absolute Unix socket.
	script := `uid=$(id -u) || exit 1
printf 'UID=%s\n' "$uid"
if command -v docker >/dev/null 2>&1; then echo DOCKER_BIN=true; else echo DOCKER_BIN=false; fi
pinned=
probe_client() {
 identity=$1; shift
 endpoint=$pinned
 if [ -z "$endpoint" ]; then
  endpoint=$("$@" docker context inspect --format '{{.Endpoints.docker.Host}}') || { echo "${identity}_RESOLVE_FAILED=true"; return 0; }
 fi
 case "$endpoint" in
  *[[:cntrl:]]*) echo INVALID_ENDPOINT=true; return 1;;
  unix:///?*) ;;
  *) echo INVALID_ENDPOINT=true; return 1;;
 esac
 printf '%s_ENDPOINT=%s\n' "$identity" "$endpoint"
 set -- "$@" env -u DOCKER_CONTEXT "DOCKER_HOST=$endpoint" docker
 if err=$("$@" compose version 2>&1 >/dev/null); then
  echo "${identity}_COMPOSE=true"
 else
  printf '%s_COMPOSE_ERR=%s\n' "$identity" "$(printf '%s' "$err" | tr '\r\n' '  ')"
  return 0
 fi
 if err=$("$@" info --format '{{.ID}}' 2>&1); then
  case "$err" in ''|*[!a-zA-Z0-9:._-]*) echo "${identity}_INFO_ERR=unconfirmed Engine ID"; return 0;; esac
  printf '%s_ENGINE=%s\n' "$identity" "$err"
  echo "${identity}_INFO=ok"
  pinned=$endpoint
 else
  printf '%s_INFO_ERR=%s\n' "$identity" "$(printf '%s' "$err" | tr '\r\n' '  ')"
 fi
}
probe_client DIRECT || exit 0
if [ "$uid" = 0 ]; then echo CAP_SUDO=true
`
	if target.UseSudo {
		// If direct access worked, test sudo against that same socket for possible
		// path escalation. Otherwise resolve the sudo client's own endpoint.
		script += `elif sudo -n true >/dev/null 2>&1; then
 echo CAP_SUDO=true
 probe_client SUDO sudo -n || exit 0
`
	}
	probeCmd := cLocaleCmd("sh -c " + ShellQuote(script+"else echo CAP_SUDO=false; fi"))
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
		uid                 = -1
		hasSudo             bool
		dockerBin           bool
		hasDockerBinKey     bool
		directID, sudoID    string
		directEndpoint      string
		sudoEndpoint        string
		directResolveFailed bool
		sudoResolveFailed   bool
		directCompose       bool
		directComposeErr    string
		directInfoOK        bool
		directInfoErr       string
		sudoCompose         bool
		sudoComposeErr      string
		sudoInfoOK          bool
		sudoInfoErr         string
	)
	for _, raw := range strings.Split(res.Stdout, "\n") {
		k, v, ok := strings.Cut(strings.TrimSuffix(raw, "\r"), "=")
		if !ok {
			continue
		}
		switch k {
		case "INVALID_ENDPOINT":
			return dockerPrivilege{}, dockerUnavailableError("docker_endpoint_not_local", "Docker endpoint must be an absolute Unix socket on the target server")
		case "DIRECT_RESOLVE_FAILED":
			directResolveFailed = true
		case "SUDO_RESOLVE_FAILED":
			sudoResolveFailed = true
		case "DIRECT_ENGINE":
			directID = v
		case "SUDO_ENGINE":
			sudoID = v
		case "DIRECT_ENDPOINT":
			directEndpoint = v
		case "SUDO_ENDPOINT":
			sudoEndpoint = v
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

	// A successful probe must identify the exact socket for subsequent SSH sessions.
	validEndpoint := func(host string) bool {
		return strings.HasPrefix(host, "unix:///") && len(host) > len("unix:///") && !containsControlChar(host)
	}
	if sudoResolveFailed || directResolveFailed && dockerBin && !sudoInfoOK {
		if isHostPermissionDeniedOutput(res.Stderr) {
			return dockerPrivilege{}, permissionDeniedError("docker_or_passwordless_sudo", "remote permission denied while resolving Docker endpoint")
		}
		return dockerPrivilege{}, dockerUnavailableError("docker_endpoint_unavailable", "cannot resolve Docker endpoint on target server")
	}
	if directInfoOK && (!validEndpoint(directEndpoint) || directID == "") || sudoInfoOK && (!validEndpoint(sudoEndpoint) || sudoID == "") {
		return dockerPrivilege{}, dockerUnavailableError("docker_endpoint_unavailable", "Docker probe did not confirm a local endpoint")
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
			engine:       ComposeEngine{directEndpoint, directID},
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
			engine:       ComposeEngine{directEndpoint, directID},
			uid:          uid,
			isRoot:       false,
			hasSudo:      hasSudo,
			dockerSudo:   false,
			fileSudo:     false,
			sudoDockerOK: sudoCompose && sudoInfoOK && sudoEndpoint == directEndpoint && sudoID == directID,
		}, nil
	}

	// Non-root user cannot access Docker directly; evaluate sudo fallback if enabled.
	if target.UseSudo && hasSudo {
		if sudoCompose && sudoInfoOK {
			return dockerPrivilege{
				engine:       ComposeEngine{sudoEndpoint, sudoID},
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
		info, err := d.checkComposePathsStrict(ctx, target, priv.fileSudo || priv.dockerSudo, ns, checkTmp, priv.uid)
		return priv, info, err
	}

	var script strings.Builder
	script.WriteString(composeUserPathChecks)
	script.WriteString(composeFileTrust(ns, priv.uid))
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
				info, strictErr := d.checkComposePathsStrict(ctx, target, true, ns, checkTmp, priv.uid)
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
		}
	}
	info, pathErr := parseComposePathInfo(res.Stdout)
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
		strictInfo, strictErr := d.checkComposePathsStrict(ctx, target, true, ns, checkTmp, priv.uid)
		return priv, strictInfo, strictErr
	}

	return priv, info, pathErr
}

func composeFileTrust(ns ComposeNamespace, uid int) string {
	return fmt.Sprintf(`for file in %s %s; do
 if [ -f "$file" ]; then
  meta=$(stat -c '%%u:%%a' -- "$file")
  { [ "${meta%%%%:*}" = 0 ] || [ "${meta%%%%:*}" = %d ]; } && [ $((0${meta#*:} & 022)) -eq 0 ] || exit 1
 fi
done
`, ShellQuote(ns.ComposePath), ShellQuote(ns.EnvPath), uid)
}

func (d *DockerComposeDriver) checkComposePathsStrict(
	ctx context.Context,
	target remote.Target,
	sudo bool,
	ns ComposeNamespace,
	checkTmp bool, uid int,
) (composePathInfo, error) {
	var script strings.Builder
	script.WriteString(pathChecks)
	script.WriteString(composeFileTrust(ns, uid))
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

	return parseComposePathInfo(res.Stdout)
}

func parseComposePathInfo(stdout string) (composePathInfo, error) {
	seen := make(map[string]bool, 2)
	var info composePathInfo
	for _, raw := range strings.Split(stdout, "\n") {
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
		default:
			continue
		}
		if seen[k] || (v != "true" && v != "false") {
			return composePathInfo{}, commandFailedError("confirm managed compose paths", 1, "")
		}
		seen[k] = true
	}
	if len(seen) != 2 {
		return composePathInfo{}, commandFailedError("confirm managed compose paths", 1, "")
	}
	return info, nil
}

func (d *DockerComposeDriver) queryComposeState(ctx context.Context, target remote.Target, priv dockerPrivilege, projectName string, expected map[string]bool) (string, error) {
	cmd := composeProjectCmd(priv, projectName, "ps -a --format json")
	res, err := d.exec.Exec(ctx, target, cmd)
	if err != nil {
		return "", mapRemoteError(err)
	}
	if res.ExitCode != 0 {
		return "", classifyComposeError("docker compose ps", res.ExitCode, res.Stdout+"\n"+res.Stderr)
	}
	// Older array-format clients omit Labels. Intersect their IDs with a
	// daemon-side label query, which also excludes containers removed since ps.
	var regularIDs map[string]bool
	regular := func(id string) (bool, error) {
		if id == "" {
			return false, errors.New("docker compose ps object lacks container identity")
		}
		if regularIDs == nil {
			cmd := cLocaleCmd(priv.dockerEnv() + "docker container ls -aq --no-trunc --filter " + ShellQuote("label=com.docker.compose.project="+projectName) + " --filter label=com.docker.compose.oneoff=False")
			res, err := d.exec.Exec(ctx, target, cmd)
			if err != nil {
				return false, mapRemoteError(err)
			}
			if res.ExitCode != 0 {
				return false, classifyComposeError("identify compose service containers", res.ExitCode, res.Stderr)
			}
			regularIDs = make(map[string]bool)
			for _, full := range strings.Fields(res.Stdout) {
				regularIDs[full] = true
				if len(full) >= 12 {
					regularIDs[full[:12]] = true
				}
			}
		}
		return regularIDs[id], nil
	}
	state, err := parseComposePSJSON(res.Stdout, expected, regular)
	if err != nil {
		var remoteErr *apperr.AppError
		if errors.As(err, &remoteErr) {
			return "", remoteErr
		}
		return "", apperr.New(http.StatusInternalServerError, apperr.CodeInternalError, "failed to parse docker compose ps output", nil)
	}
	return state, nil
}

func (d *DockerComposeDriver) publishCompose(ctx context.Context, req DeployComposeRequest, priv dockerPrivilege, ns, candidate ComposeNamespace, owner string, hadEnv bool) error {
	suffix, err := d.randHex(6)
	if err != nil {
		return apperr.New(http.StatusInternalServerError, apperr.CodeInternalError, "failed to generate temp install token", nil)
	}
	token := ".stackpier.tmp." + suffix
	if req.DeployedRevision > 0 && req.OnPublication != nil {
		p := publication{d, req.Target, priv, ns.WorkloadDir, token}
		cmd := p.command(publishUpdate, candidate.ComposePath, candidate.EnvPath, owner)
		if err := d.runAction(ctx, req.Target, cmd, "publish compose configuration", req.Output); err != nil {
			// A lost SSH acknowledgement is not proof that the rename failed.
			msg := fmt.Sprintf("compose publication or restoration unconfirmed; inspect %s: %s", path.Join(p.dir, token), err)
			var app *apperr.AppError
			if errors.As(err, &app) {
				copy := *app
				copy.Message = msg
				return &UnconfirmedPublicationError{&copy}
			}
			return &UnconfirmedPublicationError{errors.New(msg)}
		}
		req.OnPublication(p.finish)
		return nil
	}
	base := ShellQuote(path.Join(ns.WorkloadDir, token))
	sp := sudoPrefix(priv.fileSudo)
	ownerFlag := ""
	if owner != "" {
		ownerFlag = fmt.Sprintf("-o %s ", owner)
	}
	// Prepare both files on the destination filesystem. A failed second rename restores
	// the prior .env via its hard link, including its ownership and mode.
	yaml, env := ShellQuote(ns.ComposePath), ShellQuote(ns.EnvPath)
	steps := []string{
		sp + "mkdir -m 0700 -- " + base + " || exit 1",
		"trap " + ShellQuote(sp+"rm -rf -- "+base) + " EXIT",
		sp + "install -m 0644 -T -- " + ShellQuote(candidate.ComposePath) + " " + base + "/compose.yaml",
		sp + "install " + ownerFlag + "-m 0600 -T -- " + ShellQuote(candidate.EnvPath) + " " + base + "/.env",
	}
	restore := sp + "rm -f -- " + env
	if hadEnv {
		steps = append(steps, sp+"ln -- "+env+" "+base+"/previous")
		restore = sp + "mv -Tf -- " + base + "/previous " + env
	}
	steps = append(steps, sp+"mv -Tf -- "+base+"/.env "+env, sp+"mv -Tf -- "+base+"/compose.yaml "+yaml+" || { "+restore+"; exit 1; }")
	return d.runAction(ctx, req.Target, cLocaleCompoundCmd("set -e\n"+strings.Join(steps, "\n")), "publish compose configuration", req.Output)
}

func (d *DockerComposeDriver) runAction(ctx context.Context, target remote.Target, cmd, stepName string, output io.Writer) error {
	writeOutputLine(output, "[compose] "+stepName)
	combined, exitCode, err := d.execComposeCommand(ctx, target, cmd, stepName, nil)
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
	combined, exitCode, err := d.execComposeCommand(ctx, target, cmd, stepName, output)
	if err != nil {
		return mapRemoteError(err)
	}
	if exitCode != 0 {
		return classifyComposeError(stepName, exitCode, combined)
	}
	return nil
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

func (d *DockerComposeDriver) openComposeStage(ctx context.Context, target remote.Target, label string, out io.Writer) (string, error) {
	stage, err := d.newStageDir(label)
	if err != nil {
		return "", err
	}
	const step = "create staging directory"
	writeOutputLine(out, "[compose] "+step)
	return stage, d.createStageDirUsing(ctx, target, stage, out, func(cmd string) (string, int, error) {
		return d.execComposeCommand(ctx, target, cmd, step, nil)
	})
}

func composeConfigCmd(priv dockerPrivilege, ns ComposeNamespace, modelPath string) string {
	envPath := ns.EnvPath
	if envPath == "" {
		envPath = "/dev/null"
	}
	// v2.39.4 injects Getwd() before loading dotenv. Compare native service
	// env_file resolution with an explicit ${PWD} override, in the resolver's
	// own privilege/cwd. Never cd to a workload value or source its dotenv.
	probeFile, _ := json.Marshal(strings.ReplaceAll(envPath, "$", "$$"))
	probe := "services:\n  probe:\n    image: scratch\n    env_file: [" + string(probeFile) + "]"
	project := "compose --project-directory " + ShellQuote(ns.WorkloadDir) + " -p " + ShellQuote(ns.ProjectName)
	script := `set -eu
model=$1; envfile=$2; endpoint=$3; shift 3
config=${DOCKER_CONFIG:-${HOME:+$HOME/.docker}}
resolve() (
 if [ -n "$config" ]; then set -- --config "$config" "$@"; fi
 set -- "$(command -v docker)" --host "$endpoint" "$@"
 while IFS='=' read -r key rest; do
  case "$key" in ''|[0-9]*|*[!a-zA-Z0-9_]*) continue;; esac
  set -- -u "$key" "$@"
 done < "$envfile"
 exec env "$@"
)
check_pwd() (
 probe() { printf '%s\n' ` + ShellQuote(probe) + ` "$@" | resolve ` + project + ` -f - --env-file "$envfile" config --format json; }
 unset literal resolved
 literal=$(probe)
 resolved=$(probe '    environment: {PWD: "${PWD}"}')
 case "$literal" in '') exit 1;; "$resolved") ;; *) printf 'STACKPIER_PWD_MISMATCH\n'; exit 78;; esac
)
if grep -q '^PWD=' "$envfile"; then check_pwd; elif [ "$?" -ne 1 ]; then exit 1; fi
if [ -z "$model" ]; then resolve "$@"; exit; fi
umask 077
set -C
resolve "$@" > "$model" && cat -- "$model"`
	files := "-f " + ShellQuote(ns.ComposePath)
	return fmt.Sprintf("%ssh -c %s sh %s %s %s %s %s --env-file %s config --format json", sudoPrefix(priv.dockerSudo), ShellQuote(script), ShellQuote(modelPath), ShellQuote(envPath), ShellQuote(priv.engine.Endpoint), project, files, ShellQuote(envPath))
}

type composeModel struct {
	file, override, env string
	mask                []string
}

func (m composeModel) command(priv dockerPrivilege, ns ComposeNamespace, subcmd string) string {
	files := "-f " + ShellQuote(m.file)
	envFile := "/dev/null"
	// Compose v2 projectOrName can fall back to this environment variable
	// when loading -f fails, despite the explicit -p. Set it empty (rather
	// than unset) so even Compose's dotenv import cannot re-enable fallback.
	client := priv.dockerEnv() + "COMPOSE_PROJECT_NAME= "
	if m.override != "" {
		files += " -f " + ShellQuote(m.override)
		envFile = ShellQuote(m.env)
		client += "env -u " + strings.Join(m.mask, " -u ") + " "
	}
	return fmt.Sprintf("%sdocker compose --project-directory %s -p %s %s --env-file %s --profile '*' %s", client, ShellQuote(ns.WorkloadDir), ShellQuote(ns.ProjectName), files, envFile, subcmd)
}

func composeProjectCmd(priv dockerPrivilege, projectName, subcmd string) string {
	client := priv.dockerEnv()
	if subcmd == "down" {
		client += "COMPOSE_REMOVE_ORPHANS=false "
	}
	return cLocaleCmd(fmt.Sprintf(
		"%sdocker compose -p %s %s",
		client,
		ShellQuote(projectName),
		subcmd,
	))
}

// Pin project queries, resource inspection and privilege probes to the same host-local engine.
func (priv dockerPrivilege) dockerEnv() string {
	return sudoPrefix(priv.dockerSudo) + "env -u DOCKER_CONTEXT DOCKER_HOST=" + ShellQuote(priv.engine.Endpoint) + " "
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
