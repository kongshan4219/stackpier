package driver_test

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/kongshan4219/stackpier/internal/apperr"
	"github.com/kongshan4219/stackpier/internal/remote"
	"github.com/kongshan4219/stackpier/internal/workload/driver"
)

const rvProject = "stackpier-blog"
const rvDir = "/opt/stackpier/workloads/blog"
const rvOld = rvProject + "_archive"
const rvCurrent = rvProject + "_data"
const rvExternal = "shared-media"
const rvForeign = rvProject + "_neighbor" // similar name, different project

type rvDef struct {
	Name     string `json:"name"`
	External bool   `json:"external,omitempty"`
}
type rvMount struct {
	Type   string `json:"type"`
	Source string `json:"source"`
	Target string `json:"target"`
}
type rvService struct {
	Image   string    `json:"image"`
	Volumes []rvMount `json:"volumes"`
}
type rvModel struct {
	Name     string               `json:"name"`
	Services map[string]rvService `json:"services"`
	Volumes  map[string]rvDef     `json:"volumes"`
}

// Use normalized JSON (valid Compose YAML): no interpolation or CLI necessary.
func rvRevision(t *testing.T, old bool) string {
	t.Helper()
	defs := map[string]rvDef{"data": {Name: rvCurrent}, "media": {Name: rvExternal, External: true}}
	if old {
		defs["archive"] = rvDef{Name: rvOld}
	}
	svc := rvService{Image: "example:v2"}
	if old {
		svc.Image = "example:v1"
	}
	for _, key := range []string{"data", "media", "archive"} {
		if _, ok := defs[key]; ok {
			svc.Volumes = append(svc.Volumes, rvMount{"volume", key, "/" + key})
		}
	}
	b, err := json.Marshal(rvModel{rvProject, map[string]rvService{"web": svc}, defs})
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

type rvFixture struct {
	files        map[string]string // candidate uploads, published YAML and resolved snapshots
	owners       map[string]string // synthetic daemon inventory; never derived from the Remove request
	running      bool
	project      *listedReplica      // actual attachments from the last resolved up model
	imageVolumes map[string][]string // Dockerfile VOLUME destinations by image
	retired      []string            // full IDs removed before up, never names or -v
	down         []string
	volumeQuery  []string
}

func (*rvFixture) FetchHostKey(context.Context, remote.Target) (string, error) {
	return "", fmt.Errorf("fixture: unexpected host-key request")
}

func (f *rvFixture) Upload(_ context.Context, _ remote.Target, p string, r io.Reader) error {
	b, e := io.ReadAll(r)
	if e == nil {
		f.files[p] = string(b)
	}
	return e
}

var rvProjectArgs = regexp.MustCompile(` --project-directory '([^']+)' -p '([^']+)'`)
var rvFile = regexp.MustCompile(` -f '([^']+)'`)
var rvSnapshot = regexp.MustCompile(` sh '([^']*/resolved\.json)'`)
var rvPublish = regexp.MustCompile(`install -m 0644 -T -- '([^']+/compose\.yaml)'`)

func (f *rvFixture) Exec(_ context.Context, _ remote.Target, cmd string) (remote.CommandResult, error) {
	var result remote.CommandResult
	switch {
	case isDockerProbeCmd(cmd):
		return formatDockerProbeOutput(dockerProbeSpec{uid: 0, dockerBin: true, directCompose: true, directInfoOK: true}), nil
	case isComposePathCheckCmd(cmd):
		_, exists := f.files[rvDir+"/compose.yaml"]
		result.Stdout = fmt.Sprintf("COMPOSE_FILE_EXISTS=%t\nENV_FILE_EXISTS=%t\n", exists, exists)
	case rvPublish.MatchString(cmd):
		src := rvPublish.FindStringSubmatch(cmd)[1]
		body, ok := f.files[src]
		if !ok {
			return result, fmt.Errorf("fixture: missing upload %s", src)
		}
		f.files[rvDir+"/compose.yaml"] = body
		f.files[rvDir+"/.env"] = f.files[strings.TrimSuffix(src, "compose.yaml")+"env"]
	case rvFile.MatchString(cmd):
		src := rvFile.FindStringSubmatch(cmd)[1]
		body := f.files[src]
		var m rvModel
		if err := json.Unmarshal([]byte(body), &m); err != nil {
			return result, fmt.Errorf("fixture model %s: %w", src, err)
		}
		switch {
		case strings.Contains(cmd, " config --format json"):
			result.Stdout = body
			if dest := rvSnapshot.FindStringSubmatch(cmd); dest != nil {
				f.files[dest[1]] = body
			}
		case strings.Contains(cmd, " up -d ") || strings.Contains(cmd, " up --no-start "):
			id := "a"
			if len(f.retired) != 0 {
				id = "b"
			}
			c := replica(id, "web", "False", true)
			args := rvProjectArgs.FindStringSubmatch(cmd)
			if args == nil {
				return result, fmt.Errorf("fixture: up missing project scope")
			}
			c.Config.Labels["com.docker.compose.project.working_dir"] = args[1]
			c.Config.Labels["com.docker.compose.project"] = args[2]
			var files []string
			for _, match := range rvFile.FindAllStringSubmatch(cmd, -1) {
				files = append(files, match[1])
			}
			c.Config.Labels["com.docker.compose.project.config_files"] = strings.Join(files, ",")
			c.State.Status = "running"
			c.Mounts = []replicaMount{}
			for _, mount := range m.Services["web"].Volumes {
				def := m.Volumes[mount.Source]
				if _, exists := f.owners[def.Name]; !exists {
					if def.External {
						return result, fmt.Errorf("fixture: missing external %s", def.Name)
					}
					f.owners[def.Name] = m.Name
				}
				c.Mounts = append(c.Mounts, replicaMount{Type: "volume", Name: def.Name, Destination: mount.Target, RW: true})
			}
			// Recreate inherits the previous source at an image VOLUME not
			// overridden by a direct declaration. A fresh create gets a new volume.
			for _, dst := range f.imageVolumes[m.Services["web"].Image] {
				at := func(m replicaMount) bool { return m.Destination == dst }
				if slices.ContainsFunc(c.Mounts, at) {
					continue
				}
				if f.project != nil {
					if i := slices.IndexFunc(f.project.Mounts, at); i >= 0 {
						c.Mounts = append(c.Mounts, f.project.Mounts[i])
						continue
					}
				}
				name := strings.Repeat("f", 64)
				f.owners[name] = ""
				c.Mounts = append(c.Mounts, replicaMount{Type: "volume", Name: name, Destination: dst, RW: true})
			}
			f.running, f.project = strings.Contains(cmd, " up -d "), &c
			if !f.running {
				c.State.Status = "created"
			}
		case strings.HasSuffix(cmd, " stop") && f.project != nil:
			f.running, f.project.State.Status = false, "exited"
		case strings.Contains(cmd, " down "):
			f.down = append(f.down, cmd[strings.LastIndex(cmd, " down ")+1:])
			f.running, f.project = false, nil
			if strings.Contains(cmd, " down -v ") {
				for _, def := range m.Volumes {
					if !def.External {
						delete(f.owners, def.Name)
					}
				}
			}
		default:
			return result, fmt.Errorf("fixture: unsupported model operation: %s", cmd)
		}
	case f.project != nil && strings.HasSuffix(cmd, "DOCKER_HOST='unix:///run/test-engine.sock' docker container stop -- '"+f.project.ID+"'"):
		f.running, f.project.State.Status = false, "exited"
	case f.project != nil && !f.running && strings.HasSuffix(cmd, "DOCKER_HOST='unix:///run/test-engine.sock' docker container rm -- '"+f.project.ID+"'"):
		f.retired = append(f.retired, f.project.ID)
		f.project = nil
	case strings.Contains(cmd, " ps -a --format json"):
		if f.project != nil {
			result.Stdout = fmt.Sprintf(`[{"Service":"web","State":%q,"Labels":"com.docker.compose.oneoff=False"}]`, f.project.State.Status)
		}
	case strings.Contains(cmd, "docker container inspect --format ") && f.project != nil && strings.HasSuffix(cmd, " -- '"+f.project.ID+"'"):
		out, err := renderProjectInspect(cmd, f.project.inspectedReplica)
		return remote.CommandResult{Stdout: out}, err
	case strings.HasSuffix(cmd, " --filter 'label=com.docker.compose.project="+rvProject+"'"):
		switch {
		case strings.Contains(cmd, " volume ls -q "):
			var names []string
			for n, p := range f.owners {
				if p == rvProject {
					names = append(names, n)
				}
			}
			slices.Sort(names)
			f.volumeQuery = names
			result.Stdout = strings.Join(names, "\n")
		case strings.Contains(cmd, " container ls -aq --no-trunc ") && f.project != nil:
			result.Stdout = f.project.ID
		case strings.Contains(cmd, " container ls -aq "), strings.Contains(cmd, " network ls -q "):
			if f.running {
				result.Stdout = "present"
			}
		default:
			return result, fmt.Errorf("fixture: unsupported project query %s", cmd)
		}
	case strings.HasSuffix(cmd, "rm -rf -- '"+rvDir+"'"):
		delete(f.files, rvDir+"/compose.yaml")
		delete(f.files, rvDir+"/.env")
	case strings.Contains(cmd, "/.owner-"), strings.HasPrefix(cmd, "LC_ALL=C rm -rf -- '/tmp/stackpier-stage-"), strings.HasSuffix(cmd, "mkdir -p -- '"+rvDir+"'"), strings.HasSuffix(cmd, "/proc/self/mountinfo"): // staging, directory and mount checks only
	default:
		return result, fmt.Errorf("fixture: unexpected command: %s", cmd)
	}
	return result, nil
}

// Model the caller's successful transaction: obtain IDs from the driver's
// post-action sample, not from model intent, the next update, or fixture IDs.
func rvRecordDeployment(t *testing.T, d *driver.DockerComposeDriver, ref *driver.WorkloadRef, task string) {
	t.Helper()
	ref.ComposeDeployTaskIDs = append(ref.ComposeDeployTaskIDs, task)
	sample, err := d.DeployedProjectVolumes(t.Context(), *ref, task)
	if err != nil || len(sample.ContainerIDs) != 1 {
		t.Fatalf("deployment %s: container ID sample=%v err=%v", task, sample.ContainerIDs, err)
	}
	ref.ComposeVolumeContainerIDs = slices.Clone(sample.ContainerIDs)
}

func TestM4ComposeRetiredVolume(t *testing.T) {
	for _, mode := range []string{"default_down", "explicit_purge"} {
		t.Run(mode, func(t *testing.T) {
			purge := mode == "explicit_purge"
			f := &rvFixture{files: map[string]string{}, owners: map[string]string{rvForeign: "neighbor", rvExternal: ""}}
			d := driver.NewDockerComposeDriver(f, f)
			ref := driver.WorkloadRef{Target: remote.Target{Username: "root"}, ComposeEngine: testComposeEngine(), ManagedRoot: "/opt/stackpier", Slug: "blog"}
			f.imageVolumes = map[string][]string{"example:v2": {"/archive"}}
			var published []driver.ComposeVolumeBinding
			for i := 0; i < 2; i++ {
				body := rvRevision(t, i == 0)
				want := []driver.ComposeVolumeUse{{LogicalName: "data", ActualName: rvCurrent}, {LogicalName: "media", ActualName: rvExternal, External: true}}
				if i == 0 {
					want = append([]driver.ComposeVolumeUse{{LogicalName: "archive", ActualName: rvOld}}, want...)
				}
				res, err := d.Deploy(t.Context(), driver.DeployComposeRequest{WorkloadRef: ref, TaskID: fmt.Sprintf("m4-v%d", i+1), DeployedRevision: i, DesiredState: driver.DesiredStateRunning, ComposeYAML: body, PrepareVolumes: assertVolumeJournal(t, want...),
					PreviousVolumeBindings: func(_ context.Context, engine driver.ComposeEngine, revision int) ([]driver.ComposeVolumeBinding, error) {
						if i != 1 || revision != 1 || engine != *ref.ComposeEngine {
							t.Fatal("evidence requested outside the published v1 deployment")
						}
						return published, nil
					},
					PublishedVolumeBindings: func(bindings []driver.ComposeVolumeBinding) { published = slices.Clone(bindings) },
				})
				if err != nil || res.ObservedState != driver.ObservedStateRunning || f.files[rvDir+"/compose.yaml"] != body || f.owners[rvOld] != rvProject || f.owners[rvCurrent] != rvProject {
					t.Fatalf("v%d setup: observed=%q err=%v inventory=%v", i+1, res.ObservedState, err, f.owners)
				}
				rvRecordDeployment(t, d, &ref, fmt.Sprintf("m4-v%d", i+1))
			}
			anon := strings.Repeat("f", 64)
			if len(f.retired) != 1 || len(f.down) != 0 || f.project == nil || !slices.Equal(f.project.Mounts, []replicaMount{
				{Type: "volume", Name: rvCurrent, Destination: "/data", RW: true},
				{Type: "volume", Name: rvExternal, Destination: "/media", RW: true},
				{Type: "volume", Name: anon, Destination: "/archive", RW: true},
			}) {
				t.Fatalf("v2 did not freshly create its declared and image mounts: retired=%v project=%+v", f.retired, f.project)
			}
			// The down fixture also answers global directory-reference checks;
			// give it the actual replica left by v2, not a synthetic v2 model.
			d = driver.NewDockerComposeDriver(removalHost(t, f, *f.project), f)
			err := d.Remove(t.Context(), driver.RemoveComposeRequest{ControlRequest: driver.ControlRequest{WorkloadRef: ref}, PurgeVolumes: purge})
			if purge {
				e := assertAppErr(t, err, http.StatusBadRequest, apperr.CodeValidationError)
				details, _ := e.Details.(map[string]any)
				if details["field"] != "purge_volumes" || !f.running || len(f.down) != 0 || f.files[rvDir+"/compose.yaml"] != rvRevision(t, false) {
					t.Fatalf("legacy purge did not reject before uninstall: %v, down=%v", e, f.down)
				}
			} else if err != nil || f.running || !slices.Equal(f.down, []string{"down --remove-orphans"}) {
				t.Fatalf("ordinary uninstall: err=%v down=%v running=%v", err, f.down, f.running)
			}
			for _, name := range []string{rvOld, rvCurrent, rvForeign, rvExternal, anon} {
				if _, present := f.owners[name]; !present {
					t.Errorf("volume %s should be preserved", name)
				}
			}
		})
	}
}

// A matching update must keep its ordinary Compose path. Later retiring a
// declared external does require a fresh create, including for stopped state.
func TestDeployRetiredExternalStopped(t *testing.T) {
	f := &rvFixture{files: map[string]string{}, owners: map[string]string{rvExternal: "neighbor"}}
	d := driver.NewDockerComposeDriver(f, f)
	req := driver.DeployComposeRequest{WorkloadRef: driver.WorkloadRef{Target: remote.Target{Username: "root"}, ComposeEngine: testComposeEngine(), ManagedRoot: "/opt/stackpier", Slug: "blog"},
		TaskID: "rv-v1", ComposeYAML: rvRevision(t, false),
		PrepareVolumes: func(context.Context, driver.ComposeEngine, []driver.ComposeVolumeUse) (func(context.Context) error, error) {
			return func(context.Context) error { return nil }, nil
		},
	}
	var published []driver.ComposeVolumeBinding
	req.PublishedVolumeBindings = func(b []driver.ComposeVolumeBinding) { published = slices.Clone(b) }
	if _, err := d.Deploy(t.Context(), req); err != nil {
		t.Fatal(err)
	}
	// No pinned containers (e.g. upgraded workload). This matching update
	// must still work without manufacturing ID evidence for v1.
	req.ComposeDeployTaskIDs = append(req.ComposeDeployTaskIDs, req.TaskID)
	req.DeployedRevision, req.TaskID = 1, "rv-same"
	req.PreviousVolumeBindings = func(context.Context, driver.ComposeEngine, int) ([]driver.ComposeVolumeBinding, error) {
		t.Fatal("matching update looked up old bindings")
		return nil, nil
	}
	if _, err := d.Deploy(t.Context(), req); err != nil || len(f.retired) != 0 {
		t.Fatalf("matching update: err=%v retired=%v", err, f.retired)
	}
	rvRecordDeployment(t, d, &req.WorkloadRef, req.TaskID)
	req.TaskID, req.DesiredState = "rv-v2", driver.DesiredStateStopped
	req.ComposeYAML = `{"name":"stackpier-blog","services":{"web":{"image":"replacement","volumes":[{"type":"volume","target":"/data","source":"data"}]}},"volumes":{"data":{"name":"stackpier-blog_data"}}}`
	req.PreviousVolumeBindings = func(context.Context, driver.ComposeEngine, int) ([]driver.ComposeVolumeBinding, error) {
		return published, nil
	}
	f.imageVolumes = map[string][]string{"replacement": {"/media"}}
	res, err := d.Deploy(t.Context(), req)
	if err != nil || res.ObservedState != driver.ObservedStateStopped || f.running || len(f.retired) != 1 || f.owners[rvExternal] != "neighbor" || f.project == nil || !slices.Contains(f.project.Mounts, replicaMount{Type: "volume", Name: strings.Repeat("f", 64), Destination: "/media", RW: true}) {
		t.Fatalf("stopped replacement inherited or lost external: err=%v state=%s project=%+v", err, res.ObservedState, f.project)
	}
}

// Even with a real v1 publication the exception is not a name allow-list,
// permission to retire foreign binds, or permission to publish a failed v2.
func TestDeployRetirementGuards(t *testing.T) {
	for _, scenario := range []string{"wrong name", "wrong target", "wrong mode", "missing prior mount", "unknown anonymous", "unexplained bind", "auto remove", "volumes from", "one-off", "wrong service", "copied source different container", "second replica lacks provenance", "project labels only", "wrong working directory", "failed task", "missing task evidence", "missing container receipt", "short container receipt", "unknown mount type", "unavailable receipt", "prepare failed", "pull failed", "rm left attachment", "up failed", "confirm failed"} {
		t.Run(scenario, func(t *testing.T) {
			f := &rvFixture{files: map[string]string{}, owners: map[string]string{rvExternal: "neighbor"}}
			ref := driver.WorkloadRef{Target: remote.Target{Username: "root"}, ComposeEngine: testComposeEngine(), ManagedRoot: "/opt/stackpier", Slug: "blog"}
			var prior []driver.ComposeVolumeBinding
			var prepares, publishes int
			req := driver.DeployComposeRequest{WorkloadRef: ref, TaskID: "rv-v1", ComposeYAML: rvRevision(t, true), Env: map[string]string{"REV": "one"},
				PrepareVolumes: func(context.Context, driver.ComposeEngine, []driver.ComposeVolumeUse) (func(context.Context) error, error) {
					prepares++
					if prepares == 2 && scenario == "prepare failed" {
						return nil, fmt.Errorf("journal unavailable")
					}
					return func(context.Context) error {
						if prepares == 2 && scenario == "confirm failed" {
							return fmt.Errorf("confirmation failed")
						}
						return nil
					}, nil
				},
				PublishedVolumeBindings: func(b []driver.ComposeVolumeBinding) { prior = slices.Clone(b); publishes++ },
			}
			d := driver.NewDockerComposeDriver(f, f)
			if _, err := d.Deploy(t.Context(), req); err != nil {
				t.Fatal(err)
			}
			oldYAML, oldEnv := req.ComposeYAML, f.files[rvDir+"/.env"]
			if oldEnv == "" || len(prior) != 3 || f.project == nil {
				t.Fatal("missing v1 state")
			}
			old := f.project
			rvRecordDeployment(t, d, &req.WorkloadRef, req.TaskID)
			switch scenario {
			case "wrong name":
				old.Mounts[2].Name = rvExternal
			case "wrong target":
				old.Mounts[2].Destination = "/unexpected"
			case "wrong mode":
				old.Mounts[2].RW = false
			case "missing prior mount":
				old.Mounts = old.Mounts[1:]
			case "unknown anonymous":
				old.Mounts = append(old.Mounts, replicaMount{Type: "volume", Name: strings.Repeat("c", 64), Destination: "/cache", RW: true})
			case "unexplained bind":
				old.Mounts = append(old.Mounts, replicaMount{Type: "bind", Source: "/private", Destination: "/private", RW: false})
			case "auto remove":
				old.HostConfig.AutoRemove = true
			case "volumes from":
				old.HostConfig.VolumesFrom = []string{"foreign:ro"}
			case "one-off":
				old.Config.Labels["com.docker.compose.oneoff"] = "True"
			case "wrong service":
				old.Config.Labels["com.docker.compose.service"] = "db"
			case "copied source different container":
				// Same working_dir, config_files, service, volume tuples, and even
				// the same short ID. This new container was never deployed by v1.
				replacement := *old
				replacement.ID = old.ID[:12] + strings.Repeat("d", 52)
				f.project, old = &replacement, &replacement
			case "project labels only":
				delete(old.Config.Labels, "com.docker.compose.project.working_dir")
				delete(old.Config.Labels, "com.docker.compose.project.config_files")
			case "wrong working directory":
				old.Config.Labels["com.docker.compose.project.working_dir"] = "/srv/foreign"
			case "failed task":
				old.Config.Labels["com.docker.compose.project.config_files"] = strings.ReplaceAll(old.Config.Labels["com.docker.compose.project.config_files"], "rv-v1", "failed")
			case "missing task evidence":
				req.ComposeDeployTaskIDs = nil
			case "missing container receipt":
				req.ComposeVolumeContainerIDs = nil
			case "short container receipt":
				req.ComposeVolumeContainerIDs[0] = req.ComposeVolumeContainerIDs[0][:12]
			case "unknown mount type":
				old.Mounts = append(old.Mounts, replicaMount{Type: "unknown", Destination: "/other"})
			case "unavailable receipt":
				prior = nil
			}
			var attemptedUp bool
			var retireCommands int
			host := &mockStreamRemote{customComposeConfig: true, execFn: func(ctx context.Context, target remote.Target, cmd string) (remote.CommandResult, error) {
				if strings.Contains(cmd, "docker container stop ") || strings.Contains(cmd, "docker container rm ") {
					retireCommands++
				}
				if scenario == "second replica lacks provenance" {
					id := strings.Repeat("c", 64)
					if strings.Contains(cmd, "docker container ls -aq --no-trunc") {
						return remote.CommandResult{Stdout: old.ID + "\n" + id}, nil
					}
					if strings.Contains(cmd, "docker container inspect") && strings.HasSuffix(cmd, " -- '"+id+"'") {
						other := replica("c", "web", "False", true)
						other.Config.Labels["com.docker.compose.project"] = rvProject
						other.Mounts = slices.Clone(old.Mounts)
						return remote.CommandResult{Stdout: projectInspect(t, cmd, other.inspectedReplica)}, nil
					}
				}
				switch {
				case strings.Contains(cmd, " -f '"+rvDir+"/compose.yaml'"):
					t.Fatal("deploy read the old model")
				case strings.Contains(cmd, " up "):
					attemptedUp = true
					if scenario == "up failed" {
						return remote.CommandResult{ExitCode: 1}, nil
					}
				case scenario == "pull failed" && strings.HasSuffix(cmd, " pull"):
					return remote.CommandResult{ExitCode: 1}, nil
				case scenario == "rm left attachment" && strings.Contains(cmd, "docker container rm"):
					return remote.CommandResult{}, nil
				}
				return f.Exec(ctx, target, cmd)
			}}
			req.TaskID, req.DeployedRevision, req.ComposeYAML, req.Env["REV"] = "rv-v2", 1, rvRevision(t, false), "two"
			req.PreviousVolumeBindings = func(context.Context, driver.ComposeEngine, int) ([]driver.ComposeVolumeBinding, error) {
				return prior, nil
			}
			req.PullBeforeUp = scenario == "pull failed"
			_, err := driver.NewDockerComposeDriver(struct{ remote.Executor }{host}, f).Deploy(t.Context(), req)
			if err == nil || publishes != 1 || f.files[rvDir+"/compose.yaml"] != oldYAML || f.files[rvDir+"/.env"] != oldEnv || attemptedUp != (scenario == "up failed" || scenario == "confirm failed") || f.owners[rvOld] != rvProject {
				t.Fatalf("failed v2 changed control files/evidence, attempted unsafe up or lost old volume: err=%v publishes=%d up=%t", err, publishes, attemptedUp)
			}
			stopped := scenario == "rm left attachment" || scenario == "up failed"
			late := stopped || scenario == "confirm failed"
			wantRetire, wantPrepares := 0, 1
			if late {
				wantRetire = 2
			} // one stop and one non-volume-removing rm
			if late || scenario == "pull failed" || scenario == "prepare failed" {
				wantPrepares = 2
			}
			if retireCommands != wantRetire || prepares != wantPrepares || f.running == stopped || len(f.down) != 0 || (!late && f.project != old) {
				t.Fatalf("v2 crossed a mutation boundary: retire commands=%d running=%t down=%v prepares=%d", retireCommands, f.running, f.down, prepares)
			}
		})
	}
}
