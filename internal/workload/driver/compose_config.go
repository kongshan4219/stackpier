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

// An env_file is a service input, independent of Compose's --env-file. Keep
// its list order and options, redirecting only the managed .env in a private
// override. All other paths are still resolved by Compose in --project-directory.
func (d *DockerComposeDriver) candidateConfigInput(ctx context.Context, target remote.Target, priv dockerPrivilege, ns ComposeNamespace) (ComposeNamespace, error) {
	// In v2.39.4 --no-env-resolution alone still opens required env files.
	// --no-interpolate selects the native model loader before file resolution.
	cmd := composeConfigCmd(priv, ns, "") + " --no-interpolate --no-normalize --no-path-resolution"
	res, err := d.exec.Exec(ctx, target, cmd)
	if err != nil {
		return ns, mapRemoteError(err)
	}
	if res.ExitCode != 0 {
		return d.resolveCandidateInView(ctx, target, priv, ns)
	}
	var project struct {
		Services map[string]struct {
			EnvFile []map[string]any `json:"env_file"`
		}
	}
	if json.Unmarshal([]byte(res.Stdout), &project) != nil || project.Services == nil {
		return ns, invalidComposeConfig()
	}
	// Resolve path expressions with the same Compose CLI and workload env. A
	// scratch service carries just the expressions, so no env file is opened.
	expressions := map[string]string{}
	for _, svc := range project.Services {
		for _, file := range svc.EnvFile {
			if p, ok := file["path"].(string); ok && strings.Contains(p, "$") {
				expressions[p] = ""
			}
		}
	}
	if len(expressions) > 0 {
		if err := d.resolveEnvFilePaths(ctx, target, priv, ns, expressions); err != nil {
			return ns, err
		}
	}
	var entries strings.Builder
	for name, svc := range project.Services {
		changed := false
		for _, file := range svc.EnvFile {
			p, ok := file["path"].(string)
			if !ok {
				return ns, invalidComposeConfig()
			}
			if resolved, ok := expressions[p]; ok {
				p = resolved
			}
			if path.Clean(p) == ".env" || path.Clean(p) == path.Join(ns.WorkloadDir, ".env") {
				file["path"] = ns.EnvPath
				changed = true
			}
		}
		if changed {
			key, _ := json.Marshal(name)
			list, err := json.Marshal(svc.EnvFile)
			if err != nil {
				return ns, invalidComposeConfig()
			}
			fmt.Fprintf(&entries, "  %s:\n    env_file: !override %s\n", key, list)
		}
	}
	if entries.Len() == 0 {
		return ns, nil
	}
	ns.configOverride = path.Join(path.Dir(ns.ComposePath), "candidate.override.yaml")
	return ns, d.uploadFile(ctx, target, ns.configOverride, strings.NewReader("services:\n"+entries.String()))
}

// Some projects require interpolation even to identify the services they extend.
// Read relative env and label files in a private view, letting Compose flatten the
// selected services. The subsequent config resolves paths against the workload.
func (d *DockerComposeDriver) resolveCandidateInView(ctx context.Context, target remote.Target, priv dockerPrivilege, ns ComposeNamespace) (ComposeNamespace, error) {
	stage := path.Dir(ns.ComposePath)
	view := path.Join(stage, "project")
	input := path.Join(stage, "candidate.json")
	// The SSH identity owns the directory so stage cleanup also works after sudo.
	// Only links are created in it. Keep Compose's private outputs outside the view.
	resolver := priv
	resolver.dockerSudo = false // The whole script runs as the Compose identity.
	script := `set -eu
cd "$1"
ln -s -- "$2" .env
ln -s -- "$3" compose.yaml
if [ -d "$4" ]; then
 [ -r "$4" ] && [ -x "$4" ] || exit 1
 for file in "$4"/* "$4"/.[!.]* "$4"/..?*; do
  [ -e "$file" ] || [ -L "$file" ] || continue
  case ${file##*/} in .env|compose.yaml) continue;; esac
  ln -s -- "$file" .
 done
fi
` + composeConfigCmd(resolver, ns, input) + " --no-path-resolution > /dev/null"
	cmd := "umask 077 && mkdir -- " + ShellQuote(view) + " && " + sudoPrefix(priv.dockerSudo) + "sh -c " + ShellQuote(script) + " sh " + ShellQuote(view) + " " + ShellQuote(ns.EnvPath) + " " + ShellQuote(ns.ComposePath) + " " + ShellQuote(ns.WorkloadDir)
	res, err := d.exec.Exec(ctx, target, cmd)
	if err != nil {
		return ns, mapRemoteError(err)
	}
	if res.ExitCode != 0 {
		return ns, invalidComposeConfig()
	}
	ns.ComposePath = input
	return ns, nil
}

