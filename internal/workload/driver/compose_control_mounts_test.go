package driver_test

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"text/template"

	"github.com/kongshan4219/stackpier/internal/remote"
	"github.com/kongshan4219/stackpier/internal/workload/driver"
)

const controlDir = "/opt/stackpier/workloads/web"
const controlProject = "stackpier-web"
const directModel = `{"services":{"web":{"image":"example","volumes_from":["db"],"volumes":[{"type":"bind","source":"` + controlDir + `/private$$","target":"/data/","read_only":true},{"type":"volume","source":"media","target":"/media"},{"type":"volume","target":"/anonymous"}],"secrets":[{"source":"key"}]},"db":{"image":"example"}},"secrets":{"key":{"file":"/other/file"}},"volumes":{"media":{"name":"custom-media"}}}`

// Fields used by Docker CLI's typed container.InspectResponse. Its embedded
// ContainerJSONBase.ID is named ID in Go, Id only on the JSON wire. Execute
// the production template on this typed fixture, not a raw JSON map.
type inspectedReplica struct {
	ID         string `json:"Id"`
	State      struct{ Status string }
	Mounts     []replicaMount
	HostConfig struct {
		VolumesFrom []string
		Mounts      []struct{ Type, Source, Target string }
	}
}
type replicaMount struct {
	Type, Source, Destination, Name string
	RW                              bool
}
type listedReplica struct {
	inspectedReplica
	service, oneoff string
	hash            bool
}

func replica(id, service, oneoff string, hash bool) listedReplica {
	r := listedReplica{service: service, oneoff: oneoff, hash: hash}
	r.ID = strings.Repeat(id, 64)
	r.State.Status = "exited"
	// Compose can reuse a prior anonymous volume by its Engine name when recreating a container.
	retained := strings.Repeat(id+"0", 32)
	r.HostConfig.Mounts = []struct{ Type, Source, Target string }{{"volume", retained, "/anonymous"}}
	r.HostConfig.VolumesFrom = []string{"stackpier-web-db-1"}
	r.Mounts = []replicaMount{
		{Type: "bind", Source: controlDir + "/private$", Destination: "/data"},
		{Type: "volume", Name: "custom-media", Source: "/var/lib/docker/volumes/custom-media/_data", Destination: "/media", RW: true},
		{Type: "volume", Name: retained, Destination: "/anonymous", RW: true},
		{Type: "volume", Name: "inherited", Destination: "/inherited", RW: true},
		{Type: "bind", Source: "/other/file", Destination: "/run/secrets/key"},
		{Type: "tmpfs", Destination: "/cache", RW: true},
	}
	return r
}
func projectInspect(t *testing.T, cmd string, r inspectedReplica) string {
	t.Helper()
	_, format, ok := strings.Cut(cmd, "--format '")
	if !ok {
		t.Fatal("expected limited inspect projection")
	}
	format, _, _ = strings.Cut(format, "'")
	encode := func(v any) (string, error) { b, err := json.Marshal(v); return string(b), err }
	tmpl, err := template.New("inspect").Funcs(template.FuncMap{"json": encode}).Parse(format)
	if err != nil {
		t.Fatal(err)
	}
	var b bytes.Buffer
	if err := tmpl.Execute(&b, r); err != nil {
		t.Fatal(err)
	}
	return b.String()
}

