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

// Empty drafts can be removed, but not by silently accepting legacy purge.
func TestUnboundDraftExplicitPurge(t *testing.T) {
	f := &rvFixture{files: map[string]string{}, owners: map[string]string{}}
	rm := &mockStreamRemote{execFn: func(ctx context.Context, t remote.Target, cmd string) (remote.CommandResult, error) {
		if strings.Contains(cmd, "test ! -e '/opt/stackpier/workloads/blog'") {
			return remote.CommandResult{}, nil
		}
		return f.Exec(ctx, t, cmd)
	}}
	d := driver.NewDockerComposeDriver(rm, nil)
	ref := driver.WorkloadRef{Target: remote.Target{Username: "root"}, ComposeEngine: &driver.ComposeEngine{}, ManagedRoot: "/opt/stackpier", Slug: "blog"}
	r := driver.RemoveComposeRequest{ControlRequest: driver.ControlRequest{WorkloadRef: ref}}
	if err := d.Remove(t.Context(), r); err != nil {
		t.Fatalf("ordinary empty draft removal: %v", err)
	}
	r.PurgeVolumes = true
	if err := d.Remove(t.Context(), r); err == nil {
		t.Fatal("unbound draft accepted purge")
	}
	if len(f.down) != 0 {
		t.Fatalf("unbound draft issued down: %v", f.down)
	}
}

