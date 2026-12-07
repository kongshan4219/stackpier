package driver

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"path"
	"sort"
	"strings"

	"github.com/kongshan4219/stackpier/internal/remote"
)

func invalidComposeConfig() error {
	return validationError("spec.compose_yaml", "invalid_compose_config", "cannot resolve managed Compose configuration")
}

func composeResolverError(res remote.CommandResult) error {
	if res.ExitCode == 78 && strings.TrimSpace(res.Stdout) == "STACKPIER_PWD_MISMATCH" {
		return validationError("env.PWD", "compose_pwd_mismatch", "Compose cannot resolve the explicit workload PWD; use another interpolation variable")
	}
	return invalidComposeConfig()
}

type composeVolume struct {
	Type     string `json:"type"`
	Source   string `json:"source"`
	Target   string `json:"target"`
	ReadOnly bool   `json:"read_only"`
}

type composeResource struct {
	Environment string `json:"environment"`
	File        string `json:"file,omitempty"`
}

// Long form emitted by compose config --format json.
type composeResourceRef struct {
	Source, Target string
}

type composeConfig struct {
	Secrets  map[string]composeResource `json:"secrets"`
	Configs  map[string]composeResource `json:"configs"`
	model    composeModel
	Services map[string]struct {
		Image       string               `json:"image"`
		Build       *struct{}            `json:"build"`
		Volumes     []composeVolume      `json:"volumes"`
		VolumesFrom []string             `json:"volumes_from"`
		Tmpfs       []string             `json:"tmpfs"`
		Configs     []composeResourceRef `json:"configs"`
		Secrets     []composeResourceRef `json:"secrets"`
		Scale       *int                 `json:"scale"`
		Deploy      struct {
			Replicas *int `json:"replicas"`
		} `json:"deploy"`
	} `json:"services"`
	Volumes map[string]struct {
		Name       string            `json:"name"`
		External   bool              `json:"external"`
		DriverOpts map[string]string `json:"driver_opts"`
	} `json:"volumes"`
}

func (d *DockerComposeDriver) effectiveConfig(ctx context.Context, target remote.Target, priv dockerPrivilege, ns ComposeNamespace, modelPath string) (composeConfig, error) {
	var cfg composeConfig
	// Only the resolver can write the private snapshot that the action consumes.
	// Read its bytes through Exec without forwarding either stream to task output.
	res, err := d.exec.Exec(ctx, target, composeConfigCmd(priv, ns, modelPath))
	if err != nil {
		return cfg, mapRemoteError(safeComposeExecError(err))
	}
	if res.ExitCode != 0 || json.Unmarshal([]byte(res.Stdout), &cfg) != nil || cfg.Services == nil {
		return cfg, composeResolverError(res)
	}
	cfg.model = composeModel{file: modelPath}
	if modelPath != "" {
		err = d.prepareResourceEnv(ctx, target, priv, ns.EnvPath, &cfg)
	}
	return cfg, err
}

// Compose resolves these references from project.Environment during container
// creation. Give the replay its own namespace, preserving Docker client settings.
func (d *DockerComposeDriver) prepareResourceEnv(ctx context.Context, target remote.Target, priv dockerPrivilege, envPath string, cfg *composeConfig) error {
	aliases := map[string]string{}
	override := map[string]map[string]composeResource{}
	for kind, resources := range map[string]map[string]composeResource{"secrets": cfg.Secrets, "configs": cfg.Configs} {
		for name, res := range resources {
			if res.Environment == "" {
				continue
			}
			if !envKeyPattern.MatchString(res.Environment) {
				return invalidResourceEnv()
			}
			alias := "STACKPIER_REPLAY_" + res.Environment
			aliases[res.Environment] = alias
			if override[kind] == nil {
				override[kind] = map[string]composeResource{}
			}
			override[kind][name] = composeResource{Environment: alias}
		}
	}
	if len(aliases) == 0 {
		return nil
	}
	if envPath == "" {
		return invalidResourceEnv()
	}
	if err := d.requireExecAndUploader(); err != nil {
		return err
	}
	res, err := d.exec.Exec(ctx, target, sudoPrefix(priv.dockerSudo)+"cat -- "+ShellQuote(envPath))
	if err != nil {
		return mapRemoteError(safeComposeExecError(err))
	}
	if res.ExitCode != 0 {
		return invalidResourceEnv()
	}
	var env strings.Builder
	for _, line := range strings.Split(res.Stdout, "\n") {
		key, value, ok := strings.Cut(line, "=")
		if alias := aliases[key]; ok && alias != "" {
			fmt.Fprintf(&env, "%s=%s\n", alias, value)
			cfg.model.mask = append(cfg.model.mask, alias)
			delete(aliases, key)
		}
	}
	if len(aliases) > 0 {
		return invalidResourceEnv()
	}
	sort.Strings(cfg.model.mask)
	stage := path.Dir(cfg.model.file)
	cfg.model.env = path.Join(stage, "resources.env")
	cfg.model.override = path.Join(stage, "resources.json")
	if err := d.uploadFile(ctx, target, cfg.model.env, strings.NewReader(env.String())); err != nil {
		return err
	}
	body, err := json.Marshal(override)
	if err != nil {
		return err
	}
	return d.uploadFile(ctx, target, cfg.model.override, bytes.NewReader(body))
}