func (d *DockerComposeDriver) resolveEnvFilePaths(ctx context.Context, target remote.Target, priv dockerPrivilege, ns ComposeNamespace, expressions map[string]string) error {
	var paths []string
	for expr := range expressions {
		paths = append(paths, expr)
	}
	// An exec-form command preserves paths as separate interpolated strings.
	body, err := json.Marshal(map[string]any{"services": map[string]any{"paths": map[string]any{"image": "scratch", "command": paths}}})
	if err != nil {
		return invalidComposeConfig()
	}
	ns.ComposePath = path.Join(path.Dir(ns.ComposePath), "env-file-paths.json")
	if err := d.uploadFile(ctx, target, ns.ComposePath, bytes.NewReader(body)); err != nil {
		return err
	}
	res, err := d.exec.Exec(ctx, target, composeConfigCmd(priv, ns, ""))
	if err != nil {
		return mapRemoteError(err)
	}
	var cfg struct {
		Services struct{ Paths struct{ Command []string } }
	}
	if res.ExitCode != 0 || json.Unmarshal([]byte(res.Stdout), &cfg) != nil || len(cfg.Services.Paths.Command) != len(paths) {
		return invalidComposeConfig()
	}
	for i, p := range paths {
		expressions[p] = strings.ReplaceAll(cfg.Services.Paths.Command[i], "$$", "$")
	}
	return nil
}

func invalidComposeConfig() error {
	return validationError("spec.compose_yaml", "invalid_compose_config", "cannot resolve managed Compose configuration")
}

type composeVolume struct {
	Type     string `json:"type"`
	Source   string `json:"source"`
	Target   string `json:"target"`
	ReadOnly bool   `json:"read_only"`
}

type composeResource struct {
	Environment string `json:"environment"`
}

type composeConfig struct {
	Secrets  map[string]composeResource `json:"secrets"`
	Configs  map[string]composeResource `json:"configs"`
	model    composeModel
	Services map[string]struct {
		Image   string          `json:"image"`
		Build   *struct{}       `json:"build"`
		Volumes []composeVolume `json:"volumes"`
		Scale   *int            `json:"scale"`
		Deploy  struct {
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
		return cfg, mapRemoteError(err)
	}
	if res.ExitCode != 0 || json.Unmarshal([]byte(res.Stdout), &cfg) != nil || cfg.Services == nil {
		return cfg, invalidComposeConfig()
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
		return mapRemoteError(err)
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
// Transfer affected paths as private file contents, since they may include secrets.
func (d *DockerComposeDriver) checkBindSources(ctx context.Context, target remote.Target, priv dockerPrivilege, ns ComposeNamespace, cfg composeConfig, stage string, output io.Writer) error {
	var paths strings.Builder
	unsafe := func() error {
		return validationError("spec.compose_yaml", "unsafe_bind_source", "unsafe host bind source in managed Compose project")
	}
	add := func(source string) error {
		source = strings.ReplaceAll(source, "$$", "$") // Compose escapes dollars when serializing the model.
		if !strings.HasPrefix(source, ns.WorkloadDir+"/") || path.Clean(source) != source || containsControlChar(source) || source == ns.ComposePath || source == ns.EnvPath {
			return unsafe()
		}
		paths.WriteString(source)
		paths.WriteByte('\n')
		return nil
	}
	for _, svc := range cfg.Services {
		for _, v := range svc.Volumes {
			// Read-only binds may create their source or expose writable submounts.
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
	if paths.Len() == 0 {
		return nil
	}
	if err := d.checkWorkloadMounts(ctx, target, priv.fileSudo, ns.WorkloadDir); err != nil {
		return err
	}
	if err := d.requireExecAndUploader(); err != nil {
		return err
	}
	manifest := path.Join(stage, "bind-paths")
	if err := d.uploadFile(ctx, target, manifest, strings.NewReader(paths.String())); err != nil {
		return err
	}
	checks := composeUserPathChecks
	sudo := priv.fileSudo || priv.dockerSudo
	if priv.isRoot || sudo {
		checks = pathChecks
	}
	script := checks + `
while IFS= read -r p; do
 check_dir "${p%/*}"
 [ ! -L "$p" ] || exit 1
 if [ -d "$p" ]; then check_dir "$p"; elif [ -e "$p" ]; then
  [ -f "$p" ] && [ "$(stat -c %h -- "$p")" = 1 ] || exit 1
  meta=$(stat -c '%u:%a' -- "$p")
  { [ "${meta%%:*}" = 0 ] || [ "${meta%%:*}" = "$(id -u)" ]; } && [ $((0${meta#*:} & 022)) -eq 0 ] || exit 1
 fi
done < ` + ShellQuote(manifest) + "\nprintf 'BIND_CHECK_OK\\n'"
	res, err := d.exec.Exec(ctx, target, cLocaleCompoundCmd(sudoPrefix(sudo)+"sh -c "+ShellQuote(script)))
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
		if strings.TrimSpace(res.Stdout) != "" {
			return commandFailedError("verify managed project is absent", 1, "")
		}
	}
	return nil
}
