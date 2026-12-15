package workload

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"path"
	"slices"
	"strings"

	"github.com/compose-spec/compose-go/v2/dotenv"
	"github.com/compose-spec/compose-go/v2/loader"
	"github.com/compose-spec/compose-go/v2/template"
	"github.com/compose-spec/compose-go/v2/types"
	"github.com/kongshan4219/stackpier/internal/apperr"
	"github.com/kongshan4219/stackpier/internal/artifact"
	"github.com/kongshan4219/stackpier/internal/workload/driver"
)

func composeCommand(w Workload) *driver.ComposeCommand {
	if w.Type != TypeDockerCompose {
		return nil
	}
	return &driver.ComposeCommand{Known: w.Runtime.Compose, Pending: w.Runtime.PublishTask}
}

func composePath(base, rel string) (string, bool) {
	name := path.Join(base, rel)
	return name, rel != "" && !path.IsAbs(rel) && !strings.ContainsAny(rel, "\\:\r\n") && !strings.HasPrefix(rel, "~") && name != ".." && !strings.HasPrefix(name, "../")
}

// Parse in memory. In particular, never let a template import a manager
// file via include, extends, env_file or label_file. Paths are Linux paths
// even if the manager runs on Windows.
func (o *Operations) composePlan(ctx context.Context, w Workload, v artifact.Version) (*driver.ComposePlan, error) {
	var spec driver.ProjectProgram
	if err := json.Unmarshal(w.Spec, &spec); err != nil {
		return nil, err
	}
	file := spec.ComposeFile
	entries := entriesByPath(v.Entries)
	invalid := func(reason, rel string) error {
		return apperr.New(409, apperr.CodeConflict, "请检查 Compose 文件、构建来源及挂载路径", map[string]any{"reason": reason, "path": rel})
	}
	read := func(rel string) ([]byte, error) {
		src, err := o.workloads.templates.OpenSnapshot(w.TemplateID, v.Number, rel)
		if err != nil {
			return nil, err
		}
		defer src.Close()
		data, err := io.ReadAll(src)
		if err != nil || digest(string(data)) != entries[rel].SHA {
			return nil, invalid("snapshot_changed", rel)
		}
		return data, nil
	}
	raw, err := read(file)
	if err != nil {
		return nil, err
	}
	base := path.Dir(file)
	env := types.Mapping{}
	if rel := path.Join(base, ".env"); entries[rel].Type != "" {
		if entries[rel].Type != "file" {
			return nil, invalid("compose_config", rel)
		}
		content, e := read(rel)
		if e != nil {
			return nil, e
		}
		env, e = dotenv.UnmarshalBytesWithLookup(content, func(k string) (string, bool) { return "", false })
		if e != nil {
			return nil, invalid("compose_config", rel)
		}
	}
	maps.Copy(env, w.Env)
	project := driver.ManagedComposeProjectName(w.Slug)
	env["COMPOSE_PROJECT_NAME"] = project
	model, err := loader.LoadModelWithContext(ctx, types.ConfigDetails{ConfigFiles: []types.ConfigFile{{Filename: file, Content: raw}}, Environment: env}, func(opt *loader.Options) {
		opt.SetProjectName(project, true)
		opt.ResolvePaths = false
		opt.SkipInclude = true
		opt.SkipExtends = true
		opt.SkipResolveEnvironment = true
		opt.Interpolate.Substitute = func(s string, m template.Mapping) (string, error) {
			return template.SubstituteWithOptions(s, m, template.WithoutLogging)
		}
	})
	if err != nil || model["include"] != nil {
		return nil, invalid("compose_config", file)
	}
	p := &driver.ComposePlan{File: file, Builds: map[string]driver.ProjectBuild{}}
	services, _ := model["services"].(map[string]any)
	for _, name := range slices.Sorted(maps.Keys(services)) {
		svc, _ := services[name].(map[string]any)
		if !driver.ProjectServiceName.MatchString(name) || svc["extends"] != nil {
			return nil, invalid("compose_config", file)
		}
		if profiles, _ := svc["profiles"].([]any); len(profiles) > 0 && !slices.ContainsFunc(profiles, func(profile any) bool {
			return slices.Contains(strings.Split(env["COMPOSE_PROFILES"], ","), fmt.Sprint(profile)) || env["COMPOSE_PROFILES"] == "*"
		}) {
			continue
		}
		p.Services = append(p.Services, name)
		if b, ok := svc["build"].(map[string]any); ok {
			source, _ := b["context"].(string)
			if source == "" {
				source = "."
			}
			dir, valid := composePath(base, source)
			if !valid || dir != "." && entries[dir].Type != "directory" || b["additional_contexts"] != nil {
				return nil, invalid("invalid_build_context", file)
			}
			dockerfile := ""
			if b["dockerfile_inline"] == nil {
				df, _ := b["dockerfile"].(string)
				if df == "" {
					df = "Dockerfile"
				}
				dockerfile, valid = composePath(dir, df)
				if !valid || entries[dockerfile].Type != "file" {
					return nil, invalid("invalid_dockerfile", file)
				}
			}
			p.Builds[name] = driver.ProjectBuild{Context: dir, Dockerfile: dockerfile}
		}
		volumes, _ := svc["volumes"].([]any)
		for _, value := range volumes {
			m, _ := value.(map[string]any)
			if m["type"] != "bind" {
				continue
			}
			src, _ := m["source"].(string)
			dst, _ := m["target"].(string)
			bind, _ := m["bind"].(map[string]any)
			b := driver.ProjectBind{Service: name, Source: src, Target: dst, External: path.IsAbs(src), Create: bind["create_host_path"] == true}
			b.ReadOnly = m["read_only"] == true
			if b.External {
				b.Source = path.Clean(src)
				b.Create = false
			} else {
				rel, ok := composePath(base, src)
				if !ok {
					return nil, invalid("invalid_bind", file)
				}
				b.Source = rel
				b.Managed = rel == "." || entries[top(rel)].Type != ""
				if rel != "." && b.Managed && entries[rel].Type == "" {
					return nil, invalid("invalid_bind", rel)
				}
			}
			p.Binds = append(p.Binds, b)
		}
	}
	if len(p.Services) == 0 {
		return nil, invalid("compose_config", file)
	}
	return p, nil
}

func (p *syncPlan) composeScope(site *driver.ComposeSite) error {
	if site == nil || site.Engine.ID == "" || site.Engine.Endpoint == "" {
		return apperr.New(422, apperr.CodeDockerUnavailable, "无法核实 Docker Engine", nil)
	}
	prefix := fmt.Sprintf("%d/", p.Preview.Target)
	p.Scope[prefix+"engine/docker"] = objectHash(site.Engine)
	for _, rel := range site.Create {
		p.Preview.Create = append(p.Preview.Create, rel)
		p.Scope[prefix+"create/"+rel] = digest(rel)
	}
	p.Compose.Create = site.Create
	for _, s := range site.Services {
		if slices.Contains(p.Compose.Services, s.Service) {
			continue
		}
		for _, c := range s.Containers {
			p.Preview.Removed = append(p.Preview.Removed, driver.RemovedContainer{Service: s.Service, Name: c.Name})
			p.Compose.Remove = append(p.Compose.Remove, c.ID)
			p.Scope[prefix+"remove/"+c.Name] = digest(s.Service + "/" + c.ID)
		}
	}
	return nil
}
