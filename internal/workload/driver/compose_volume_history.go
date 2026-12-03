package driver

import (
	"context"
	"maps"
	"path"
	"sort"

	"github.com/kongshan4219/stackpier/internal/remote"
)

// ComposeVolumeUse describes one logical entry in the resolved action model,
// not evidence that the corresponding Engine object belongs to the workload.
type ComposeVolumeUse struct {
	LogicalName, ActualName string
	External                bool
}

func (cfg composeConfig) volumeUses() []ComposeVolumeUse {
	uses := make([]ComposeVolumeUse, 0, len(cfg.Volumes))
	for logical, def := range cfg.Volumes {
		uses = append(uses, ComposeVolumeUse{logical, def.Name, def.External})
	}
	sort.Slice(uses, func(i, j int) bool { return uses[i].LogicalName < uses[j].LogicalName })
	return uses
}

// ComposeVolumeBinding identifies a direct named volume declaration in a
// resolved service model. Neither the actual name nor the target alone suffices.
type ComposeVolumeBinding struct {
	Service, Target, ActualName string
	ReadOnly                    bool
}

type deployServiceBindings map[string]map[string]directBinding

func (services deployServiceBindings) namedVolumes() []ComposeVolumeBinding {
	var result []ComposeVolumeBinding
	for svc, bindings := range services {
		for dst, b := range bindings {
			if b.kind == "volume" {
				result = append(result, ComposeVolumeBinding{svc, dst, b.source, !b.writable})
			}
		}
	}
	sort.Slice(result, func(i, j int) bool {
		if result[i].Service == result[j].Service {
			return result[i].Target < result[j].Target
		}
		return result[i].Service < result[j].Service
	})
	return result
}

// Resolve even services with no existing container: a dangling logical name
// must not disappear from the journal just because up would be the first user.
func (cfg composeConfig) deployBindings(checkedFile func(string) bool) (deployServiceBindings, error) {
	services := make(deployServiceBindings, len(cfg.Services))
	for name, svc := range cfg.Services {
		if len(svc.VolumesFrom) != 0 {
			return nil, unconfirmedMounts()
		}
		bindings, err := cfg.directBindings(svc.Volumes)
		if err != nil {
			return nil, err
		}
		// Only persistent sources checked in the candidate view can explain
		// actual binds on an existing container during an update.
		for dst, file := range cfg.fileBindings(name) {
			if dst == path.Clean(dst) && checkedFile(file.source) {
				bindings[dst] = file
			}
		}
		services[name] = bindings
	}
	return services, nil
}

type previousDeployment struct {
	tasks, containers map[string]bool
	loadBindings      func() ([]ComposeVolumeBinding, error)
}

func (p previousDeployment) namedBindings() (deployServiceBindings, error) {
	records, err := p.loadBindings()
	if err != nil {
		return nil, err
	}
	prior := make(deployServiceBindings)
	for _, b := range records {
		if b.Service == "" || !inventoryVolumeName.MatchString(b.ActualName) || !path.IsAbs(b.Target) || path.Clean(b.Target) != b.Target {
			return nil, unconfirmedMounts()
		}
		if prior[b.Service] == nil {
			prior[b.Service] = make(map[string]directBinding)
		}
		if _, duplicate := prior[b.Service][b.Target]; duplicate {
			return nil, unconfirmedMounts()
		}
		prior[b.Service][b.Target] = directBinding{"volume", b.ActualName, !b.ReadOnly}
	}
	return prior, nil
}

// up may inherit old mount sources at VOLUME targets of the replacement
// image. Do not treat removing an attachment from YAML as proof that the
// replacement will drop it, or parse another file to excuse a mismatch.
func (d *DockerComposeDriver) checkDeployVolumeMounts(ctx context.Context, target remote.Target, priv dockerPrivilege, ns ComposeNamespace, candidate deployServiceBindings, previous *previousDeployment) ([]string, error) {
	var retire []string
	var prior deployServiceBindings
	loadPrior := func() error {
		if prior == nil {
			var err error
			prior, err = previous.namedBindings()
			return err
		}
		return nil
	}
	format := directMountFormat
	if previous != nil {
		format = deployMountFormat
	}
	err := d.visitMounts(ctx, target, priv, projectMountFilter(ns.ProjectName), format, unconfirmedMounts, func(c directMountInspect) error {
		if err := c.checkAutoRemove(); err != nil {
			return err
		}
		current := candidate[c.Service]
		// Check the old service before the ordinary --remove-orphans path:
		// matches(nil, deployMounts) cannot detect missing prior volumes.
		removedNamedService := false
		if current == nil && previous != nil {
			if err := loadPrior(); err != nil {
				return err
			}
			removedNamedService = len(prior[c.Service]) > 0
		}
		if !removedNamedService && c.matches(current, deployMounts) {
			return nil
		}
		// A lookalike can copy every source label and direct mount. Only an
		// exact ID from the committed post-deploy sample may be stopped by ID.
		if previous == nil || !previous.containers[c.ID] || !c.fromDeployment(ns, previous.tasks) || !c.hasDirectMountInventory() {
			return unconfirmedMounts()
		}
		if err := loadPrior(); err != nil {
			return err
		}
		if !canRetireNamedMounts(c, current, prior[c.Service]) {
			return unconfirmedMounts()
		}
		retire = append(retire, c.ID)
		return nil
	})
	if err != nil {
		return nil, err // never hand back a partial retirement list
	}
	return retire, nil
}

// A retirement is narrower than accepting a previous model: *all* actual
// volumes on the selected container must be the prior direct named set, and
// every bind still has to pass the candidate's normal inheritance checks.
func canRetireNamedMounts(c directMountInspect, candidate, prior map[string]directBinding) bool {
	if len(prior) == 0 {
		return false
	}
	if candidate == nil {
		// Removed service: no candidate can vouch for additional mounts. The
		// actual inventory must be exactly the old service's named volume set.
		return len(c.Mounts) == len(prior) && c.matches(prior, controlMounts)
	}
	bindings := maps.Clone(candidate)
	count := 0
	for _, m := range c.Mounts {
		switch m.Type {
		case "volume":
		case "bind", "tmpfs", "image", "npipe":
			continue
		default:
			return false
		}
		b, ok := prior[m.Destination]
		if !ok {
			return false
		}
		bindings[m.Destination] = b
		count++
	}
	// matches checks unique destinations, kinds, sources and RW.
	return count == len(prior) && c.matches(bindings, deployMounts)
}

// Independent of the model: even a project-only down must not trigger the
// Engine's implicit cleanup of an auto-remove container's volumes.
func (d *DockerComposeDriver) checkPlainDownMounts(ctx context.Context, target remote.Target, priv dockerPrivilege, project string, attached map[string]bool) error {
	return d.visitMounts(ctx, target, priv, projectMountFilter(project), downMountFormat, unconfirmedVolumePreservation, func(c directMountInspect) error {
		if err := c.checkAutoRemove(); err != nil {
			return err
		}
		if c.Mounts == nil {
			return directoryReferencesUnknown()
		}
		for _, m := range c.Mounts {
			switch m.Type {
			case "volume":
				if !inventoryVolumeName.MatchString(m.Name) {
					return directoryReferencesUnknown()
				}
				attached[m.Name] = true
			case "tmpfs", "image", "bind", "npipe":
			default:
				return directoryReferencesUnknown()
			}
		}
		return nil
	})
}
