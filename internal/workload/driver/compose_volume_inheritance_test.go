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

// The image tag is deliberately not inspected: up may pull it, and on rebuild
// v2.39.4 takes the old Engine source for each matching image VOLUME or
// source-less service target. No shape of the source name proves provenance.
func TestComposeVolumeInheritance(t *testing.T) {
	const empty = `{"services":{"web":{"image":"floating"}}}`
	const anon = `{"services":{"web":{"image":"floating","volumes":[{"type":"volume","target":"/data"}]}}}`
	const external = `{"services":{"web":{"image":"floating","volumes":[{"type":"volume","source":"media","target":"/data"}]}},"volumes":{"media":{"name":"private-volume","external":true}}}`
	for _, op := range []string{"up", "up --no-start", "purge"} {
		for _, tc := range []struct {
			name, model, service, source, destination string
			ok                                        bool
		}{
			{"fresh anonymous declaration", anon, "", "", "", true},
			{"service volumes_from", `{"services":{"web":{"image":"floating","volumes_from":["db:ro"]},"db":{"image":"db"}}}`, "", "", "", false},
			{"container volumes_from", `{"services":{"web":{"image":"floating","volumes_from":["container:private-donor:ro"]}}}`, "", "", "", false},
			{"possible image VOLUME", empty, "web", "private-volume", "/data", false},
			{"explicit anonymous no proof", anon, "web", strings.Repeat("ab", 32), "/data", false},
			{"old bind can be inherited at image VOLUME", empty, "web", "/private-old-bind", "/data", op == "purge"},
			{"old donor absent from model", empty, "web", "", "", false},
			{"external name wrong target", external, "web", "private-volume", "/unrelated", false},
			{"external on orphan", external, "old", "private-volume", "/data", false},
			{"declared external attachment", external, "web", "private-volume", "/data", true},
			{"run --rm matching external attachment", external, "web", "private-volume", "/data", false},
			{"run --rm without mounts", empty, "old", "", "", true},
		} {
			t.Run(op+"/"+tc.name, func(t *testing.T) {
				old := replica("a", tc.service, "False", true)
				if strings.HasPrefix(tc.name, "run --rm") {
					old = replica("b", tc.service, "True", false)
					old.HostConfig.AutoRemove = true
				}
				old.Mounts = []replicaMount{{Type: "volume", Name: tc.source, Destination: tc.destination, RW: true}}
				if tc.name == "run --rm without mounts" {
					old.Mounts = []replicaMount{}
				}
				if tc.source == "/private-old-bind" {
					old.Mounts = []replicaMount{{Type: "bind", Source: tc.source, Destination: tc.destination, RW: true}}
				}
				if tc.name == "old donor absent from model" {
					old.HostConfig.VolumesFrom = []string{"private-donor"}
					old.Mounts = []replicaMount{}
				}
				var action, journal, published bool
				host := &mockStreamRemote{customComposeConfig: true, execFn: func(_ context.Context, _ remote.Target, cmd string) (remote.CommandResult, error) {
					var r remote.CommandResult
					switch {
					case strings.Contains(cmd, "--renew-anon-volumes"), strings.Contains(cmd, "private-donor"), strings.Contains(cmd, "private-volume"), strings.Contains(cmd, " volume rm"), strings.Contains(cmd, " down -v"):
						t.Fatalf("unsafe operation or untrusted source in argv")
					case isDockerProbeCmd(cmd):
						return formatDockerProbeOutput(dockerProbeSpec{uid: 0, dockerBin: true, directCompose: true, directInfoOK: true}), nil
					case isComposePathCheckCmd(cmd):
						r.Stdout = "COMPOSE_FILE_EXISTS=true\nENV_FILE_EXISTS=true\n"
					case strings.Contains(cmd, " config --format json"):
						r.Stdout = tc.model
					case strings.Contains(cmd, "docker container ls"):
						if !strings.Contains(cmd, "DOCKER_HOST='unix:///run/test-engine.sock'") || !strings.HasSuffix(cmd, "'label=com.docker.compose.project="+controlProject+"'") {
							t.Fatal("unbound project inventory")
						}
						if tc.service != "" && !action {
							r.Stdout = old.ID + "\n"
						}
					case strings.Contains(cmd, "docker container inspect"):
						if !strings.Contains(cmd, old.ID) || !strings.Contains(cmd, "DOCKER_HOST='unix:///run/test-engine.sock'") {
							t.Fatal("inspect must use full ID on bound Engine")
						}
						r.Stdout = projectInspect(t, cmd, old.inspectedReplica)
					case strings.Contains(cmd, "install -m 0644"):
						published = true
					case strings.Contains(cmd, " up "), strings.Contains(cmd, " down "):
						action = true
					case strings.Contains(cmd, " ps -a --format json"):
						state := "running"
						if op != "up" {
							state = "exited"
						}
						r.Stdout = fmt.Sprintf(`[{"Service":"web","State":%q,"Labels":"com.docker.compose.oneoff=False"}]`, state)
					}
					return r, nil
				}}
				d := driver.NewDockerComposeDriver(host, nil)
				ref := driver.WorkloadRef{ComposeEngine: testComposeEngine(), Target: rootTarget(), ManagedRoot: "/opt/stackpier", Slug: "web"}
				var err error
				if op == "purge" {
					err = d.Remove(t.Context(), driver.RemoveComposeRequest{ControlRequest: driver.ControlRequest{WorkloadRef: ref}, PurgeVolumes: true, VolumeHistory: func(context.Context, driver.ComposeEngine) (driver.ComposeVolumeHistory, error) {
						return driver.ComposeVolumeHistory{Complete: true, External: map[string]bool{"private-volume": true}}, nil
					}})
				} else {
					state := driver.DesiredStateRunning
					if op != "up" {
						state = driver.DesiredStateStopped
					}
					_, err = d.Deploy(t.Context(), driver.DeployComposeRequest{WorkloadRef: ref, DeployedRevision: 1, DesiredState: state, ComposeYAML: tc.model, PrepareVolumes: func(context.Context, driver.ComposeEngine, []driver.ComposeVolumeUse) (func(context.Context) error, error) {
						journal = true
						return func(context.Context) error { return nil }, nil
					}})
				}
				if (err == nil) != tc.ok || action != tc.ok || (!tc.ok && (published || journal)) {
					t.Fatalf("err=%v action=%t published=%t journal=%t; want permitted=%t", err, action, published, journal, tc.ok)
				}
			})
		}
	}
}

