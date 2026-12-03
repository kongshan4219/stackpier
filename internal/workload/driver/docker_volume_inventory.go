package driver

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"path"
	"regexp"
	"strings"

	"github.com/kongshan4219/stackpier/internal/apperr"
	"github.com/kongshan4219/stackpier/internal/remote"
)

// VolumeMount is an observed Engine attachment, not an ownership or deletion grant.
type VolumeMount struct {
	ContainerID, Name, Destination string
	ReadOnly                       bool
}

const inventoryMountFields = `"ID":{{json .ID}},` + mountListStart + `,"Name":{{json $m.Name}},"Destination":{{json $m.Destination}},"RW":{{json $m.RW}}` + mountListEnd + `}`
const inventoryMountFormat = `{` + inventoryMountFields

// Select only origin labels; never return Config, Env, the labels map or host paths.
const deploymentSourceFields = `"Project":{{json (index .Config.Labels "com.docker.compose.project")}},` +
	`"WorkingDir":{{json (index .Config.Labels "com.docker.compose.project.working_dir")}},` +
	`"ConfigFiles":{{json (index .Config.Labels "com.docker.compose.project.config_files")}},` +
	`"OneOff":{{json (index .Config.Labels "com.docker.compose.oneoff")}},` +
	serviceLabelField

const serviceLabelField = `"Service":{{json (index .Config.Labels "com.docker.compose.service")}},`
const projectInventoryFormat = `{` + deploymentSourceFields + inventoryMountFields

type deploymentSource struct{ Project, WorkingDir, ConfigFiles, OneOff, Service string }

type inventoryContainer struct {
	deploymentSource
	ID     string
	Mounts []struct {
		Type, Name, Destination string
		RW                      *bool
	}
}

// In Moby's volumeRouter, GET and non-forced DELETE below v1.42 go only
// to the local volume backend. Starting with v1.42 a local miss on a manager
// can fall through to a *different* cluster volume by ID prefix. Pin the
// request itself (Docker CLI's manual API override disables negotiation).
// Verified against cli v28.5.1 cli/command/volume/remove.go (one VolumeRemove
// per name) and Moby v28.5.2 client/volume_remove.go and volume_routes.go.
// Never retry without this constraint, even on an incompatible Engine.
const localVolumeClient = "DOCKER_API_VERSION=1.41 docker volume "

