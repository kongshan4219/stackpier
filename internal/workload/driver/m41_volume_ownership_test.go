package driver_test

import (
	"context"
	"fmt"
	"maps"
	"net/http"
	"slices"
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

func assertVolumeJournal(t *testing.T, want ...driver.ComposeVolumeUse) func(context.Context, driver.ComposeEngine, []driver.ComposeVolumeUse) (func(context.Context) error, error) {
	t.Helper()
	var prepares, confirms int
	t.Cleanup(func() {
		if prepares != 1 || confirms != 1 {
			t.Errorf("journal prepares=%d confirms=%d, want one of each", prepares, confirms)
		}
	})
	return func(_ context.Context, engine driver.ComposeEngine, uses []driver.ComposeVolumeUse) (func(context.Context) error, error) {
		t.Helper()
		if engine != *testComposeEngine() || !slices.Equal(uses, want) {
			t.Fatalf("journal engine=%v uses=%v, want bound engine and %v", engine, uses, want)
		}
		prepares++
		return func(context.Context) error { confirms++; return nil }, nil
	}
}

func TestSharedEngineDeployMixedVolumeRoles(t *testing.T) {
	f := &rvFixture{files: map[string]string{}, owners: map[string]string{rvExternal: "neighbor"}}
	d := driver.NewDockerComposeDriver(f, f)
	ref := driver.WorkloadRef{ComposeEngine: testComposeEngine(), ManagedRoot: "/opt/stackpier", Slug: "blog"}
	model := rvRevision(t, true)
	res, err := d.Deploy(t.Context(), driver.DeployComposeRequest{WorkloadRef: ref, ComposeYAML: model, PrepareVolumes: assertVolumeJournal(t,
		driver.ComposeVolumeUse{LogicalName: "archive", ActualName: rvOld},
		driver.ComposeVolumeUse{LogicalName: "data", ActualName: rvCurrent},
		driver.ComposeVolumeUse{LogicalName: "media", ActualName: rvExternal, External: true},
	)})
	want := map[string]string{rvOld: rvProject, rvCurrent: rvProject, rvExternal: "neighbor"}
	if err != nil || res.ObservedState != driver.ObservedStateRunning || f.files[rvDir+"/compose.yaml"] != model || !maps.Equal(f.owners, want) {
		t.Fatalf("deploy: err=%v observed=%s inventory=%v, want running with %v", err, res.ObservedState, f.owners, want)
	}
}

func TestSharedEnginePreservesPreviouslyPublishedVolumes(t *testing.T) {
	for _, purge := range []bool{false, true} {
		t.Run(fmt.Sprintf("purge=%v", purge), func(t *testing.T) {
			f := &rvFixture{files: map[string]string{rvDir + "/compose.yaml": rvRevision(t, false)}, owners: map[string]string{rvCurrent: rvProject, rvOld: rvProject, rvExternal: "neighbor"}, running: true}
			d := driver.NewDockerComposeDriver(publishedVolumeHost(t, f), f)
			ref := driver.WorkloadRef{ComposeEngine: testComposeEngine(), ManagedRoot: "/opt/stackpier", Slug: "blog"}
			err := d.Remove(t.Context(), driver.RemoveComposeRequest{ControlRequest: driver.ControlRequest{WorkloadRef: ref}, PurgeVolumes: purge})
			_, retained := f.files[rvDir+"/compose.yaml"]
			if (err != nil) != purge || retained != purge || f.running != purge || len(f.owners) != 3 {
				t.Fatalf("err=%v retained=%v running=%v inventory=%v", err, retained, f.running, f.owners)
			}
		})
	}
}

// This project has one running web container with a declared external mount.
// The retired-volume fixture otherwise models only project presence, not IDs.
type externalContainerFixture struct{ *rvFixture }

func (f externalContainerFixture) Exec(ctx context.Context, target remote.Target, cmd string) (remote.CommandResult, error) {
	id := strings.Repeat("a", 64)
	if strings.Contains(cmd, "container ls -aq --no-trunc") && f.running {
		return remote.CommandResult{Stdout: id}, nil
	}
	if strings.Contains(cmd, "container inspect --format") && strings.HasSuffix(cmd, " -- '"+id+"'") {
		return remote.CommandResult{Stdout: fmt.Sprintf(`{"ID":%q,"Service":"web","State":"running","AutoRemove":false,"VolumesFrom":null,"Mounts":[{"Type":"volume","Name":"shared-media","Destination":"/media","RW":true}]}`, id)}, nil
	}
	return f.rvFixture.Exec(ctx, target, cmd)
}

// A project label is inventory, not a receipt. In particular, an external
// volume can carry the project label and must neither be deleted nor counted
// as an uncleared managed volume when the recorded purge set is empty.
func TestSharedEngineEmptyPurgeSet(t *testing.T) {
	const model = `{"name":"stackpier-blog","services":{"web":{"image":"example","volumes":[{"type":"volume","source":"media","target":"/media"}]}},"volumes":{"media":{"name":"shared-media","external":true}}}`
	for _, tc := range []struct {
		name                                   string
		complete, managed, external, extra, ok bool
	}{
		{"external with project label", true, false, true, false, true},
		{"incomplete origin", false, false, true, false, false},
		{"history includes a retired instance", true, true, true, false, false},
		{"model not in external history", true, false, false, false, false},
		{"unexplained labelled object", true, false, true, true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := &rvFixture{files: map[string]string{rvDir + "/compose.yaml": model}, owners: map[string]string{rvExternal: rvProject}, running: true}
			if tc.extra {
				f.owners[rvOld] = rvProject
			}
			d := driver.NewDockerComposeDriver(externalContainerFixture{f}, f)
			ref := driver.WorkloadRef{ComposeEngine: testComposeEngine(), ManagedRoot: "/opt/stackpier", Slug: "blog"}
			err := d.Remove(t.Context(), driver.RemoveComposeRequest{ControlRequest: driver.ControlRequest{WorkloadRef: ref}, PurgeVolumes: true,
				VolumeHistory: func(_ context.Context, engine driver.ComposeEngine) (driver.ComposeVolumeHistory, error) {
					if engine != *ref.ComposeEngine {
						t.Fatal("history read for different engine")
					}
					return driver.ComposeVolumeHistory{Complete: tc.complete, HasManaged: tc.managed, External: map[string]bool{rvExternal: tc.external}}, nil
				},
			})
			_, retained := f.files[rvDir+"/compose.yaml"]
			if (err == nil) != tc.ok || retained == tc.ok || tc.ok && (len(f.down) != 1 || f.down[0] != "down --remove-orphans") || !tc.ok && len(f.down) != 0 || f.owners[rvExternal] != rvProject {
				t.Fatalf("err=%v retained=%v down=%v inventory=%v", err, retained, f.down, f.owners)
			}
		})
	}
}

