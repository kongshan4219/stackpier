package driver

import (
	"context"
	"sort"
	"strings"

	"github.com/kongshan4219/stackpier/internal/remote"
)

// ComposeVolumeUse describes one logical entry in the resolved action model,
// not evidence that the corresponding Engine object belongs to the workload.
type ComposeVolumeUse struct {
	LogicalName, ActualName string
	External                bool
}

// ComposeVolumeHistory is a conservative projection for a client that cannot
// condition volume mutations on an instance. It can prove an empty purge set,
// but cannot authorize a nonempty one.
type ComposeVolumeHistory struct {
	Complete, HasManaged bool
	External             map[string]bool
}

func (cfg composeConfig) volumeUses() []ComposeVolumeUse {
	uses := make([]ComposeVolumeUse, 0, len(cfg.Volumes))
	for logical, def := range cfg.Volumes {
		uses = append(uses, ComposeVolumeUse{logical, def.Name, def.External})
	}
	sort.Slice(uses, func(i, j int) bool { return uses[i].LogicalName < uses[j].LogicalName })
	return uses
}

// The ordinary Engine volume API takes names, not expected instance IDs. A
// preceding inspect (including 'not found') does not constrain a later up or
// rm. Never issue those operations on the strength of a snapshot or a label.
func (cfg composeConfig) requireInstanceBoundVolumes(field string) error {
	for _, v := range cfg.Volumes {
		if !v.External {
			return volumeInstanceGuardUnavailable(field)
		}
	}
	for _, svc := range cfg.Services {
		for _, mount := range svc.Volumes {
			if mount.Type == "volume" && mount.Source != "" {
				if _, ok := cfg.Volumes[mount.Source]; !ok {
					return invalidComposeConfig()
				}
			}
		}
	}
	return nil
}

func volumeInstanceGuardUnavailable(field string) error {
	return validationError(field, "volume_instance_guard_unavailable", "this Docker Engine client cannot constrain a managed volume operation to the verified instance")
}

// These are vetoes before recording an attempt or losing container evidence in
// down --remove-orphans. Neither container nor volume labels confer ownership.
func (d *DockerComposeDriver) checkDeployVolumeMounts(ctx context.Context, target remote.Target, priv dockerPrivilege, project string, cfg composeConfig) error {
	return d.checkProjectVolumeMounts(ctx, target, priv, project, cfg, deployMounts)
}

func (d *DockerComposeDriver) checkPurgeVolumeMounts(ctx context.Context, target remote.Target, priv dockerPrivilege, project string, cfg composeConfig) error {
	return d.checkProjectVolumeMounts(ctx, target, priv, project, cfg, purgeMounts)
}

func (d *DockerComposeDriver) checkProjectVolumeMounts(ctx context.Context, target remote.Target, priv dockerPrivilege, project string, cfg composeConfig, check mountCheck) error {
	unconfirmed := unconfirmedMounts
	if check == purgeMounts {
		unconfirmed = unconfirmedPurge
	}
	for _, svc := range cfg.Services {
		if len(svc.VolumesFrom) != 0 {
			// Compose passes an Engine container reference, not a set of
			// owned volume declarations. This also applies to :ro donors.
			return unconfirmed()
		}
	}
	// Include orphans, one-offs and containers without a config hash. Removal
	// can discard evidence, and up's create and start select different sets.
	return d.visitMounts(ctx, target, priv, projectMountFilter(project), directMountFormat, unconfirmed, func(c directMountInspect) error {
		if err := c.checkAutoRemove(); err != nil {
			return err
		}
		bindings, err := cfg.directBindings(cfg.Services[c.Service].Volumes)
		if err != nil || !c.matches(bindings, check) {
			return unconfirmed()
		}
		return nil
	})
}

// Ordinary down needs no binding or ledger proof for its AutoRemove veto. A
// missing-model purge must additionally preserve any possible volume attachment:
// after down an unlabelled volume may be invisible even if the YAML is restored.
func (d *DockerComposeDriver) checkPlainDownMounts(ctx context.Context, target remote.Target, priv dockerPrivilege, project string, missingModelPurge bool) error {
	filter := projectMountFilter(project)
	if !missingModelPurge {
		return d.visitMounts(ctx, target, priv, filter, downMountFormat, unconfirmedVolumePreservation, directMountInspect.checkAutoRemove)
	}
	unconfirmed := func() error {
		return validationError("purge_volumes", "volume_ownership_unconfirmed", "cannot exclude volume attachments without the published Compose model; refusing down to preserve container evidence")
	}
	return d.visitMounts(ctx, target, priv, filter, downMountFormat, unconfirmed, func(c directMountInspect) error {
		if !c.excludesVolumes() {
			return unconfirmed()
		}
		return nil
	})
}

func unconfirmedPurge() error {
	return validationError("purge_volumes", "volume_ownership_unconfirmed", "cannot establish an empty managed-volume cleanup set on the bound Docker Engine")
}

// A label search can contradict an empty deletion set; it cannot create one.
// Never delete or adopt a discovered object. Known external names may remain.
func (d *DockerComposeDriver) verifyVolumeInventory(ctx context.Context, target remote.Target, priv dockerPrivilege, project string, external map[string]bool) error {
	cmd := cLocaleCmd(priv.dockerEnv() + "docker volume ls -q --filter " + ShellQuote("label=com.docker.compose.project="+project))
	res, err := d.exec.Exec(ctx, target, cmd)
	if err != nil {
		return mapRemoteError(safeComposeExecError(err))
	}
	if res.ExitCode != 0 {
		return classifyComposeError("inspect managed project volumes", res.ExitCode, res.Stderr)
	}
	for _, name := range strings.Fields(res.Stdout) {
		if !external[name] {
			return unconfirmedPurge()
		}
	}
	return nil
}