var inventoryVolumeName = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9_.-]*$`)

func incompleteVolumeInventory() error {
	return dockerUnavailableError("volume_inventory_unconfirmed", "cannot verify a complete Docker volume inventory")
}

// The shared probe classifies transport errors. Strip executor-controlled
// details before that mapping, retaining identity/SSH failures and cancellation.
type inventoryProbeExecutor struct{ remote.Executor }

func (e inventoryProbeExecutor) Exec(ctx context.Context, target remote.Target, cmd string) (remote.CommandResult, error) {
	res, err := e.Executor.Exec(ctx, target, cmd)
	var offline *remote.ConnectError
	if errors.As(err, &offline) {
		return remote.CommandResult{}, dockerUnavailableError("docker_engine_unconfirmed", "cannot reach the bound Docker Engine")
	}
	if err != nil {
		return remote.CommandResult{}, safeComposeExecError(err)
	}
	return res, nil
}

func (d *DockerComposeDriver) inventoryEngine(ctx context.Context, ref WorkloadRef) (dockerPrivilege, error) {
	if err := d.requireExec(); err != nil {
		return dockerPrivilege{}, err
	}
	if ref.ComposeEngine == nil || ref.ComposeEngine.Endpoint == "" || ref.ComposeEngine.ID == "" {
		return dockerPrivilege{}, dockerUnavailableError("docker_engine_unconfirmed", "no Docker Engine bound to inventory")
	}
	probe := NewDockerComposeDriver(inventoryProbeExecutor{d.exec}, nil)
	return probe.probeDocker(ctx, ref)
}

// Each inspected container must have an explicit, possibly empty mount list.
// A broken item is not evidence of a non-volume, even on an unrelated container.
func inventoryAttachments(c inventoryContainer, visit func(VolumeMount)) error {
	if c.Mounts == nil {
		return incompleteVolumeInventory()
	}
	destinations := make(map[string]bool, len(c.Mounts))
	for _, m := range c.Mounts {
		if !path.IsAbs(m.Destination) || path.Clean(m.Destination) != m.Destination || containsControlChar(m.Destination) || destinations[m.Destination] || m.RW == nil {
			return incompleteVolumeInventory()
		}
		destinations[m.Destination] = true
		switch m.Type {
		case "volume":
			if !inventoryVolumeName.MatchString(m.Name) {
				return incompleteVolumeInventory()
			}
			visit(VolumeMount{ContainerID: c.ID, Name: m.Name, Destination: m.Destination, ReadOnly: !*m.RW})
		case "bind", "tmpfs", "image", "npipe": // Not an Engine volume.
		default:
			return incompleteVolumeInventory()
		}
	}
	return nil
}

func (d *DockerComposeDriver) inventoryContainers(ctx context.Context, target remote.Target, priv dockerPrivilege, filter, format string, allowed map[string]bool, visit func(inventoryContainer) error) error {
	read := func(args string) (string, error) {
		res, err := d.exec.Exec(ctx, target, cLocaleCmd(priv.dockerEnv()+"docker container "+args))
		if err != nil {
			return "", mapRemoteError(safeComposeExecError(err))
		}
		if res.ExitCode != 0 || res.Stderr != "" {
			return "", incompleteVolumeInventory()
		}
		return res.Stdout, nil
	}
	ids, err := read("ls -aq --no-trunc" + filter)
	if err != nil {
		return err
	}
	seen := map[string]bool{}
	for _, id := range strings.Fields(ids) {
		if seen[id] || !sha256HexPattern.MatchString(id) {
			return incompleteVolumeInventory()
		}
		seen[id] = true
		if allowed != nil && !allowed[id] {
			continue
		}
		raw, err := read("inspect --format " + ShellQuote(format) + " -- " + ShellQuote(id))
		if err != nil {
			return err
		}
		var c inventoryContainer
		if json.Unmarshal([]byte(raw), &c) != nil || c.ID != id {
			return incompleteVolumeInventory()
		}
		if err := visit(c); err != nil {
			return err
		}
	}
	return nil
}

var deployedModelPath = regexp.MustCompile(`^` + regexp.QuoteMeta(StageDirPrefix) + `([a-zA-Z0-9][a-zA-Z0-9._-]{0,63})-[0-9a-f]{16}/resolved\.json$`)

// Labels corroborate a bound, successful deployment record. They are not a
// cryptographic attestation against another client controlling this daemon.
func (c deploymentSource) fromDeployment(ns ComposeNamespace, tasks map[string]bool) bool {
	if c.Project != ns.ProjectName || c.WorkingDir != ns.WorkloadDir || c.OneOff != "False" || c.Service == "" {
		return false
	}
	model, override, hasOverride := strings.Cut(c.ConfigFiles, ",")
	m := deployedModelPath.FindStringSubmatch(model)
	return m != nil && tasks[m[1]] && (!hasOverride || override == path.Join(path.Dir(model), "resources.json"))
}

func (ref WorkloadRef) successfulDeployTasks() map[string]bool {
	tasks := make(map[string]bool, len(ref.ComposeDeployTaskIDs))
	for _, id := range ref.ComposeDeployTaskIDs {
		if !taskIDPattern.MatchString(id) {
			return nil
		}
		tasks[id] = true
	}
	return tasks
}

// ProjectVolumeInventory includes the actual full IDs even when Mounts is empty.
type ProjectVolumeInventory struct {
	ContainerIDs []string
	Mounts       []VolumeMount
}

// DeployedProjectVolumes is the enrollment step immediately after a successful
// live deploy. Unchanged containers may still carry an older successful model.
func (d *DockerComposeDriver) DeployedProjectVolumes(ctx context.Context, ref WorkloadRef, liveTaskID string) (ProjectVolumeInventory, error) {
	if !taskIDPattern.MatchString(liveTaskID) {
		return ProjectVolumeInventory{}, incompleteVolumeInventory()
	}
	return d.projectVolumeInventory(ctx, ref, nil, liveTaskID)
}

// Keys are matched against verified full inspect IDs. Malformed evidence
// yields nil; no enrollment yields an empty set, never unrestricted discovery.
func (ref WorkloadRef) enrolledContainers() map[string]bool {
	ids := make(map[string]bool, len(ref.ComposeVolumeContainerIDs))
	for _, id := range ref.ComposeVolumeContainerIDs {
		if !sha256HexPattern.MatchString(id) {
			return nil
		}
		ids[id] = true
	}
	return ids
}

// ProjectVolumeMounts re-observes pinned containers only. Labels on later
// lookalikes do not authorize inspecting or importing their attachments.
func (d *DockerComposeDriver) ProjectVolumeMounts(ctx context.Context, ref WorkloadRef) ([]VolumeMount, error) {
	if ref.ComposeEngine == nil || ref.ComposeEngine.ID == "" || ref.ComposeEngine.Endpoint == "" {
		return nil, dockerUnavailableError("docker_engine_unconfirmed", "no Docker Engine bound to inventory")
	}
	allowed := ref.enrolledContainers()
	if allowed == nil {
		return nil, incompleteVolumeInventory()
	}
	s, err := d.projectVolumeInventory(ctx, ref, allowed, "")
	return s.Mounts, err
}

func (d *DockerComposeDriver) projectVolumeInventory(ctx context.Context, ref WorkloadRef, allowed map[string]bool, liveTaskID string) (ProjectVolumeInventory, error) {
	var s ProjectVolumeInventory
	ns, err := ValidateComposeNamespace(ref.ManagedRoot, ref.Slug, ref.ProjectName, ref.WorkloadDir)
	if err != nil {
		return s, validationError("project_name", "unmanaged_project", "invalid managed Compose project namespace")
	}
	format := inventoryMountFormat
	var tasks, retained map[string]bool
	liveSource := map[string]bool{liveTaskID: true}
	if allowed == nil {
		format = projectInventoryFormat
		tasks = ref.successfulDeployTasks()
		retained = ref.enrolledContainers()
		if !tasks[liveTaskID] || retained == nil {
			return s, incompleteVolumeInventory()
		}
	} else if len(allowed) == 0 {
		return s, nil // no observed container IDs, including immediately after upgrading 011
	}
	priv, err := d.inventoryEngine(ctx, ref)
	if err != nil {
		return s, err
	}
	err = d.inventoryContainers(ctx, ref.Target, priv, projectMountFilter(ns.ProjectName), format, allowed, func(c inventoryContainer) error {
		// Historical task labels can corroborate an already enrolled ID,
		// never grant a first enrollment to a lookalike on a later update.
		if allowed == nil && !(c.fromDeployment(ns, liveSource) || retained[c.ID] && c.fromDeployment(ns, tasks)) {
			return nil
		}
		s.ContainerIDs = append(s.ContainerIDs, c.ID)
		return inventoryAttachments(c, func(m VolumeMount) { s.Mounts = append(s.Mounts, m) })
	})
	if err != nil {
		return ProjectVolumeInventory{}, err
	}
	return s, nil
}

// VolumeState revalidates an inventory name on its original Engine. The caller
// supplies an already recorded name, not a request to discover Engine assets.
func (d *DockerComposeDriver) VolumeState(ctx context.Context, ref WorkloadRef, name string) (string, error) {
	state, _, err := d.checkedVolume(ctx, ref, name)
	return state, err
}

func (d *DockerComposeDriver) checkedVolume(ctx context.Context, ref WorkloadRef, name string) (string, dockerPrivilege, error) {
	if !inventoryVolumeName.MatchString(name) {
		return "unknown", dockerPrivilege{}, validationError("name", "invalid_volume_name", "invalid Docker volume name")
	}
	priv, err := d.inventoryEngine(ctx, ref)
	if err != nil {
		return "unknown", priv, err
	}
	used := false
	err = d.inventoryContainers(ctx, ref.Target, priv, "", inventoryMountFormat, nil, func(c inventoryContainer) error {
		return inventoryAttachments(c, func(m VolumeMount) { used = used || m.Name == name })
	})
	if err != nil {
		return "unknown", priv, err
	}
	res, err := d.exec.Exec(ctx, ref.Target, cLocaleCmd(priv.dockerEnv()+localVolumeClient+"inspect --format '{{.Name}}' -- "+ShellQuote(name)))
	if err != nil {
		return "unknown", priv, mapRemoteError(safeComposeExecError(err))
	}
	if res.ExitCode != 0 {
		if !used && (localVolumeMissing(res, name) || volumeDiagnostic(res, "Error: No such volume: "+name)) {
			return "absent", priv, nil
		}
		return "unknown", priv, incompleteVolumeInventory()
	}
	if strings.TrimRight(res.Stdout, "\r\n") != name || res.Stderr != "" {
		return "unknown", priv, incompleteVolumeInventory()
	}
	if used {
		return "in_use", priv, nil
	}
	return "unused", priv, nil
}

// Match only the requested local object's missing response. A missing plugin,
// failed listing, foreign name or ambiguous command result is not absence.
func localVolumeMissing(res remote.CommandResult, name string) bool {
	return volumeDiagnostic(res, "Error response from daemon: get "+name+": no such volume")
}

func volumeDiagnostic(res remote.CommandResult, exact string) bool {
	return res.ExitCode == 1 && strings.TrimSpace(res.Stdout) == "" && strings.TrimSpace(res.Stderr) == exact
}

func volumeInUse() (string, error) {
	return "in_use", apperr.New(http.StatusConflict, apperr.CodeConflict, "Docker volume is in use", nil)
}

// DeleteVolume does not trust a previous VolumeState. Authorization based on
// deployment history is the caller's responsibility. Never force, retry or
// infer an acknowledgement from a subsequent absence.
func (d *DockerComposeDriver) DeleteVolume(ctx context.Context, ref WorkloadRef, name string) (string, error) {
	state, priv, err := d.checkedVolume(ctx, ref, name)
	if err != nil {
		return "unknown", err
	}
	switch state {
	case "absent":
		return state, nil
	case "in_use":
		return volumeInUse()
	case "unused": // Only an exact, present, completely checked name can reach rm.
	default:
		return "unknown", incompleteVolumeInventory()
	}
	return d.deleteBoundVolume(ctx, ref.Target, priv, name)
}
