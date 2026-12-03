package driver_test

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"testing"

	"github.com/kongshan4219/stackpier/internal/apperr"
	"github.com/kongshan4219/stackpier/internal/remote"
	"github.com/kongshan4219/stackpier/internal/workload/driver"
)

// A read-only empty-project check on an unbound Engine does not establish a
// complete volume history. This matters for drafts migrated from older writers.
func TestUnboundDraftExplicitPurge(t *testing.T) {
	f := &rvFixture{files: map[string]string{}, owners: map[string]string{}}
	rm := &mockStreamRemote{execFn: func(ctx context.Context, t remote.Target, cmd string) (remote.CommandResult, error) {
		if strings.Contains(cmd, "test ! -e '/opt/stackpier/workloads/blog'") {
			return remote.CommandResult{}, nil
		}
		return f.Exec(ctx, t, cmd)
	}}
	d := driver.NewDockerComposeDriver(rm, nil)
	ref := driver.WorkloadRef{ComposeEngine: &driver.ComposeEngine{}, ManagedRoot: "/opt/stackpier", Slug: "blog"}
	r := driver.RemoveComposeRequest{ControlRequest: driver.ControlRequest{WorkloadRef: ref}}
	if err := d.Remove(t.Context(), r); err != nil {
		t.Fatalf("ordinary empty draft removal: %v", err)
	}
	r.PurgeVolumes = true
	if err := d.Remove(t.Context(), r); err == nil {
		t.Fatal("unbound draft reported a verified empty purge set")
	}
	if len(f.down) != 0 {
		t.Fatalf("unbound draft issued down: %v", f.down)
	}
}

// Attach a project inventory to the simulated daemon. Plain down discards the
// container evidence; its unlabelled volumes cannot be rediscovered by label.
func removalHost(t *testing.T, f *rvFixture, containers ...listedReplica) *mockStreamRemote {
	t.Helper()
	return &mockStreamRemote{customComposeConfig: true, execFn: func(ctx context.Context, target remote.Target, cmd string) (remote.CommandResult, error) {
		var r remote.CommandResult
		switch {
		case strings.Contains(cmd, "docker container ls -aq --no-trunc"):
			if !strings.HasSuffix(cmd, "docker container ls -aq --no-trunc --filter 'label=com.docker.compose.project="+rvProject+"'") || !strings.Contains(cmd, "DOCKER_HOST='unix:///run/test-engine.sock'") {
				t.Fatal("expected all project containers on the bound Engine, including stopped one-offs and orphans")
			}
			if f.running {
				for _, c := range containers {
					r.Stdout += c.ID + "\n"
				}
			}
		case strings.Contains(cmd, "docker container inspect"):
			for _, c := range containers {
				if f.running && strings.HasSuffix(cmd, " -- '"+c.ID+"'") {
					r.Stdout = projectInspect(t, cmd, c.inspectedReplica)
					return r, nil
				}
			}
			t.Fatal("inspect did not address a current project container by full ID")
		case strings.HasSuffix(cmd, "docker compose -p '"+rvProject+"' down"):
			f.down = append(f.down, "down")
			f.running = false
		default:
			return f.Exec(ctx, target, cmd)
		}
		return r, nil
	}}
}

// The existing v2 workload in rvRevision(false) retains both attachments.
func publishedVolumeHost(t *testing.T, f *rvFixture) remote.Executor {
	c := replica("a", "web", "False", true)
	c.State.Status = "running"
	c.Mounts = []replicaMount{{Type: "volume", Name: rvCurrent, Destination: "/data", RW: true}, {Type: "volume", Name: rvExternal, Destination: "/media", RW: true}}
	return removalHost(t, f, c)
}

