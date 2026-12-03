package driver

import (
	"context"
	"encoding/json"
	"path"
	"strings"

	"github.com/kongshan4219/stackpier/internal/remote"
)

// Bindings describe attachments, never ownership of an Engine object.
type directBinding struct {
	kind, source string
	writable     bool
}

func unconfirmedMounts() error {
	return validationError("spec.compose_yaml", "container_mounts_unconfirmed", "cannot confirm the mounts of an existing Compose container")
}

func (cfg composeConfig) directBindings(volumes []composeVolume) (map[string]directBinding, error) {
	literal := func(s string) string { return strings.ReplaceAll(s, "$$", "$") }
	bindings := make(map[string]directBinding)
	for _, v := range volumes {
		source := v.Source
		switch v.Type {
		case "bind": // source checked by checkBindSources
		case "volume":
			if source == "" { // does not authorize *any* existing volume at this target
				continue
			}
			def, ok := cfg.Volumes[source]
			if !ok {
				return nil, invalidComposeConfig()
			}
			source = def.Name
		default:
			continue
		}
		if source == "" || !path.IsAbs(v.Target) {
			return nil, unconfirmedMounts()
		}
		target := path.Clean(literal(v.Target))
		if _, duplicate := bindings[target]; duplicate {
			return nil, unconfirmedMounts()
		}
		bindings[target] = directBinding{v.Type, literal(source), !v.ReadOnly}
	}
	return bindings, nil
}

// Docker CLI evaluates this on the typed container.InspectResponse. Only
// project the service label, not the entire config, environment or labels.
const mountInspectHeader = `{"ID":{{json .ID}},"AutoRemove":{{json .HostConfig.AutoRemove}},"VolumesFrom":{{json .HostConfig.VolumesFrom}},`

// A missing or null Mounts decodes to a nil slice in the CLI; [] does not.
// A bare range (or a truthiness check) would erase this distinction.
const mountListStart = `"Mounts":{{if eq .Mounts nil}}null{{else}}[{{range $i, $m := .Mounts}}{{if $i}},{{end}}{"Type":{{json $m.Type}}`
const mountListEnd = `}{{end}}]{{end}}`

const directMountFormat = mountInspectHeader + `"State":{{json .State.Status}},"Service":{{json (index .Config.Labels "com.docker.compose.service")}},` + mountListStart +
	`,"Source":{{json $m.Source}},"Name":{{json $m.Name}},"Destination":{{json $m.Destination}},"RW":{{json $m.RW}}` + mountListEnd + `}`

// Plain down does not need service membership, host paths or volume names.
const downMountFormat = mountInspectHeader + mountListStart + mountListEnd + `}`

type directMountInspect struct {
	ID, State, Service string
	AutoRemove         *bool
	VolumesFrom        json.RawMessage // null is legitimate, absent or malformed is not
	Mounts             []struct {
		Type, Source, Destination, Name string
		RW                              *bool
	}
}

type mountCheck int

const (
	controlMounts mountCheck = iota // Existing attachments must implement *all* explicit bindings.
	deployMounts                    // The new model need not already be present on the old container.
	purgeMounts                     // Plain down won't reuse binds. Unknown volumes contradict an empty set.
)

func (c directMountInspect) hasDirectMountInventory() bool {
	var from []string
	return c.Mounts != nil && json.Unmarshal(c.VolumesFrom, &from) == nil && len(from) == 0
}

// Neither the name of a volume nor a matching external declaration constrains
// the Engine's cleanup of an auto-remove container. Check mount kinds only.
func (c directMountInspect) excludesVolumes() bool {
	if !c.hasDirectMountInventory() {
		return false
	}
	for _, m := range c.Mounts {
		switch m.Type {
		case "bind", "tmpfs", "npipe", "image":
		default: // volume, cluster, missing or unrecognized kind
			return false
		}
	}
	return true
}

func (c directMountInspect) checkAutoRemove() error {
	if c.AutoRemove != nil && !*c.AutoRemove {
		return nil // Ordinary down needs no mount provenance for this container.
	}
	if !c.excludesVolumes() {
		return unconfirmedVolumePreservation()
	}
	return nil
}