func invalidResourceEnv() error {
	return validationError("spec.compose_yaml", "invalid_compose_config", "Compose resource requires a variable from the managed workload environment")
}

// Roles belong to Engine names, not to logical keys in the Compose model.
func (cfg composeConfig) checkVolumeRoles() error {
	roles := make(map[string]bool, len(cfg.Volumes))
	for _, volume := range cfg.Volumes {
		if volume.Name == "" {
			return invalidComposeConfig()
		}
		if external, seen := roles[volume.Name]; seen && external != volume.External {
			return validationError("spec.compose_yaml", "conflicting_volume_roles", "a Compose volume cannot be both managed and external")
		}
		roles[volume.Name] = volume.External
	}
	return nil
}

func (cfg composeConfig) requirePrebuiltImages() error {
	for _, svc := range cfg.Services {
		if svc.Build != nil && strings.TrimSpace(svc.Image) == "" {
			return validationError("spec.compose_yaml", "image_required", "Compose services with build must specify a prebuilt image")
		}
	}
	return nil
}

func (cfg composeConfig) expectedServices() map[string]bool {
	expected := make(map[string]bool, len(cfg.Services))
	for name, svc := range cfg.Services {
		if (svc.Scale == nil || *svc.Scale > 0) && (svc.Deploy.Replicas == nil || *svc.Deploy.Replicas > 0) {
			expected[name] = true
		}
	}
	return expected
}