func TestMissingComposePurgePreservesMountEvidenceAcrossRetries(t *testing.T) {
	const model = `{"services":{"web":{"image":"example"}}}`
	first := replica("a", "web", "False", true)
	first.Mounts = []replicaMount{}
	orphan := replica("b", "retired", "True", false)
	// Deliberately no project label. The hex name does not identify an owner.
	name := strings.Repeat("ab", 32)
	orphan.Mounts = []replicaMount{{Type: "volume", Name: name, Destination: "/cache", RW: true}}
	f := &rvFixture{files: map[string]string{}, owners: map[string]string{name: ""}, running: true}
	d := driver.NewDockerComposeDriver(removalHost(t, f, first, orphan), f)
	ref := driver.WorkloadRef{ComposeEngine: testComposeEngine(), ManagedRoot: "/opt/stackpier", Slug: "blog"}
	req := driver.RemoveComposeRequest{ControlRequest: driver.ControlRequest{WorkloadRef: ref}, PurgeVolumes: true, VolumeHistory: func(context.Context, driver.ComposeEngine) (driver.ComposeVolumeHistory, error) {
		return driver.ComposeVolumeHistory{Complete: true}, nil
	}}
	for _, attempt := range []string{"missing", "still missing", "restored"} {
		if attempt == "restored" {
			f.files[rvDir+"/compose.yaml"] = model
		}
		err := d.Remove(t.Context(), req)
		var e *apperr.AppError
		if !errors.As(err, &e) || e.Code != apperr.CodeValidationError || !f.running || len(f.down) != 0 {
			t.Errorf("%s: err=%v, down=%v, container evidence present=%t", attempt, err, f.down, f.running)
		}
	}
	if f.files[rvDir+"/compose.yaml"] != model {
		t.Error("retry deleted the restored model despite the unknown attached volume")
	}
}

func TestComposeDownAutoRemove(t *testing.T) {
	const model = `{"services":{"web":{"image":"example","volumes":[{"type":"volume","source":"shared","target":"/data"}]}},"volumes":{"shared":{"external":true,"name":"shared-media"}}}`
	for _, yaml := range []bool{false, true} {
		for _, tc := range []struct {
			name              string
			purge, autoRemove bool
			kind              string
			down, success     bool
		}{
			{"run --rm with anonymous volume", false, true, "anonymous", false, false},
			{"run --rm even matching external", true, true, "volume", false, false},
			{"run --rm with donor", false, true, "donor", false, false},
			{"run --rm unknown mount type", false, true, "unknown", false, false},
			{"run --rm with bind only", false, true, "bind", true, true},
			{"ordinary volume", false, false, "volume", true, true},
			{"ordinary donor", false, false, "donor", true, true},
			{"explicit purge bind only", true, false, "bind", true, yaml},
			{"explicit purge with old donor", true, false, "donor", false, false},
		} {
			t.Run(fmt.Sprintf("yaml=%t/%s", yaml, tc.name), func(t *testing.T) {
				f := &rvFixture{files: map[string]string{}, owners: map[string]string{rvExternal: ""}, running: true}
				if yaml {
					f.files[rvDir+"/compose.yaml"] = model
				}
				c := replica("b", "web", "True", false)
				c.HostConfig.AutoRemove = tc.autoRemove
				c.State.Status = "running"
				c.Mounts = []replicaMount{{Type: tc.kind, Destination: "/data", RW: true}}
				switch tc.kind {
				case "anonymous":
					name := strings.Repeat("cd", 32)
					f.owners[name] = ""
					c.Mounts[0].Type, c.Mounts[0].Name = "volume", name
				case "volume":
					c.Mounts[0].Name = rvExternal
				case "bind":
					c.Mounts[0].Source = "/outside"
				case "donor":
					c.HostConfig.VolumesFrom = []string{"other"}
					c.Mounts = []replicaMount{}
				}
				d := driver.NewDockerComposeDriver(removalHost(t, f, c), f)
				ref := driver.WorkloadRef{ComposeEngine: testComposeEngine(), ManagedRoot: "/opt/stackpier", Slug: "blog"}
				err := d.Remove(t.Context(), driver.RemoveComposeRequest{ControlRequest: driver.ControlRequest{WorkloadRef: ref}, PurgeVolumes: tc.purge, VolumeHistory: func(context.Context, driver.ComposeEngine) (driver.ComposeVolumeHistory, error) {
					if !tc.purge {
						t.Fatal("ordinary uninstall depends on volume history")
					}
					return driver.ComposeVolumeHistory{Complete: true, External: map[string]bool{rvExternal: true}}, nil
				}})
				if !tc.success {
					var e *apperr.AppError
					if !errors.As(err, &e) || e.Code != apperr.CodeValidationError {
						t.Fatalf("want volume validation failure, got %v", err)
					}
					wantReason := "volume_ownership_unconfirmed"
					if tc.autoRemove && (yaml || !tc.purge) {
						wantReason = "volume_auto_remove_unconfirmed"
					}
					if details, _ := e.Details.(map[string]any); details["reason"] != wantReason {
						t.Fatalf("reason=%v, want %s", details["reason"], wantReason)
					}
				}
				var wantDown []string
				if tc.down {
					if yaml {
						wantDown = []string{"down --remove-orphans"}
					} else {
						wantDown = []string{"down"}
					}
				}
				if (err == nil) != tc.success || f.running == tc.down || !slices.Equal(f.down, wantDown) {
					t.Fatalf("err=%v down=%v running=%t; want success=%t down=%t", err, f.down, f.running, tc.success, tc.down)
				}
			})
		}
	}
}

