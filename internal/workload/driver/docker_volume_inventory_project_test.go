package driver

import (
	"encoding/json"
	"strings"
	"testing"
	"text/template"

	"github.com/kongshan4219/stackpier/internal/remote"
)

func TestProjectVolumeMountsOnlySuccessfulDeploymentSources(t *testing.T) {
	const stage = "/tmp/stackpier-stage-deploy-owned-a0b1c2d3e4f50718"
	const working = "/opt/stackpier/workloads/blog"
	for _, tc := range []struct {
		name, dir, files, oneOff string
		admitted                 bool
	}{
		{"successful action", working, stage + "/resolved.json", "False", true},
		{"no mounts", working, stage + "/resolved.json", "False", true},
		{"resource environment override", working, stage + "/resolved.json," + stage + "/resources.json", "False", true},
		{"project label alone", "", "", "", false},
		{"foreign project model", "/srv/blog", stage + "/resolved.json", "False", false},
		{"old source on unknown container", working, strings.ReplaceAll(stage, "deploy-owned", "deploy-older") + "/resolved.json", "False", false},
		{"retained enrolled container", working, strings.ReplaceAll(stage, "deploy-owned", "deploy-older") + "/resolved.json", "False", true},
		{"unconfirmed deployment", working, strings.ReplaceAll(stage, "deploy-owned", "deploy-pending") + "/resolved.json", "False", false},
		{"task id prefix", working, strings.ReplaceAll(stage, "deploy-owned", "deploy-owned-x") + "/resolved.json", "False", false},
		{"one-off", working, stage + "/resolved.json", "True", false},
		{"unrelated override", working, stage + "/resolved.json,/srv/foreign.yaml", "False", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// Execute the actual projection on a CLI object, including unrelated
			// credential-bearing fields which must never cross the SSH boundary.
			ref := inventoryRef()
			ref.ComposeDeployTaskIDs = []string{"deploy-older", "deploy-owned"}
			if tc.name == "retained enrolled container" {
				ref.ComposeVolumeContainerIDs = []string{inventoryID}
			}
			obj := struct {
				ID     string
				Config struct {
					Labels map[string]string
					Env    []string
				}
				Mounts []map[string]any
			}{ID: inventoryID}
			obj.Config.Env = []string{"PRIVATE"}
			obj.Config.Labels = map[string]string{"private": "PRIVATE", "com.docker.compose.project": "stackpier-blog", "com.docker.compose.project.working_dir": tc.dir, "com.docker.compose.project.config_files": tc.files, "com.docker.compose.oneoff": tc.oneOff, "com.docker.compose.service": "web", "com.docker.compose.config-hash": strings.Repeat("c", 64)}
			obj.Mounts = []map[string]any{{"Type": "volume", "Name": "anonymous-or-named", "Destination": "/data", "Source": "PRIVATE", "RW": false}, {"Type": "bind", "Name": "", "Destination": "/app", "Source": "PRIVATE", "RW": true}}
			if tc.name == "no mounts" {
				obj.Mounts = []map[string]any{}
			}
			d := NewDockerComposeDriver(&stubPreflightExec{fn: func(cmd string) (remote.CommandResult, error) {
				switch {
				case strings.Contains(cmd, "probe_client DIRECT"):
					return remote.CommandResult{Stdout: inventoryProbe}, nil
				case strings.Contains(cmd, "docker container ls -aq --no-trunc") && strings.Contains(cmd, "label=com.docker.compose.project=stackpier-blog'"):
					return remote.CommandResult{Stdout: inventoryID}, nil
				case strings.Contains(cmd, "docker container inspect --format '") && strings.HasSuffix(cmd, " -- '"+inventoryID+"'"):
					_, s, _ := strings.Cut(cmd, "inspect --format '")
					format, _, _ := strings.Cut(s, "' -- '")
					tmpl := template.Must(template.New("docker-inspect").Funcs(template.FuncMap{"json": func(v any) (string, error) { b, e := json.Marshal(v); return string(b), e }}).Parse(format))
					var b strings.Builder
					if err := tmpl.Execute(&b, obj); err != nil {
						t.Fatal(err)
					}
					if strings.Contains(b.String(), "PRIVATE") {
						t.Fatal("raw config or source disclosed")
					}
					return remote.CommandResult{Stdout: b.String()}, nil
				default:
					t.Fatalf("unscoped inventory access: %s", cmd)
					return remote.CommandResult{}, nil
				}
			}}, nil)
			sample, err := d.DeployedProjectVolumes(t.Context(), ref, "deploy-owned")
			if err != nil {
				t.Fatal(err)
			}
			mounts := sample.Mounts
			if tc.admitted {
				if len(sample.ContainerIDs) != 1 || sample.ContainerIDs[0] != inventoryID {
					t.Fatalf("lost successful container: %+v", sample)
				}
				if tc.name == "no mounts" {
					if len(mounts) != 0 {
						t.Fatalf("unexpected mounts: %+v", mounts)
					}
					return
				}
				if len(mounts) != 1 || mounts[0] != (VolumeMount{ContainerID: inventoryID, Name: "anonymous-or-named", Destination: "/data", ReadOnly: true}) {
					t.Fatalf("wrong inventory: %+v", mounts)
				}
			} else if len(mounts) != 0 || len(sample.ContainerIDs) != 0 {
				t.Fatalf("adopted foreign volume: %+v", mounts)
			}
		})
	}
}

func TestProjectVolumeMountsUnprovenProject(t *testing.T) {
	for _, change := range []func(*WorkloadRef){func(ref *WorkloadRef) { ref.ComposeEngine = nil }, func(ref *WorkloadRef) { ref.ComposeDeployTaskIDs = nil }, func(ref *WorkloadRef) { ref.ProjectName = "PRIVATE" }} {
		ref := inventoryRef()
		ref.ComposeDeployTaskIDs = []string{"deploy-owned"}
		change(&ref)
		d := NewDockerComposeDriver(&stubPreflightExec{fn: func(string) (remote.CommandResult, error) {
			t.Fatal("unproven project contacted Engine")
			return remote.CommandResult{}, nil
		}}, nil)
		sample, err := d.DeployedProjectVolumes(t.Context(), ref, "deploy-owned")
		if len(sample.ContainerIDs) != 0 || len(sample.Mounts) != 0 || err == nil {
			t.Fatalf("unproven project: %v, %v", sample, err)
		}
		assertInventorySafeError(t, err)
	}
}
