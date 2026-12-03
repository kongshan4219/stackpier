package driver_test

import (
	"context"
	"fmt"
	"net/http"
	"strings"
	"testing"

	"github.com/kongshan4219/stackpier/internal/apperr"
	"github.com/kongshan4219/stackpier/internal/remote"
	"github.com/kongshan4219/stackpier/internal/workload/driver"
)

// A different logical key must not turn an external volume into a managed one.
func TestM4ComposeConflictingVolumeRoles(t *testing.T) {
	const model = `{"name":"stackpier-blog","services":{"web":{"image":"example","volumes":[{"type":"volume","source":"managed","target":"/app"},{"type":"volume","source":"shared","target":"/media"}]}},"volumes":{"managed":{"name":"shared-media"},"shared":{"name":"shared-media","external":true}}}`
	for _, op := range []string{"deploy", "purge", "keep"} {
		t.Run(op, func(t *testing.T) {
			f := &rvFixture{files: map[string]string{rvDir + "/compose.yaml": model}, owners: map[string]string{rvExternal: "neighbor"}}
			d := driver.NewDockerComposeDriver(f, f)
			ref := driver.WorkloadRef{ComposeEngine: testComposeEngine(), ManagedRoot: "/opt/stackpier", Slug: "blog"}
			var err error
			if op == "deploy" {
				_, err = d.Deploy(t.Context(), driver.DeployComposeRequest{WorkloadRef: ref, DeployedRevision: 1, ComposeYAML: model})
			} else {
				err = d.Remove(t.Context(), driver.RemoveComposeRequest{ControlRequest: driver.ControlRequest{WorkloadRef: ref}, PurgeVolumes: op == "purge"})
			}
			if f.owners[rvExternal] != "neighbor" {
				t.Fatal("external volume was removed or claimed")
			}
			if op == "keep" {
				if err != nil || len(f.down) != 1 || f.down[0] != "down --remove-orphans" {
					t.Fatalf("ordinary down should remain available: %v, down=%v", err, f.down)
				}
			} else {
				appErr := assertAppErr(t, err, http.StatusBadRequest, apperr.CodeValidationError)
				details, _ := appErr.Details.(map[string]any)
				if details["field"] != "spec.compose_yaml" || details["reason"] != "conflicting_volume_roles" || f.running || len(f.down) != 0 {
					t.Fatalf("conflicting roles must fail before mutation: details=%v running=%t down=%v", details, f.running, f.down)
				}
			}
		})
	}
}

// A bound Engine and a matching physical name do not establish ownership of
// an existing non-external volume. Reject before Compose can mount it.
func TestM41ComposeVolumeOwnership(t *testing.T) {
	for _, tc := range []struct{ name, physical, labels string }{
		{"name_only", "stackpier-web_data", `{}`},
		{"project_label_only", "custom-data", `{"com.docker.compose.project":"stackpier-web"}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// Normalized JSON is also valid Compose YAML. The volume object below
			// is independent fixture state; none of these commands reaches Docker.
			model := fmt.Sprintf(`{"services":{"web":{"image":"example","volumes":[{"type":"volume","source":"data","target":"/data"}]}},"volumes":{"data":{"name":%q}}}`, tc.physical)
			object := fmt.Sprintf(`{"Name":%q,"Labels":%s}`, tc.physical, tc.labels)
			var up bool
			host := &mockStreamRemote{customComposeConfig: true, execFn: func(_ context.Context, _ remote.Target, cmd string) (remote.CommandResult, error) {
				var out string
				switch {
				case isDockerProbeCmd(cmd):
					return formatDockerProbeOutput(dockerProbeSpec{uid: 0, dockerBin: true, directCompose: true, directInfoOK: true}), nil
				case isComposePathCheckCmd(cmd):
					out = "COMPOSE_FILE_EXISTS=true\nENV_FILE_EXISTS=true\n"
				case strings.Contains(cmd, " config --format json"):
					out = model
				case strings.Contains(cmd, "docker volume ls"):
					// Only the second object appears in a project-label query;
					// neither has the logical-volume label.
					if !strings.Contains(cmd, "com.docker.compose.volume") && (!strings.Contains(cmd, "com.docker.compose.project") || tc.labels != `{}`) {
						out = tc.physical
					}
				case strings.Contains(cmd, "docker volume inspect"):
					if !strings.Contains(cmd, tc.physical) {
						t.Fatalf("inspection missed fixture volume %q", tc.physical)
					}
					out = object
					if !strings.Contains(cmd, "--format") {
						out = "[" + object + "]"
					}
				case strings.Contains(cmd, "docker info --format"):
					out = "fixture"
				case strings.Contains(cmd, " up "):
					up = true
				case strings.Contains(cmd, " ps -a --format json"):
					out = `[{"Service":"web","State":"running","Labels":"com.docker.compose.oneoff=False"}]`
				}
				return remote.CommandResult{Stdout: out}, nil
			}}
			ref := driver.WorkloadRef{ComposeEngine: testComposeEngine(), Target: rootTarget(), ManagedRoot: "/opt/stackpier", Slug: "web"}
			_, err := driver.NewDockerComposeDriver(host, nil).Deploy(t.Context(), driver.DeployComposeRequest{WorkloadRef: ref, ComposeYAML: model, DeployedRevision: 1})
			if err == nil || up {
				t.Fatalf("existing volume %q without ownership proof: err=%v, compose up=%t; want rejection before up", tc.physical, err, up)
			}
		})
	}
}