func TestComposeDownRejectsIncompleteInspect(t *testing.T) {
	id := strings.Repeat("c", 64)
	for _, facts := range []string{
		`"Mounts":[{"Type":"volume"}],"VolumesFrom":null`, // absent AutoRemove is not false
		`"AutoRemove":true,"VolumesFrom":null`,            // absent Mounts is not []
		`"AutoRemove":true,"Mounts":[]`,                   // absent VolumesFrom is not null
	} {
		t.Run(facts, func(t *testing.T) {
			f := &rvFixture{files: map[string]string{}, running: true}
			host := removalHost(t, f, replica("c", "old", "", false))
			base := host.execFn
			host.execFn = func(ctx context.Context, target remote.Target, cmd string) (remote.CommandResult, error) {
				if strings.Contains(cmd, "docker container inspect") {
					return remote.CommandResult{Stdout: fmt.Sprintf(`{"ID":%q,%s}`, id, facts)}, nil
				}
				return base(ctx, target, cmd)
			}
			d := driver.NewDockerComposeDriver(host, f)
			ref := driver.WorkloadRef{ComposeEngine: testComposeEngine(), ManagedRoot: "/opt/stackpier", Slug: "blog"}
			err := d.Remove(t.Context(), driver.RemoveComposeRequest{ControlRequest: driver.ControlRequest{WorkloadRef: ref}})
			var e *apperr.AppError
			if !errors.As(err, &e) || e.Code != apperr.CodeValidationError || len(f.down) != 0 {
				t.Fatalf("incomplete inspect: err=%v down=%v", err, f.down)
			}
		})
	}
}

// A ledger read failure is irrelevant to ordinary uninstall, even when the
// deployed model uses volumes and the daemon still holds a retired volume.
func TestComposeOrdinaryRemoveDoesNotReadVolumeHistory(t *testing.T) {
	owners := map[string]string{rvOld: rvProject, rvCurrent: rvProject, rvExternal: "", rvForeign: "neighbor"}
	f := &rvFixture{files: map[string]string{rvDir + "/compose.yaml": rvRevision(t, false)}, owners: maps.Clone(owners), running: true}
	ref := driver.WorkloadRef{ComposeEngine: testComposeEngine(), ManagedRoot: "/opt/stackpier", Slug: "blog"}
	err := driver.NewDockerComposeDriver(publishedVolumeHost(t, f), f).Remove(t.Context(), driver.RemoveComposeRequest{
		ControlRequest: driver.ControlRequest{WorkloadRef: ref},
		VolumeHistory: func(context.Context, driver.ComposeEngine) (driver.ComposeVolumeHistory, error) {
			t.Error("ordinary remove requested volume history")
			return driver.ComposeVolumeHistory{}, errors.New("ledger unavailable")
		},
	})
	if err != nil {
		t.Fatalf("ordinary remove: %v", err)
	}
	if !slices.Equal(f.down, []string{"down --remove-orphans"}) || f.running || !maps.Equal(f.owners, owners) {
		t.Fatalf("down=%v running=%t volumes=%v; want plain down and unchanged volumes", f.down, f.running, f.owners)
	}
	if _, present := f.files[rvDir+"/compose.yaml"]; present {
		t.Fatal("ordinary remove retained published workload directory")
	}
}
