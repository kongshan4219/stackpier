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

// Compose escapes literal dollars when serializing the resolved action model.
func composeLiteral(s string) string { return strings.ReplaceAll(s, "$$", "$") }

func (cfg composeConfig) directBindings(volumes []composeVolume) (map[string]directBinding, error) {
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
		target := path.Clean(composeLiteral(v.Target))
		if _, duplicate := bindings[target]; duplicate {
			return nil, unconfirmedMounts()
		}
		bindings[target] = directBinding{v.Type, composeLiteral(source), !v.ReadOnly}
	}
	return bindings, nil
}

func (ref composeResourceRef) targetPath(base string) string {
	dst := composeLiteral(ref.Target)
	if dst == "" {
		dst = composeLiteral(ref.Source)
	}
	if !path.IsAbs(dst) {
		dst = base + dst
	}
	return dst
}

// Effective file-backed attachments in the resolved Linux service model.
// At a given destination volumes override secrets, which override configs;
// within each resource kind the last file mount wins.
func (cfg composeConfig) fileBindings(service string) map[string]directBinding {
	svc := cfg.Services[service]
	if len(svc.Configs) == 0 && len(svc.Secrets) == 0 {
		return nil
	}
	files := make(map[string]directBinding)
	add := func(base string, refs []composeResourceRef, defs map[string]composeResource) {
		for _, ref := range refs {
			source := composeLiteral(defs[ref.Source].File)
			if source == "" {
				continue // content/environment resources are not binds
			}
			files[ref.targetPath(base)] = directBinding{kind: "bind", source: source, writable: false}
		}
	}
	add("/", svc.Configs, cfg.Configs)
	add("/run/secrets/", svc.Secrets, cfg.Secrets)
	for _, v := range svc.Volumes {
		delete(files, path.Clean(composeLiteral(v.Target))) // Includes anonymous targets.
	}
	return files
}

// Docker CLI evaluates this on the typed container.InspectResponse. Only
// project the service label, not the entire config, environment or labels.
const mountInspectHeader = `{"ID":{{json .ID}},"AutoRemove":{{json .HostConfig.AutoRemove}},"VolumesFrom":{{json .HostConfig.VolumesFrom}},`

// A missing or null Mounts decodes to a nil slice in the CLI; [] does not.
// A bare range (or a truthiness check) would erase this distinction.
const mountListStart = `"Mounts":{{if eq .Mounts nil}}null{{else}}[{{range $i, $m := .Mounts}}{{if $i}},{{end}}{"Type":{{json $m.Type}}`
const mountListEnd = `}{{end}}]{{end}}`

const directMountFields = `"State":{{json .State.Status}},` + mountListStart +
	`,"Source":{{json $m.Source}},"Name":{{json $m.Name}},"Destination":{{json $m.Destination}},"RW":{{json $m.RW}}` + mountListEnd + `}`

const directMountFormat = mountInspectHeader + serviceLabelField + directMountFields
const deployMountFormat = mountInspectHeader + deploymentSourceFields + directMountFields

// Capture actual names for backing-path checks before down removes their containers.
const downMountFormat = mountInspectHeader + mountListStart + `,"Name":{{json $m.Name}}` + mountListEnd + `}`

type directMountInspect struct {
	deploymentSource
	ID, State   string
	AutoRemove  *bool
	VolumesFrom json.RawMessage // null is legitimate, absent or malformed is not
	Mounts      []struct {
		Type, Source, Destination, Name string
		RW                              *bool
	}
}

type mountCheck int