func unconfirmedVolumePreservation() error {
	return validationError("", "volume_auto_remove_unconfirmed", "cannot rule out automatic volume deletion when stopping or removing a project container")
}

func (c directMountInspect) matches(bindings map[string]directBinding, check mountCheck) bool {
	if !c.hasDirectMountInventory() {
		return false
	}
	seen := make(map[string]bool, len(c.Mounts))
	for _, m := range c.Mounts {
		if m.Type == "" || m.Destination == "" || seen[m.Destination] {
			return false
		}
		seen[m.Destination] = true
		b, declared := bindings[m.Destination]
		// Recreate can reuse even an old bind at a new image VOLUME. For
		// control, preserve existing handling of non-volume extras (e.g. file
		// secrets). Match volumes by resolved name at this service and target,
		// never by a name allow-list. Purge only needs to match actual volumes;
		// its caller has already excluded all managed declarations.
		mustMatch := m.Type == "volume" || (check == deployMounts && m.Type == "bind") || (check != purgeMounts && declared)
		if !mustMatch {
			continue
		}
		source := m.Source
		if m.Type == "volume" {
			source = m.Name
		}
		if !declared || b.kind != m.Type || b.source != source || m.RW == nil || b.writable != *m.RW {
			return false
		}
	}
	if check == controlMounts {
		for target := range bindings {
			if !seen[target] {
				return false
			}
		}
	}
	return true
}

// This inventory can veto a project command, not lock its targets. A writer
// adding/replacing a project container after this list isn't fenced by Compose.
func (d *DockerComposeDriver) visitMounts(ctx context.Context, target remote.Target, priv dockerPrivilege, filters, format string, unconfirmed func() error, visit func(directMountInspect) error) error {
	read := func(args, step string) (string, error) {
		res, err := d.exec.Exec(ctx, target, cLocaleCmd(priv.dockerEnv()+"docker container "+args))
		if err != nil {
			return "", mapRemoteError(safeComposeExecError(err))
		}
		if res.ExitCode != 0 {
			return "", classifyComposeError(step, res.ExitCode, res.Stderr)
		}
		return res.Stdout, nil
	}
	ids, err := read("ls -aq --no-trunc"+filters, "list compose containers")
	if err != nil {
		return err
	}
	for _, id := range strings.Fields(ids) {
		if !sha256HexPattern.MatchString(id) {
			return unconfirmed()
		}
		raw, err := read("inspect --format "+ShellQuote(format)+" -- "+ShellQuote(id), "inspect compose container mounts")
		if err != nil {
			return err
		}
		var c directMountInspect
		if json.Unmarshal([]byte(raw), &c) != nil || c.ID != id {
			return unconfirmed()
		}
		if err := visit(c); err != nil {
			return err
		}
	}
	return nil
}

func projectMountFilter(project string) string {
	return " --filter " + ShellQuote("label=com.docker.compose.project="+project)
}

func (d *DockerComposeDriver) checkControlMounts(ctx context.Context, target remote.Target, priv dockerPrivilege, project, action string, cfg composeConfig) error {
	if err := cfg.checkVolumeRoles(); err != nil {
		return err
	}
	for name, svc := range cfg.Services {
		// v2.39.4 startService only short-circuits deploy.replicas == 0,
		// not scale == 0 when containers exist. Restart skips neither.
		if action == "start" && svc.Deploy.Replicas != nil && *svc.Deploy.Replicas == 0 {
			continue
		}
		filters := projectMountFilter(project) + " --filter " + ShellQuote("label=com.docker.compose.service="+name) + " --filter label=com.docker.compose.oneoff=False"
		if action == "restart" {
			filters += " --filter label=com.docker.compose.config-hash"
		}
		err := d.visitMounts(ctx, target, priv, filters, directMountFormat, unconfirmedMounts, func(c directMountInspect) error {
			if c.Service != name {
				return unconfirmedMounts()
			}
			if action == "start" && c.State == "running" {
				return nil
			}
			if len(svc.VolumesFrom) != 0 {
				return unconfirmedMounts()
			}
			bindings, err := cfg.directBindings(svc.Volumes)
			if err != nil {
				return err
			}
			if !c.matches(bindings, controlMounts) {
				return unconfirmedMounts()
			}
			return nil
		})
		if err != nil {
			return err
		}
	}
	return nil
}
