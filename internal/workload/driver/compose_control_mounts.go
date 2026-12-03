package driver

import (
	"context"
	"encoding/json"
	"path"
	"strings"

	"github.com/kongshan4219/stackpier/internal/remote"
)

type directBinding struct {
	kind, source, target string
	writable             bool
}

// Compare only what the replay model declares directly. For a named volume
// the physical name confirms an attachment, never ownership of that object.
func (cfg composeConfig) directBindings(volumes []composeVolume) ([]directBinding, bool) {
	literal := func(s string) string { return strings.ReplaceAll(s, "$$", "$") }
	var bindings []directBinding
	for _, v := range volumes {
		source := v.Source
		switch v.Type {
		case "bind": // source has already passed checkBindSources
		case "volume":
			if v.Source == "" { // anonymous volume, not a named binding
				continue
			}
			source = cfg.Volumes[v.Source].Name
		default:
			continue
		}
		if source == "" || !path.IsAbs(v.Target) {
			return nil, false // explicit binding without enough information to compare
		}
		bindings = append(bindings, directBinding{v.Type, literal(source), path.Clean(literal(v.Target)), !v.ReadOnly})
	}
	return bindings, true
}

// Docker CLI first evaluates the template on container.InspectResponse (ID is
// the Go field; Id is the raw JSON spelling). Do not fetch config/environment.
const directMountFormat = `{"ID":{{json .ID}},"State":{{json .State.Status}},"Mounts":{{json .Mounts}}}`

type directMountInspect struct {
	ID, State string
	Mounts    []struct {
		Type, Source, Destination, Name string
		RW                              *bool
	}
}

func (c directMountInspect) matches(bindings []directBinding) bool {
	for _, b := range bindings {
		found := false
		for _, m := range c.Mounts {
			if m.Destination != b.target {
				continue
			}
			source := m.Source
			if m.Type == "volume" {
				source = m.Name
			}
			found = m.Type == b.kind && source == b.source && m.RW != nil && *m.RW == b.writable
			break
		}
		if !found {
			return false
		}
	}
	return true // Extra mounts are not evidence of drift in these declarations.
}

func (d *DockerComposeDriver) checkControlMounts(ctx context.Context, target remote.Target, priv dockerPrivilege, project, action string, cfg composeConfig) error {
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
	unconfirmed := func() error {
		return validationError("spec.compose_yaml", "container_mounts_unconfirmed", "cannot confirm declared direct mounts on an existing Compose container")
	}
	for name, svc := range cfg.Services {
		if action == "start" && svc.Deploy.Replicas != nil && *svc.Deploy.Replicas == 0 {
			continue
		}
		bindings, comparable := cfg.directBindings(svc.Volumes)
		if comparable && len(bindings) == 0 {
			continue
		}
		// Mirror Compose startService / restart selection, not the wider project
		// inventory used for removal. Restart's getContainers requires config-hash.
		args := "ls -aq --no-trunc --filter " + ShellQuote("label=com.docker.compose.project="+project) + " --filter " + ShellQuote("label=com.docker.compose.service="+name) + " --filter label=com.docker.compose.oneoff=False"
		if action == "restart" {
			args += " --filter label=com.docker.compose.config-hash"
		}
		ids, err := read(args, "list compose service containers")
		if err != nil {
			return err
		}
		for _, id := range strings.Fields(ids) {
			if !sha256HexPattern.MatchString(id) {
				return unconfirmed()
			}
			raw, err := read("inspect --format "+ShellQuote(directMountFormat)+" -- "+ShellQuote(id), "inspect compose container mounts")
			if err != nil {
				return err
			}
			var c directMountInspect
			if json.Unmarshal([]byte(raw), &c) != nil || c.ID != id {
				return unconfirmed()
			}
			if action == "start" && c.State == "running" {
				continue
			}
			if !comparable || !c.matches(bindings) {
				return unconfirmed()
			}
		}
	}
	return nil
}