const (
	controlMounts mountCheck = iota // Existing attachments must implement *all* explicit bindings.
	deployMounts                    // The new model need not already be present on the old container.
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
		// Recreate can reuse even an old bind at a new image VOLUME. Control
		// checks explicit bindings (including file resources) and all volumes.
		mustMatch := m.Type == "volume" || (check == deployMounts && m.Type == "bind") || declared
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
		// A successful but partial Docker response cannot clear a mount check.
		if res.Stderr != "" {
			return "", unconfirmed()
		}
		return res.Stdout, nil
	}
	ids, err := read("ls -aq --no-trunc"+filters, "list compose containers")
	if err != nil {
		return err
	}
	seen := make(map[string]bool)
	for id := range strings.FieldsSeq(ids) {
		if seen[id] || !sha256HexPattern.MatchString(id) {
			return unconfirmed()
		}
		seen[id] = true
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

// Receipts add exact required bindings; they never override a named volume,
// bind, or file declaration. A target-only declaration isn't a receipt either.
func (cfg composeConfig) addAnonymousBindings(service string, bindings map[string]directBinding, receipts []VolumeMount) bool {
	svc := cfg.Services[service]
	anonymous := make(map[string]directBinding, len(receipts))
	for _, m := range receipts {
		dst := m.Destination
		if !sha256HexPattern.MatchString(m.Name) || !path.IsAbs(dst) || dst != path.Clean(dst) || containsControlChar(dst) {
			return false
		}
		if _, conflict := bindings[dst]; conflict {
			return false
		}
		b := directBinding{"volume", m.Name, !m.ReadOnly}
		anonymous[dst], bindings[dst] = b, b
	}
	for _, spec := range svc.Tmpfs {
		dst, _, _ := strings.Cut(composeLiteral(spec), ":")
		if _, conflict := anonymous[path.Clean(dst)]; conflict {
			return false
		}
	}
	for _, v := range svc.Volumes {
		dst := path.Clean(composeLiteral(v.Target))
		b, recorded := anonymous[dst]
		if v.Type == "volume" && v.Source == "" {
			if !recorded || b.writable == v.ReadOnly {
				return false
			}
			delete(anonymous, dst) // explicit volumes take precedence over configs and secrets
		} else if recorded {
			return false // includes non-bind/volume declarations such as tmpfs
		}
	}
	// An implicit image volume must not stand in for an inline resource,
	// either: those don't appear in the file-backed binding map.
	for _, ref := range svc.Configs {
		if _, conflict := anonymous[path.Clean(ref.targetPath("/"))]; conflict {
			return false
		}
	}
	for _, ref := range svc.Secrets {
		if _, conflict := anonymous[path.Clean(ref.targetPath("/run/secrets/"))]; conflict {
			return false
		}
	}
	return true
}

func (d *DockerComposeDriver) checkControlMounts(ctx context.Context, target remote.Target, priv dockerPrivilege, ns ComposeNamespace, action string, cfg composeConfig, receipts []VolumeMount) error {
	if err := cfg.checkVolumeRoles(); err != nil {
		return err
	}
	byContainer := make(map[string][]VolumeMount)
	for _, m := range receipts {
		byContainer[m.ContainerID] = append(byContainer[m.ContainerID], m)
	}
	// Fresh evidence per action; replicas sharing a file need only one live check.
	inputs := candidateView{d: d, ctx: ctx, target: target, ns: ns, stage: path.Dir(cfg.model.file), sources: make(map[[2]string]string)}
	for name, svc := range cfg.Services {
		// v2.39.4 startService only short-circuits deploy.replicas == 0,
		// not scale == 0 when containers exist. Restart skips neither.
		if action == "start" && svc.Deploy.Replicas != nil && *svc.Deploy.Replicas == 0 {
			continue
		}
		filters := projectMountFilter(ns.ProjectName) + " --filter " + ShellQuote("label=com.docker.compose.service="+name) + " --filter label=com.docker.compose.oneoff=False"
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
			// Compare to the published action snapshot, not a second resolution
			// or a read of the resource (or of a path reported by inspect).
			files := cfg.fileBindings(name)
			for dst, file := range files {
				if dst != path.Clean(dst) || !path.IsAbs(file.source) || file.source != path.Clean(file.source) {
					return unconfirmedMounts()
				}
				bindings[dst] = file
			}
			recorded := byContainer[c.ID]
			if len(recorded) > 0 && (c.AutoRemove == nil || *c.AutoRemove) {
				return unconfirmedMounts()
			}
			if !cfg.addAnonymousBindings(name, bindings, recorded) || !c.matches(bindings, controlMounts) {
				return unconfirmedMounts()
			}
			// A matching RO bind names a path, not the file it resolves to now.
			for _, file := range files {
				p, err := inputs.localPath(ns.WorkloadDir, file.source, true)
				if err != nil {
					return unconfirmedMounts()
				}
				if _, err := inputs.sourceFile(p, "live"); err != nil {
					return err
				}
			}
			return nil
		})
		if err != nil {
			return err
		}
	}
	return nil
}