func TestM41ComposeControlMountDrift(t *testing.T) {
	for _, action := range []string{"start", "restart", "stop"} {
		for _, scenario := range []string{"matching direct and implicit", "bind source", "target", "mode", "volume name", "type", "no direct bindings", "no config hash", "already running", "zero replicas", "missing physical name", "invalid direct target", "list failure", "inspect failure"} {
			if action == "stop" && scenario != "bind source" {
				continue
			}
			t.Run(action+"/"+scenario, func(t *testing.T) {
				model := directModel
				rs := []listedReplica{replica("a", "web", "False", true), replica("b", "web", "False", true), replica("c", "retired", "False", true), replica("d", "web", "True", true), replica("e", "web", "", true), replica("f", "db", "False", true)}
				// Neither old services, unmarked/oneoff containers, nor services with no
				// direct bindings should block the requested project action.
				for i := 2; i < len(rs); i++ {
					rs[i].Mounts = nil
				}
				second := &rs[1]
				allow := false
				enumerate := action != "stop"
				switch scenario {
				case "matching direct and implicit":
					allow = true
				case "bind source":
					second.Mounts[0].Source = controlDir + "/different"
					allow = action == "stop"
				case "target":
					second.Mounts[0].Destination = "/other"
				case "mode":
					second.Mounts[0].RW = true
				case "volume name":
					second.Mounts[1].Name = "different-media"
				case "type":
					second.Mounts[0].Type = "volume"
				case "missing physical name", "invalid direct target":
					model = `{"services":{"web":{"image":"example","volumes":[{"type":"volume","source":"media","target":"/media"}]}},"volumes":{"media":{}}}`
					if scenario == "invalid direct target" {
						model = strings.Replace(model, `"/media"`, `"relative"`, 1)
						model = strings.Replace(model, `"media":{}`, `"media":{"name":"custom-media"}`, 1)
					}
				case "no direct bindings":
					model = `{"services":{"web":{"image":"example","volumes_from":["db"],"volumes":[{"type":"volume","target":"/anonymous"},{"type":"tmpfs","target":"/cache"}],"secrets":[{"source":"key"}]},"db":{"image":"db"}},"secrets":{"key":{"file":"/outside/file"}}}`
					allow = true
					enumerate = false
				case "no config hash":
					second.hash = false
					second.Mounts[0].Source = "/outside"
					allow = action == "restart"
				case "already running":
					second.State.Status = "running"
					second.Mounts[0].Source = "/outside"
					allow = action == "start"
				case "zero replicas":
					model = strings.Replace(model, `"volumes_from":`, `"deploy":{"replicas":0},"volumes_from":`, 1)
					second.Mounts[0].Source = "/outside"
					allow = action == "start"
					enumerate = action != "start"
				}
				var actions, lists int
				var checkedSecond bool
				var log bytes.Buffer
				host := &mockStreamRemote{customComposeConfig: true, execFn: func(_ context.Context, _ remote.Target, cmd string) (remote.CommandResult, error) {
					if strings.Contains(cmd, "private$") {
						t.Fatal("bind source in argv")
					}
					var r remote.CommandResult
					switch {
					case isDockerProbeCmd(cmd):
						return formatDockerProbeOutput(dockerProbeSpec{uid: 0, directCompose: true, directInfoOK: true}), nil
					case isComposePathCheckCmd(cmd):
						r.Stdout = "COMPOSE_FILE_EXISTS=true\nENV_FILE_EXISTS=true\n"
					case strings.Contains(cmd, " config --format json"):
						r.Stdout = model
					case strings.Contains(cmd, "BIND_CHECK_OK"):
						r.Stdout = "BIND_CHECK_OK"
					case strings.Contains(cmd, "docker container ls"):
						lists++
						if !strings.Contains(cmd, "DOCKER_HOST='unix:///run/test-engine.sock'") || !strings.Contains(cmd, "label=com.docker.compose.project="+controlProject) || !strings.Contains(cmd, "-aq --no-trunc") {
							t.Fatal("list scope or endpoint incorrect")
						}
						if scenario == "list failure" {
							r.ExitCode = 1
							break
						}
						for _, c := range rs {
							if strings.Contains(cmd, "label=com.docker.compose.service=") && !strings.Contains(cmd, "label=com.docker.compose.service="+c.service+"'") {
								continue
							}
							if strings.Contains(cmd, "label=com.docker.compose.oneoff=False") && c.oneoff != "False" {
								continue
							}
							if strings.Contains(cmd, "label=com.docker.compose.config-hash") && !c.hash {
								continue
							}
							r.Stdout += c.ID + "\n"
						}
					case strings.Contains(cmd, "docker container inspect"):
						if !strings.Contains(cmd, "DOCKER_HOST='unix:///run/test-engine.sock'") {
							t.Fatal("unbound inspect")
						}
						for i, c := range rs {
							if !strings.Contains(cmd, c.ID) {
								continue
							}
							if i > 1 || action == "restart" && !c.hash {
								t.Fatalf("inspected non-target replica %d", i)
							}
							if i == 1 {
								checkedSecond = true
								if scenario == "inspect failure" {
									r.ExitCode = 1
									break
								}
							}
							r.Stdout = projectInspect(t, cmd, c.inspectedReplica)
						}
					case strings.Contains(cmd, " ps -a --format json"):
						state := "running"
						if action == "stop" {
							state = "exited"
						}
						r.Stdout = fmt.Sprintf(`[{"Service":"web","State":%q,"Labels":"com.docker.compose.oneoff=False"},{"Service":"db","State":%q,"Labels":"com.docker.compose.oneoff=False"}]`, state, state)
					case strings.HasSuffix(cmd, " "+action):
						actions++
						if !strings.Contains(cmd, "docker compose --project-directory '"+controlDir+"' -p '"+controlProject+"'") || !strings.Contains(cmd, "/resolved.json'") {
							t.Fatal("lost project-level action")
						}
					case strings.Contains(cmd, "docker container start"), strings.Contains(cmd, "docker container restart"), strings.Contains(cmd, "docker image inspect"), strings.Contains(cmd, "docker volume inspect"):
						t.Fatal("unexpected action or out-of-scope inspection")
					}
					return r, nil
				}}
				d := driver.NewDockerComposeDriver(host, nil)
				run := d.Start
				if action == "restart" {
					run = d.Restart
				}
				if action == "stop" {
					run = d.Stop
				}
				state, err := run(t.Context(), driver.ControlRequest{WorkloadRef: driver.WorkloadRef{ComposeEngine: testComposeEngine(), Target: rootTarget(), ManagedRoot: "/opt/stackpier", Slug: "web"}, Output: &log})
				if strings.Contains(log.String()+fmt.Sprint(err), "private$") {
					t.Fatal("bind source exposed")
				}
				if !allow && (err == nil || actions != 0) {
					t.Fatalf("%s: want rejection before action, err=%v actions=%d", scenario, err, actions)
				}
				if allow {
					want := "running"
					if action == "stop" {
						want = "stopped"
					}
					if err != nil || actions != 1 || state != want {
						t.Fatalf("want original project action; state=%q err=%v actions=%d", state, err, actions)
					}
				}
				if (lists > 0) != enumerate {
					t.Fatalf("enumerated=%v want %v", lists > 0, enumerate)
				}
				if !allow && scenario != "list failure" && scenario != "missing physical name" && scenario != "invalid direct target" && !checkedSecond {
					t.Fatal("failed before inspecting second replica")
				}
			})
		}
	}
}
