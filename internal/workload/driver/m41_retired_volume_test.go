package driver_test

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"regexp"
	"slices"
	"strings"
	"testing"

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
	svc := rvService{Image: "example:fixture"}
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
	files       map[string]string // candidate uploads, published YAML and resolved snapshots
	owners      map[string]string // synthetic daemon inventory; never derived from the Remove request
	running     bool
	project     *listedReplica // actual attachments from the last resolved up model
	down        []string
	volumeQuery []string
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
		case strings.Contains(cmd, " up -d "):
			c := replica("a", "web", "False", true)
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
			f.running, f.project = true, &c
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
	case strings.Contains(cmd, " ps -a --format json"):
		if f.running {
			result.Stdout = `[{"Service":"web","State":"running","Labels":"com.docker.compose.oneoff=False"}]`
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
	case strings.Contains(cmd, "/.owner-"), strings.HasPrefix(cmd, "LC_ALL=C rm -rf -- '/tmp/stackpier-stage-"), strings.HasSuffix(cmd, "mkdir -p -- '"+rvDir+"'"), strings.HasSuffix(cmd, "/proc/self/mountinfo"): // staging, directory and mount checks only
	default:
		return result, fmt.Errorf("fixture: unexpected command: %s", cmd)
	}
	return result, nil
}
func TestM41ComposeRetiredVolume(t *testing.T) {
	for _, mode := range []string{"default_down", "explicit_purge"} {
		t.Run(mode, func(t *testing.T) {
			purge := mode == "explicit_purge"
			f := &rvFixture{files: map[string]string{}, owners: map[string]string{rvForeign: "neighbor", rvExternal: ""}}
			d := driver.NewDockerComposeDriver(f, f)
			ref := driver.WorkloadRef{ComposeEngine: testComposeEngine(), ManagedRoot: "/opt/stackpier", Slug: "blog"}
			for i := 0; i < 2; i++ {
				body := rvRevision(t, i == 0)
				want := []driver.ComposeVolumeUse{{LogicalName: "data", ActualName: rvCurrent}, {LogicalName: "media", ActualName: rvExternal, External: true}}
				if i == 0 {
					want = append([]driver.ComposeVolumeUse{{LogicalName: "archive", ActualName: rvOld}}, want...)
				}
				res, err := d.Deploy(t.Context(), driver.DeployComposeRequest{WorkloadRef: ref, TaskID: fmt.Sprintf("m41-v%d", i+1), DeployedRevision: i, DesiredState: driver.DesiredStateRunning, ComposeYAML: body, PrepareVolumes: assertVolumeJournal(t, want...)})
				if err != nil || res.ObservedState != driver.ObservedStateRunning || f.files[rvDir+"/compose.yaml"] != body || f.owners[rvOld] != rvProject || f.owners[rvCurrent] != rvProject {
					t.Fatalf("v%d setup: observed=%q err=%v inventory=%v", i+1, res.ObservedState, err, f.owners)
				}
			}
			err := d.Remove(t.Context(), driver.RemoveComposeRequest{ControlRequest: driver.ControlRequest{WorkloadRef: ref}, PurgeVolumes: purge})
			t.Logf("down=%v post-down project volume query=%v", f.down, f.volumeQuery)
			if len(f.down) != 1 || f.running {
				t.Fatalf("down not completed: %v running=%v err=%v", f.down, f.running, err)
			}
			t.Run("remove_result", func(t *testing.T) {
				if err != nil {
					t.Fatalf("Remove: %v", err)
				}
			})
			for _, v := range []struct {
				label, name string
				want        bool
			}{{"retired_managed", rvOld, !purge}, {"current_managed", rvCurrent, !purge}, {"third_party", rvForeign, true}, {"external", rvExternal, true}} {
				t.Run(v.label, func(t *testing.T) {
					_, exists := f.owners[v.name]
					if exists != v.want {
						t.Fatalf("volume %s: present=%t, want %t", v.name, exists, v.want)
					}
				})
			}
		})
	}
}