// Compose config resolves interpolation, profile selection and short bind syntax.
// External bind sources outside <workload_dir> are administrator-managed and allowed,
// while managed control files (.env, compose.yaml), enclosing ancestors of <workload_dir>,
// control-file aliases, and unsafe paths inside <workload_dir> remain rejected.
// Transfer affected paths as private file contents, since they may include secrets.
func (d *DockerComposeDriver) checkBindSources(ctx context.Context, target remote.Target, priv dockerPrivilege, ns ComposeNamespace, cfg composeConfig, stage string, output io.Writer) error {
	var insidePaths, externalPaths strings.Builder
	unsafe := func() error {
		return validationError("spec.compose_yaml", "unsafe_bind_source", "unsafe host bind source in managed Compose project")
	}
	add := func(source string) error {
		source = strings.ReplaceAll(source, "$$", "$") // Compose escapes dollars when serializing the model.
		if source == "" || !path.IsAbs(source) || path.Clean(source) != source || containsControlChar(source) {
			return unsafe()
		}
		if source == ns.ComposePath || source == ns.EnvPath || source == ns.WorkloadDir || hostPathWithin(ns.WorkloadDir, source) {
			return unsafe()
		}
		if strings.HasPrefix(source, ns.WorkloadDir+"/") {
			insidePaths.WriteString(source)
			insidePaths.WriteByte('\n')
			return nil
		}
		externalPaths.WriteString(source)
		externalPaths.WriteByte('\n')
		return nil
	}
	for _, svc := range cfg.Services {
		for _, v := range svc.Volumes {
			if v.Type == "bind" {
				if err := add(v.Source); err != nil {
					return err
				}
			}
		}
	}
	for _, vol := range cfg.Volumes {
		for _, opt := range strings.Split(vol.DriverOpts["o"], ",") {
			if opt == "bind" || opt == "rbind" {
				if err := add(vol.DriverOpts["device"]); err != nil {
					return err
				}
				break
			}
		}
	}
	if insidePaths.Len() == 0 && externalPaths.Len() == 0 {
		return nil
	}
	if insidePaths.Len() > 0 {
		if err := d.checkWorkloadMounts(ctx, target, priv.fileSudo, ns.WorkloadDir); err != nil {
			return err
		}
	}
	if err := d.requireExecAndUploader(); err != nil {
		return err
	}

	var script strings.Builder
	if insidePaths.Len() > 0 {
		checks := composeUserPathChecks
		if priv.isRoot || priv.fileSudo || priv.dockerSudo {
			checks = pathChecks
		}
		script.WriteString(checks)
	} else {
		script.WriteString("set -eu\n")
	}
	fmt.Fprintf(&script, "WD=%s\n", ShellQuote(ns.WorkloadDir))
	fmt.Fprintf(&script, "COMPOSE_CTL=%s\n", ShellQuote(ns.ComposePath))
	fmt.Fprintf(&script, "ENV_CTL=%s\n", ShellQuote(ns.EnvPath))

	if insidePaths.Len() > 0 {
		manifest := path.Join(stage, "bind-paths")
		if err := d.uploadFile(ctx, target, manifest, strings.NewReader(insidePaths.String())); err != nil {
			return err
		}
		script.WriteString(`
while IFS= read -r p; do
 check_dir "${p%/*}"
 [ ! -L "$p" ] || exit 1
 if [ -d "$p" ]; then check_dir "$p"; elif [ -e "$p" ]; then
  [ -f "$p" ] && [ "$(stat -c %h -- "$p")" = 1 ] || exit 1
  if [ -e "$COMPOSE_CTL" ] && [ "$p" -ef "$COMPOSE_CTL" ]; then exit 1; fi
  if [ -e "$ENV_CTL" ] && [ "$p" -ef "$ENV_CTL" ]; then exit 1; fi
  meta=$(stat -c '%u:%a' -- "$p")
  { [ "${meta%%:*}" = 0 ] || [ "${meta%%:*}" = "$(id -u)" ]; } && [ $((0${meta#*:} & 022)) -eq 0 ] || exit 1
 fi
done < ` + ShellQuote(manifest) + "\n")
	}

	if externalPaths.Len() > 0 {
		extManifest := path.Join(stage, "external-bind-paths")
		if err := d.uploadFile(ctx, target, extManifest, strings.NewReader(externalPaths.String())); err != nil {
			return err
		}
		// Allow external admin-managed bind sources regardless of owner/mode/mounts,
		// while blocking symlinks or hardlinks aliasing managed control files or enclosing <workload_dir>.
		script.WriteString(`
while IFS= read -r p; do
 if [ -e "$p" ] || [ -L "$p" ]; then
  if [ -e "$COMPOSE_CTL" ] && [ "$p" -ef "$COMPOSE_CTL" ]; then exit 1; fi
  if [ -e "$ENV_CTL" ] && [ "$p" -ef "$ENV_CTL" ]; then exit 1; fi
  rp=$(realpath -m -- "$p") || exit 1
  if [ "$rp" = / ] || [ "$rp" = "$COMPOSE_CTL" ] || [ "$rp" = "$ENV_CTL" ] || [ "$rp" = "$WD" ]; then exit 1; fi
  case "$WD" in "$rp"/*) exit 1 ;; esac
 fi
done < ` + ShellQuote(extManifest) + "\n")
	}

	script.WriteString("printf 'BIND_CHECK_OK\\n'")
	sudo := priv.fileSudo || priv.dockerSudo
	res, err := d.exec.Exec(ctx, target, cLocaleCompoundCmd(sudoPrefix(sudo)+"sh -c "+ShellQuote(script.String())))
	if err != nil {
		return mapRemoteError(err)
	}
	if res.ExitCode != 0 || strings.TrimSpace(res.Stdout) != "BIND_CHECK_OK" {
		return unsafe()
	}
	return nil
}

func (d *DockerComposeDriver) confirmProjectAbsent(ctx context.Context, target remote.Target, priv dockerPrivilege, project string, purge bool) error {
	kinds := []string{"container ls -aq", "network ls -q"}
	if purge {
		kinds = append(kinds, "volume ls -q")
	}
	for _, kind := range kinds {
		cmd := cLocaleCmd(priv.dockerEnv() + "docker " + kind + " --filter " + ShellQuote("label=com.docker.compose.project="+project))
		res, err := d.exec.Exec(ctx, target, cmd)
		if err != nil {
			return mapRemoteError(err)
		}
		if res.ExitCode != 0 {
			return classifyComposeError("inspect managed project resources", res.ExitCode, res.Stderr)
		}
		if res.Stderr != "" || strings.TrimSpace(res.Stdout) != "" {
			return commandFailedError("verify managed project is absent", 1, "")
		}
	}
	return nil
}
