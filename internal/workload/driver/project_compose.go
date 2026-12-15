package driver

import (
	"context"
	_ "embed"
	"path"
	"regexp"
	"strings"
)

//go:embed project_compose.py
var composeProjectScript string

var ProjectServiceName = regexp.MustCompile(`^[a-zA-Z0-9_][a-zA-Z0-9_.-]*$`)

// Only path and ownership decisions cross the preview channel. The Compose
// document, env files and build inputs stay on the manager until admission.
type ComposePlan struct {
	File     string
	Services []string
	Builds   map[string]ProjectBuild
	Binds    []ProjectBind
	Create   []string
	Remove   []string
}
type ProjectBuild struct{ Context, Dockerfile string }
type ProjectBind struct {
	ReadOnly                  bool
	Service, Target, Source   string
	External, Managed, Create bool
}
type ComposeCommand struct {
	Volumes   []ComposeVolumeUse
	Engine    ComposeEngine
	Known     ComposeProof
	Pending   string
	Candidate *ComposePlan
	Wait      int
	Filter    string
}
type ComposeProof struct {
	File                               string
	MountSHA                           string
	Services, Completed, IDs, Networks []string
}
type ComposeSite struct {
	Engine   ComposeEngine
	Images   map[string]string
	Volumes  []ComposeVolumeUse
	Mounts   []VolumeMount
	Proof    ComposeProof
	Create   []string
	Services []ProjectService
}
type RemovedContainer struct {
	Service string `json:"service"`
	Name    string `json:"container"`
}
type ProjectService struct {
	Service    string             `json:"service"`
	Containers []ProjectContainer `json:"containers"`
}
type ProjectContainer struct {
	ID        string  `json:"id,omitempty"`
	Image     string  `json:"image,omitempty"`
	Name      string  `json:"name"`
	State     string  `json:"state"`
	Health    *string `json:"health"`
	Exit      *int    `json:"exit_code"`
	Completed bool    `json:"completed,omitempty"`
}

// PrecheckProjectRemoval excludes only the containers proved to belong to
// this project. Local volume options and other containers remain in scope.
func (d *DockerComposeDriver) PrecheckProjectRemoval(ctx context.Context, ref WorkloadRef, site Site) error {
	ns, err := ValidateComposeNamespace(ref.ManagedRoot, ref.Slug, ref.ProjectName, ref.WorkloadDir)
	if err != nil {
		return err
	}
	if site.Compose == nil || ref.ComposeEngine == nil || ref.ComposeEngine.ID == "" {
		return directoryReferencesUnknown()
	}
	sudo := ref.Target.UseSudo && ref.Target.Username != "root"
	priv := dockerPrivilege{engine: *ref.ComposeEngine, dockerSudo: sudo, fileSudo: sudo, isRoot: ref.Target.Username == "root"}
	volumes := map[string]bool{}
	for _, m := range site.Compose.Mounts {
		volumes[m.Name] = true
	}
	return d.checkDirectoryInventoryWithScope(ctx, ref.Target, priv, []string{ns.WorkloadDir}, volumes, "", true, site.Compose.Proof.IDs...)
}

// CheckProjectRemoval inspects attached volumes before down and all surviving
// Engine references after down, before deleting a single file.
// A retained runtime data subtree is deliberately outside the deletion set.
func (d *DockerComposeDriver) CheckProjectRemoval(ctx context.Context, ref WorkloadRef, site Site, full, afterDown bool) error {
	return d.checkRemovalPaths(ctx, ref, site, full, afterDown, nil)
}

// CheckRetainedRemoval checks the original deletion set after a lost
// keep-data receipt, when the manifest is already gone.
func (d *DockerComposeDriver) CheckRetainedRemoval(ctx context.Context, ref WorkloadRef, managed []string) error {
	return d.checkRemovalPaths(ctx, ref, Site{}, false, true, managed)
}

func (d *DockerComposeDriver) checkRemovalPaths(ctx context.Context, ref WorkloadRef, site Site, full, afterDown bool, managed []string) error {
	ns, err := ValidateComposeNamespace(ref.ManagedRoot, ref.Slug, ref.ProjectName, ref.WorkloadDir)
	if err != nil {
		return err
	}
	if ref.ComposeEngine == nil || ref.ComposeEngine.ID == "" || ref.ComposeEngine.Endpoint == "" {
		return directoryReferencesUnknown()
	}
	sudo := ref.Target.UseSudo && ref.Target.Username != "root"
	priv := dockerPrivilege{engine: *ref.ComposeEngine, dockerSudo: sudo, fileSudo: sudo, isRoot: ref.Target.Username == "root"}
	paths := []string{ns.WorkloadDir}
	if !full {
		paths = []string{path.Join(ns.WorkloadDir, "state"), path.Join(ns.WorkloadDir, ".env")}
		add := func(rel string) {
			name, _, _ := strings.Cut(rel, "/")
			paths = append(paths, path.Join(ns.WorkloadDir, "project", name))
		}
		for _, name := range managed {
			add(name)
		}
		if site.Manifest != nil {
			for _, e := range site.Manifest.Entries {
				if !strings.Contains(e.Path, "/") {
					add(e.Path)
				}
			}
		}
		if site.Plan != nil {
			for _, e := range site.Plan.Ops {
				add(e.Path)
			}
		}
	}
	volumes := map[string]bool{}
	project := ns.ProjectName
	if !afterDown {
		project = ""
		if site.Compose == nil {
			return directoryReferencesUnknown()
		}
		for _, m := range site.Compose.Mounts {
			volumes[m.Name] = true
		}
		if len(volumes) == 0 {
			return nil
		}
	}
	return d.checkDirectoryInventoryForPaths(ctx, ref.Target, priv, paths, volumes, project)
}