// Compose creates or reuses the model's actual name, not a label-derived
// name. Reuse does not require relabelling an existing object.
func TestM41ComposeVolumeOwnership(t *testing.T) {
	const name = "custom-data"
	const model = `{"name":"stackpier-blog","services":{"web":{"image":"example","volumes":[{"type":"volume","source":"db","target":"/data"}]}},"volumes":{"db":{"name":"custom-data"}}}`
	for _, tc := range []struct {
		scenario string
		present  bool
		label    string
	}{
		{"create by name", false, ""},
		{"reuse without labels", true, ""},
		{"reuse with project label", true, rvProject},
		{"reuse with other label", true, "other-project"},
	} {
		t.Run(tc.scenario, func(t *testing.T) {
			f := &rvFixture{files: map[string]string{}, owners: map[string]string{rvForeign: "neighbor"}}
			want := map[string]string{name: rvProject, rvForeign: "neighbor"}
			if tc.present {
				f.owners[name], want[name] = tc.label, tc.label
			}
			ref := driver.WorkloadRef{ComposeEngine: testComposeEngine(), ManagedRoot: "/opt/stackpier", Slug: "blog"}
			d := driver.NewDockerComposeDriver(f, f)
			deploy := func(revision int) {
				t.Helper()
				res, err := d.Deploy(t.Context(), driver.DeployComposeRequest{WorkloadRef: ref, ComposeYAML: model, DeployedRevision: revision, PrepareVolumes: assertVolumeJournal(t, driver.ComposeVolumeUse{LogicalName: "db", ActualName: name})})
				if err != nil || res.ObservedState != driver.ObservedStateRunning || !maps.Equal(f.owners, want) || f.files[rvDir+"/compose.yaml"] != model {
					t.Fatalf("deploy: observed=%s err=%v inventory=%v, want running with %v", res.ObservedState, err, f.owners, want)
				}
				if f.project == nil || len(f.project.Mounts) != 1 || f.project.Mounts[0].Name != name || f.project.Mounts[0].Destination != "/data" {
					t.Fatal("up did not mount the resolved name at its declared target")
				}
			}
			deploy(0)
			if !tc.present {
				// Another writer removes the container, then replaces the volume.
				// v2 reuses the name, without claiming the replacement's labels.
				f.running, f.project = false, nil
				f.owners[name], want[name] = "replacement", "replacement"
				deploy(1)
			}
		})
	}
}