// Removing the declaration in v2 doesn't remove the attachment on v1. Even a
// previously recorded external name cannot authorize reuse at an implicit target.
func TestComposeUpdateRetiredExternalStillAttached(t *testing.T) {
	const v1 = `{"name":"stackpier-blog","services":{"web":{"image":"example","volumes":[{"type":"volume","source":"media","target":"/data"}]}},"volumes":{"media":{"name":"shared-media","external":true}}}`
	const v2 = `{"name":"stackpier-blog","services":{"web":{"image":"replacement"}}}`
	f := &rvFixture{files: map[string]string{}, owners: map[string]string{rvExternal: "neighbor"}}
	var attached *listedReplica
	var ups, attempts int
	host := &mockStreamRemote{customComposeConfig: true, execFn: func(ctx context.Context, target remote.Target, cmd string) (remote.CommandResult, error) {
		switch {
		case strings.Contains(cmd, "docker container ls -aq --no-trunc"):
			if attached != nil {
				return remote.CommandResult{Stdout: attached.ID + "\n"}, nil
			}
			return remote.CommandResult{}, nil
		case strings.Contains(cmd, " config --format json") && strings.Contains(cmd, " -f '"+rvDir+"/compose.yaml'"):
			t.Fatal("must not read unverified published inputs to excuse an unexpected attachment")
		case strings.Contains(cmd, "docker container inspect"):
			if attached == nil || !strings.Contains(cmd, attached.ID) {
				t.Fatal("inspect did not address existing replica")
			}
			return remote.CommandResult{Stdout: projectInspect(t, cmd, attached.inspectedReplica)}, nil
		case strings.Contains(cmd, " up "):
			ups++
			r := replica("a", "web", "False", true)
			r.Mounts = []replicaMount{{Type: "volume", Name: rvExternal, Destination: "/data", RW: true}}
			attached = &r
		}
		return f.Exec(ctx, target, cmd)
	}}
	d := driver.NewDockerComposeDriver(struct{ remote.Executor }{host}, f)
	req := driver.DeployComposeRequest{WorkloadRef: driver.WorkloadRef{ComposeEngine: testComposeEngine(), ManagedRoot: "/opt/stackpier", Slug: "blog"}, ComposeYAML: v1, PrepareVolumes: func(_ context.Context, _ driver.ComposeEngine, uses []driver.ComposeVolumeUse) (func(context.Context) error, error) {
		attempts++
		if len(uses) != 1 || uses[0] != (driver.ComposeVolumeUse{LogicalName: "media", ActualName: rvExternal, External: true}) {
			t.Fatal("unexpected use recorded for external volume")
		}
		return func(context.Context) error { return nil }, nil
	}}
	if _, err := d.Deploy(t.Context(), req); err != nil {
		t.Fatal(err)
	}
	req.DeployedRevision, req.ComposeYAML = 1, v2
	_, err := d.Deploy(t.Context(), req)
	appErr := assertAppErr(t, err, http.StatusBadRequest, apperr.CodeValidationError)
	if details, _ := appErr.Details.(map[string]any); details["reason"] != "container_mounts_unconfirmed" || ups != 1 || attempts != 1 || f.files[rvDir+"/compose.yaml"] != v1 || f.owners[rvExternal] != "neighbor" {
		t.Fatalf("v2 must leave v1 and its external volume in place: err=%v up=%d prepare=%d", err, ups, attempts)
	}
}
