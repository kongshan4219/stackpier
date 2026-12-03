package driver_test

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"strings"
	"testing"
	"text/template"

	"github.com/kongshan4219/stackpier/internal/remote"
	"github.com/kongshan4219/stackpier/internal/workload/driver"
)

const controlDir = "/opt/stackpier/workloads/web"
const controlProject = "stackpier-web"
const directModel = `{"services":{"web":{"image":"example","volumes":[{"type":"bind","source":"` + controlDir + `/private$$","target":"/data/","read_only":true},{"type":"volume","source":"media","target":"/media"}],
"secrets":[{"source":"key"}],"configs":[{"source":"settings","target":"etc/settings$$"},{"source":"settings","target":"/run/secrets/key"},{"source":"settings","target":"/media"},{"source":"inline"}]},"db":{"image":"example"}},
"secrets":{"key":{"file":"/other/file"}},"configs":{"settings":{"file":"/other/config$$"},"inline":{"content":"value"}},"volumes":{"media":{"name":"custom-media","external":true}}}`

// Fields used by Docker CLI's typed container.InspectResponse. Its embedded
// ContainerJSONBase.ID is named ID in Go, Id only on the JSON wire. Execute
// the production template on this typed fixture, not a raw JSON map.
type inspectedReplica struct {
	ID         string `json:"Id"`
	State      struct{ Status string }
	Mounts     []replicaMount
	Config     struct{ Labels map[string]string }
	HostConfig struct {
		VolumesFrom []string
		AutoRemove  bool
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
	r.Config.Labels = map[string]string{"com.docker.compose.service": service, "com.docker.compose.oneoff": oneoff}
	r.Mounts = []replicaMount{
		{Type: "bind", Source: controlDir + "/private$", Destination: "/data"},
		{Type: "volume", Name: "custom-media", Source: "/var/lib/docker/volumes/custom-media/_data", Destination: "/media", RW: true},
		{Type: "bind", Source: "/other/file", Destination: "/run/secrets/key"},
		{Type: "tmpfs", Destination: "/cache", RW: true},
	}
	return r
}
func projectInspect(t *testing.T, cmd string, r inspectedReplica) string {
	t.Helper()
	out, err := renderProjectInspect(cmd, r)
	if err != nil {
		t.Fatal(err)
	}
	return out
}

func renderProjectInspect(cmd string, r inspectedReplica) (string, error) {
	_, format, ok := strings.Cut(cmd, "--format '")
	if !ok {
		return "", fmt.Errorf("expected limited inspect projection")
	}
	format, _, _ = strings.Cut(format, "'")
	encode := func(v any) (string, error) { b, err := json.Marshal(v); return string(b), err }
	tmpl, err := template.New("inspect").Funcs(template.FuncMap{"json": encode}).Parse(format)
	if err != nil {
		return "", err
	}
	var b bytes.Buffer
	err = tmpl.Execute(&b, r)
	return b.String(), err
}

// Keep the published model and inspect response fixed across actions. Only the
// backing file changes. Run the driver's metadata check on local fixture files.
func TestComposeControlFileIdentityDrift(t *testing.T) {
	sh, err := exec.LookPath("sh")
	if err != nil {
		t.Skip("requires POSIX sh")
	}
	for _, action := range []string{"start", "restart"} {
		for _, tc := range []struct {
			kind, control string
			link          func(string, string) error
		}{
			{"secrets", ".env", os.Link}, {"configs", "compose.yaml", os.Link},
			{"secrets", "compose.yaml", os.Symlink}, {"configs", ".env", os.Symlink},
		} {
			t.Run(action+"/"+tc.kind+"/"+tc.control, func(t *testing.T) {
				dir := t.TempDir()
				const name = "private-resource$"
				file := filepath.Join(dir, name)
				for _, f := range []string{name, ".env", "compose.yaml"} {
					if err := os.WriteFile(filepath.Join(dir, f), []byte("fixture"), 0600); err != nil {
						t.Fatal(err)
					}
				}
				if err := os.WriteFile(filepath.Join(dir, "mountinfo"), []byte("21 20 8:1 / / rw - ext4 /dev/root rw\n"), 0600); err != nil {
					t.Fatal(err)
				}
				const source = controlDir + "/" + name
				model := fmt.Sprintf(`{"services":{"web":{"image":"example",%[1]q:[{"source":"key","target":"/key"}]}},%[1]q:{"key":{"file":%[2]q}}}`, tc.kind, source+"$")
				c := replica("a", "web", "False", true)
				if action == "restart" {
					c.State.Status = "running"
				}
				c.Mounts = []replicaMount{{Type: "bind", Source: source, Destination: "/key"}}
				actions := 0
				host := &mockStreamRemote{customComposeConfig: true}
				host.execFn = func(_ context.Context, _ remote.Target, cmd string) (remote.CommandResult, error) {
					var r remote.CommandResult
					if strings.Contains(cmd, name) {
						t.Fatal("private resource path in argv")
					}
					switch {
					case isDockerProbeCmd(cmd):
						return formatDockerProbeOutput(dockerProbeSpec{uid: 0, directCompose: true, directInfoOK: true}), nil
					case isComposePathCheckCmd(cmd):
						r.Stdout = "COMPOSE_FILE_EXISTS=true\nENV_FILE_EXISTS=true\n"
					case strings.Contains(cmd, " config --format json"):
						r.Stdout = model
					case strings.Contains(cmd, "docker container ls"):
						r.Stdout = c.ID
					case strings.Contains(cmd, "docker container inspect"):
						r.Stdout = projectInspect(t, cmd, c.inspectedReplica)
					case strings.HasSuffix(cmd, "/candidate-path'"):
						if len(host.uploads) == 0 {
							t.Fatal("missing path manifest")
						}
						u := host.uploads[len(host.uploads)-1]
						if !strings.HasSuffix(cmd, driver.ShellQuote(u.Path)) || string(u.Content) != source+"\n" {
							t.Fatal("identity check did not select the mounted source")
						}
						// Map this action's published root and private manifest into the fixture.
						script := strings.NewReplacer(driver.ShellQuote(controlDir), `"$PWD"`, path.Dir(u.Path)+"/", "./", "/proc/self/mountinfo", "mountinfo").Replace(cmd)
						shell := exec.Command(sh, "-c", `IFS= read -r p; printf '%s/%s\n' "$PWD" "${p##*/}" > candidate-path; `+script)
						shell.Stdin = bytes.NewReader(u.Content)
						shell.Dir = dir
						out, err := shell.Output()
						if exit, ok := err.(*exec.ExitError); ok {
							r.ExitCode = exit.ExitCode()
						} else if err != nil {
							t.Fatal(err)
						}
						r.Stdout = string(out)
					case strings.HasSuffix(cmd, " "+action):
						actions++
					case strings.Contains(cmd, " ps -a --format json"):
						r.Stdout = `[{"Service":"web","State":"running","Labels":"com.docker.compose.oneoff=False"}]`
					}
					return r, nil
				}
				d := driver.NewDockerComposeDriver(host, nil)
				run := d.Start
				if action == "restart" {
					run = d.Restart
				}
				req := driver.ControlRequest{WorkloadRef: driver.WorkloadRef{ComposeEngine: testComposeEngine(), Target: rootTarget(), ManagedRoot: "/opt/stackpier", Slug: "web"}}
				if state, err := run(t.Context(), req); err != nil || state != "running" || actions != 1 {
					t.Fatalf("regular file: state=%q actions=%d err=%v", state, actions, err)
				}
				if copies, err := filepath.Glob(filepath.Join(dir, "input-*")); err != nil || len(copies) != 0 {
					t.Fatal("regular resource was copied instead of checking metadata")
				}
				if err := os.Remove(file); err != nil {
					t.Fatal(err)
				}
				if err := tc.link(filepath.Join(dir, tc.control), file); err != nil {
					t.Skipf("cannot create fixture link: %v", err)
				}
				if _, err := run(t.Context(), req); err == nil || actions != 1 {
					t.Fatalf("control file alias: actions=%d err=%v", actions, err)
				}
			})
		}
	}
}

func TestM41ComposeControlMountDrift(t *testing.T) {
	scenarios := []string{"matching direct and non-volume extras", "unused managed declaration", "unselected managed service", "volumes_from service", "volumes_from container", "previous volumes_from", "retained anonymous", "same external name elsewhere", "bind source", "target", "mode", "volume name", "type", "no direct bindings", "no config hash", "already running", "zero replicas", "missing physical name", "invalid direct target", "matching managed name", "drifted managed name", "conflicting volume roles", "list failure", "inspect failure"}
	for _, resource := range []string{"secret", "config"} {
		for _, drift := range []string{"writable", "source", "target", "type", "missing"} {
			scenarios = append(scenarios, resource+" "+drift)
		}
	}
	for _, action := range []string{"start", "restart", "stop"} {
		for _, scenario := range scenarios {
			if action == "stop" && scenario != "bind source" && scenario != "secret writable" {
				continue
			}
			t.Run(action+"/"+scenario, func(t *testing.T) {
				model := directModel
				rs := []listedReplica{replica("a", "web", "False", true), replica("b", "web", "False", true), replica("c", "retired", "False", true), replica("d", "web", "True", true), replica("e", "web", "", true), replica("f", "db", "False", true)}
				// Old services and unmarked/oneoff replicas have undeclared mounts.
				// The other active service has no direct bindings or actual mounts.
				rs[5].Mounts = []replicaMount{}
				for i := range rs[:2] {
					rs[i].Mounts = append(rs[i].Mounts, replicaMount{Type: "bind", Source: "/other/config$", Destination: "/etc/settings$"})
				}
				second := &rs[1]
				allow := false
				enumerate := action != "stop"
				switch scenario {
				case "matching direct and non-volume extras":
					allow = true
				case "unused managed declaration":
					model = strings.Replace(model, `"media":{"name":`, `"unused":{"name":"untouched"},"media":{"name":`, 1)
					allow = true
				case "unselected managed service":
					model = strings.Replace(model, `"db":{"image":"example"}`, `"db":{"deploy":{"replicas":0},"image":"example","volumes":[{"type":"volume","source":"unused","target":"/db"}]}`, 1)
					model = strings.Replace(model, `"media":{"name":`, `"unused":{"name":"untouched"},"media":{"name":`, 1)
					rs[5].hash = false // skipped by restart; skipped by start due to deploy.replicas
					allow = true
				case "volumes_from service", "volumes_from container":
					ref := "db:ro"
					if scenario == "volumes_from container" {
						ref = "container:foreign:ro"
					}
					model = strings.Replace(model, `"web":{`, `"web":{"volumes_from":["`+ref+`"],`, 1)
				case "previous volumes_from":
					second.HostConfig.VolumesFrom = []string{"foreign"}
				case "retained anonymous":
					model = strings.Replace(model, `"web":{"image":"example","volumes":[`, `"web":{"image":"example","volumes":[{"type":"volume","target":"/anonymous"},`, 1)
					second.Mounts = append(second.Mounts, replicaMount{Type: "volume", Name: strings.Repeat("0a", 32), Destination: "/anonymous", RW: true})
				case "same external name elsewhere":
					second.Mounts = append(second.Mounts, replicaMount{Type: "volume", Name: "custom-media", Destination: "/other", RW: true})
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
				case "matching managed name", "drifted managed name":
					model = strings.Replace(model, `,"external":true`, "", 1)
					allow = scenario == "matching managed name"
					if !allow {
						second.Mounts[1].Name = "different-media"
					}
				case "conflicting volume roles":
					model = strings.Replace(model, `"media":{"name":`, `"alias":{"name":"custom-media"},"media":{"name":`, 1)
					enumerate = false
				case "missing physical name", "invalid direct target":
					enumerate = scenario != "missing physical name"
					model = `{"services":{"web":{"image":"example","volumes":[{"type":"volume","source":"media","target":"/media"}]}},"volumes":{"media":{"external":true}}}`
					if scenario == "invalid direct target" {
						model = strings.Replace(model, `"/media"`, `"relative"`, 1)
						model = strings.Replace(model, `"media":{"external":true}`, `"media":{"name":"custom-media","external":true}`, 1)
					}
				case "no direct bindings":
					model = `{"services":{"web":{"image":"example"}}}`
					rs[0].Mounts = []replicaMount{} // Only the second replica has an unexplained volume.
				case "no config hash":
					second.hash = false
					second.Mounts[0].Source = "/outside"
					allow = action == "restart"
				case "already running":
					second.State.Status = "running"
					second.Mounts[0].Source = "/outside"
					allow = action == "start"
				case "zero replicas":
					model = strings.Replace(model, `"web":{`, `"web":{"deploy":{"replicas":0},`, 1)
					second.Mounts[0].Source = "/outside"
					allow = action == "start"
				}
				if resource, drift, _ := strings.Cut(scenario, " "); resource == "secret" || resource == "config" {
					i := 2 // /run/secrets/key
					if resource == "config" {
						i = len(second.Mounts) - 1
					}
					switch drift {
					case "writable":
						second.Mounts[i].RW = true
					case "source":
						second.Mounts[i].Source = "/other/unexpected"
					case "target":
						second.Mounts[i].Destination = "/unexpected"
					case "type":
						second.Mounts[i].Type = "tmpfs"
					case "missing":
						second.Mounts = append(second.Mounts[:i], second.Mounts[i+1:]...)
					}
					allow = action == "stop"
				}
				var actions, lists, resolves int
				var checkedSecond bool
				var log bytes.Buffer
				host := &mockStreamRemote{customComposeConfig: true, execFn: func(_ context.Context, _ remote.Target, cmd string) (remote.CommandResult, error) {
					if strings.Contains(cmd, "private$") || strings.Contains(cmd, "/other/") {
						t.Fatal("bind or file resource path in argv")
					}
					var r remote.CommandResult
					switch {
					case isDockerProbeCmd(cmd):
						return formatDockerProbeOutput(dockerProbeSpec{uid: 0, directCompose: true, directInfoOK: true}), nil
					case isComposePathCheckCmd(cmd):
						r.Stdout = "COMPOSE_FILE_EXISTS=true\nENV_FILE_EXISTS=true\n"
					case strings.Contains(cmd, " config --format json"):
						resolves++
						r.Stdout = model
					case strings.HasSuffix(cmd, "/candidate-path'"):
						r.Stdout = "LIVE"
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
							if (i > 1 && i != 5) || action == "restart" && !c.hash || action == "start" && (scenario == "zero replicas" && c.service == "web" || scenario == "unselected managed service" && c.service == "db") {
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
				if resolves != 1 {
					t.Fatalf("resolved %d models, want the published action snapshot only", resolves)
				}
				if out := log.String() + fmt.Sprint(err); strings.Contains(out, "private$") || strings.Contains(out, "/other/") {
					t.Fatal("bind or file resource path exposed")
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
				// The first replica already lacks the required anonymous target and receipt.
				if !allow && enumerate && scenario != "retained anonymous" && scenario != "list failure" && scenario != "missing physical name" && scenario != "invalid direct target" && !strings.HasPrefix(scenario, "volumes_from") && !checkedSecond {
					t.Fatal("failed before inspecting second replica")
				}
			})
		}
	}
}