// Attach a project inventory to the simulated daemon. Plain down discards the
// container evidence; its unlabelled volumes cannot be rediscovered by label.
func removalHost(t *testing.T, f *rvFixture, containers ...listedReplica) *mockStreamRemote {
	t.Helper()
	containers = slices.Clone(containers)
	return &mockStreamRemote{customComposeConfig: true, uploadFn: f.Upload, directoryReply: func(uri string) (int, any) {
		switch uri {
		case allURI, allURI + "&" + projectQuery:
			rows := []any{}
			for _, c := range containers {
				rows = append(rows, map[string]any{"Id": c.ID, "Mounts": c.Mounts, "Labels": map[string]string{"com.docker.compose.project": rvProject}})
			}
			return 200, rows
		case localListURI:
			rows := []any{}
			for name := range f.owners {
				rows = append(rows, directoryVolume(name, ""))
			}
			return 200, map[string]any{"Volumes": rows, "Warnings": nil}
		}
		if name, ok := strings.CutPrefix(uri, directoryAPI+"/volumes/"); ok {
			if _, found := f.owners[name]; !found {
				t.Fatal("unknown volume")
			}
			return 200, directoryVolume(name, "")
		}
		return 0, nil
	}, execFn: func(ctx context.Context, target remote.Target, cmd string) (remote.CommandResult, error) {
		var r remote.CommandResult
		switch {
		case strings.Contains(cmd, "docker volume ls"), strings.Contains(cmd, "docker volume inspect"), strings.HasSuffix(cmd, "docker container ls -aq --no-trunc"):
			t.Fatal("unexpected CLI directory inventory")
		case strings.Contains(cmd, "realpath -e -P -z"):
			for p, data := range f.files {
				if strings.HasSuffix(cmd, "< '"+p+"'") {
					r.Stdout = data
					break
				}
			}
		case strings.Contains(cmd, "print $3, $4, $5"):
			r.Stdout = "8:1 / /\n"
		case strings.Contains(cmd, "docker container ls -aq --no-trunc"):
			if !strings.HasSuffix(cmd, "docker container ls -aq --no-trunc --filter 'label=com.docker.compose.project="+rvProject+"'") || !strings.Contains(cmd, "DOCKER_HOST='unix:///run/test-engine.sock'") {
				t.Fatal("expected all project containers on the bound Engine, including stopped one-offs and orphans")
			}
			for _, c := range containers {
				r.Stdout += c.ID + "\n"
			}
		case strings.Contains(cmd, "docker container inspect"):
			for _, c := range containers {
				if strings.HasSuffix(cmd, " -- '"+c.ID+"'") {
					r.Stdout = projectInspect(t, cmd, c.inspectedReplica)
					return r, nil
				}
			}
			t.Fatal("inspect did not address a current project container by full ID")
		case strings.HasSuffix(cmd, "docker compose -p '"+rvProject+"' down"):
			f.down = append(f.down, "down")
			// The login environment may set COMPOSE_REMOVE_ORPHANS=true. Only an
			// explicit false prevents it from widening this missing-model down.
			removeOrphans := !strings.Contains(cmd, "COMPOSE_REMOVE_ORPHANS=false ")
			containers = slices.DeleteFunc(containers, func(c listedReplica) bool { return removeOrphans || c.oneoff != "True" })
			f.running = slices.ContainsFunc(containers, func(c listedReplica) bool { return c.State.Status == "running" })
		case strings.HasSuffix(cmd, " down --remove-orphans"):
			res, err := f.Exec(ctx, target, cmd)
			if err == nil && res.ExitCode == 0 {
				containers = nil
			}
			return res, err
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

func TestMissingComposePlainDownPreservesVolumes(t *testing.T) {
	for _, oneOff := range []bool{false, true} {
		t.Run(fmt.Sprintf("one-off=%t", oneOff), func(t *testing.T) {
			name := strings.Repeat("ab", 32) // unlabelled anonymous volume
			service := replica("a", "web", "False", true)
			service.State.Status = "running"
			service.Mounts = []replicaMount{{Type: "volume", Name: name, Destination: "/cache", RW: true}}
			containers := []listedReplica{service}
			if oneOff {
				c := replica("b", "retired", "True", false)
				c.Mounts = []replicaMount{}
				containers = append(containers, c)
			}
			f := &rvFixture{files: map[string]string{}, owners: map[string]string{name: ""}, running: true}
			host := removalHost(t, f, containers...)
			ref := driver.WorkloadRef{Target: remote.Target{Username: "root"}, ComposeEngine: testComposeEngine(), ManagedRoot: "/opt/stackpier", Slug: "blog"}
			err := driver.NewDockerComposeDriver(host, f).Remove(t.Context(), driver.RemoveComposeRequest{ControlRequest: driver.ControlRequest{WorkloadRef: ref}})
			_, volumePresent := f.owners[name]
			var removed, verified bool
			for _, call := range host.snapshotCmds() {
				if call.Cmd == "GET "+allURI {
					verified = true
				}
				if strings.HasSuffix(call.Cmd, "rm -rf -- '"+rvDir+"'") {
					removed = true
				}
			}
			if oneOff && (err == nil || !strings.Contains(err.Error(), "verify managed project is absent")) {
				t.Fatalf("expected residual project to veto directory deletion: %v", err)
			}
			if (err != nil) != oneOff || removed == oneOff || !verified || !volumePresent || !slices.Equal(f.down, []string{"down"}) {
				t.Fatalf("err=%v removed=%t verified=%t retained volume=%t down=%v", err, removed, verified, volumePresent, f.down)
			}
		})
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
			{"run --rm even matching external", false, true, "volume", false, false},
			{"run --rm with donor", false, true, "donor", false, false},
			{"run --rm unknown mount type", false, true, "unknown", false, false},
			{"run --rm with bind only", false, true, "bind", true, true},
			{"ordinary volume", false, false, "volume", true, true},
			{"ordinary donor", false, false, "donor", true, true},
			{"explicit purge bind only", true, false, "bind", false, false},
			{"explicit purge with old donor", true, false, "donor", false, false},
		} {
			t.Run(fmt.Sprintf("yaml=%t/%s", yaml, tc.name), func(t *testing.T) {
				f := &rvFixture{files: map[string]string{}, owners: map[string]string{rvExternal: ""}, running: true}
				if yaml {
					f.files[rvDir+"/compose.yaml"] = model
				}
				c := replica("b", "web", "False", true)
				if tc.autoRemove {
					c = replica("b", "web", "True", false)
				}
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
				ref := driver.WorkloadRef{Target: remote.Target{Username: "root"}, ComposeEngine: testComposeEngine(), ManagedRoot: "/opt/stackpier", Slug: "blog"}
				err := d.Remove(t.Context(), driver.RemoveComposeRequest{ControlRequest: driver.ControlRequest{WorkloadRef: ref}, PurgeVolumes: tc.purge})
				if !tc.success {
					var e *apperr.AppError
					if !errors.As(err, &e) || e.Code != apperr.CodeValidationError {
						t.Fatalf("want volume validation failure, got %v", err)
					}
					wantReason := "unsupported"
					if !tc.purge {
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
				residualOneOff := tc.down && !yaml && c.oneoff == "True"
				if (err == nil) != (tc.success && !residualOneOff) || f.running != (!tc.down || residualOneOff) || !slices.Equal(f.down, wantDown) {
					t.Fatalf("err=%v down=%v running=%t residual one-off=%t", err, f.down, f.running, residualOneOff)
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
			ref := driver.WorkloadRef{Target: remote.Target{Username: "root"}, ComposeEngine: testComposeEngine(), ManagedRoot: "/opt/stackpier", Slug: "blog"}
			err := d.Remove(t.Context(), driver.RemoveComposeRequest{ControlRequest: driver.ControlRequest{WorkloadRef: ref}})
			var e *apperr.AppError
			if !errors.As(err, &e) || e.Code != apperr.CodeValidationError || len(f.down) != 0 {
				t.Fatalf("incomplete inspect: err=%v down=%v", err, f.down)
			}
		})
	}
}

// Leaving retired volumes is a successful uninstall, not a partial purge.
func TestComposeOrdinaryRemovePreservesRetiredVolumes(t *testing.T) {
	owners := map[string]string{rvOld: rvProject, rvCurrent: rvProject, rvExternal: "", rvForeign: "neighbor"}
	f := &rvFixture{files: map[string]string{rvDir + "/compose.yaml": rvRevision(t, false)}, owners: maps.Clone(owners), running: true}
	ref := driver.WorkloadRef{Target: remote.Target{Username: "root"}, ComposeEngine: testComposeEngine(), ManagedRoot: "/opt/stackpier", Slug: "blog"}
	err := driver.NewDockerComposeDriver(publishedVolumeHost(t, f), f).Remove(t.Context(), driver.RemoveComposeRequest{
		ControlRequest: driver.ControlRequest{WorkloadRef: ref},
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
