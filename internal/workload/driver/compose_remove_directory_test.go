package driver_test

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os/exec"
	"slices"
	"strings"
	"testing"

	"github.com/kongshan4219/stackpier/internal/remote"
	"github.com/kongshan4219/stackpier/internal/workload/driver"
)

// Exercise Remove itself: project mounts disappear at down, unlike a stopped,
// read-only third-party container. Directory clearance also needs backing paths
// of local volumes which were never recorded or already lost their last mount.
func TestRemoveChecksDirectoryReferences(t *testing.T) {
	const backing = "/var/lib/docker/volumes/data/_data"
	for _, tc := range []struct {
		name, phase, kind, source, device, mountTable, fault string
		wantDown, wantRemove                                 bool
	}{
		{"empty replacement Engine", "idle", "", "", "", "", "replacement", true, false},
		{"no duplex available", "idle", "", "", "", "", "no-duplex", true, false},
		{"remaining project network", "idle", "", "", "", "", "network", true, false},
		{"remaining project container", "idle", "", "", "", "", "container", true, false},
		{"Warnings omitted", "idle", "", "", "", "", "missing-warnings", true, false},
		{"duplicate Warnings", "idle", "", "", "", "", "duplicate-warnings", true, false},
		{"large complete local volume list", "idle", "", "", "", "", "large-list", true, true},
		{"missing local volume options", "history", "volume", backing, "", "", "missing-options", true, false},
		{"unrecognized local filesystem", "history", "volume", backing, "", "", "non-bind", true, false},
		{"200 with Warnings despite silent CLI", "idle", "", "", "", "", "api-warnings", true, false},
		{"directory", "survivor", "bind", rvDir, "", "", "", true, false},
		{"ancestor", "survivor", "bind", "/opt/stackpier", "", "", "", true, false},
		{"child", "survivor", "bind", rvDir + "/file", "", "", "", true, false},
		{"unrelated sibling", "survivor", "bind", rvDir + "-db", "", "", "", true, true},
		{"volume source", "survivor", "volume", rvDir + "/source", "", "", "", true, false},
		{"bind device", "survivor", "volume", backing, rvDir, "", "", true, false},
		{"last project attachment", "project", "volume", backing, rvDir, "", "", false, false},
		{"project volume rechecked after down", "project", "volume", backing, "", "", "changed device", true, false},
		{"previously observed detached volume", "history", "volume", backing, rvDir + "/data", "", "", true, false},
		{"confirmed absent history", "history", "volume", backing, "", "", "absent", true, true},
		{"unconfirmed 404 diagnostic", "history", "volume", backing, "", "", "absent-cli", true, false},
		{"cluster fallback is not the local volume", "history", "volume", backing, "", "", "cluster", true, false},
		{"directory inspection negotiates current Engine API", "history", "volume", backing, "", "", "modern", true, true},
		{"inspect failed is not absence", "history", "volume", backing, "", "", "denied", true, false},
		{"unrecorded idle local bind device", "idle-local", "", "", rvDir + "/lost-data", "", "", true, false},
		{"unrecorded idle local bind alias", "idle-local", "", "", "/private-alias", "8:1 " + rvDir + " /private-alias\n", "", true, false},
		{"unrecorded local sibling is safe", "idle-local", "", "", rvDir + "-backup", "", "", true, true},
		{"unreadable local volume list", "idle-local", "", "", "", "", "volume-list-failed", true, false},
		{"incomplete local volume list", "idle-local", "", "", "", "", "volume-list-warning", true, false},
		{"malformed local volume list", "idle-local", "", "", "", "", "volume-list-invalid", true, false},
		{"unreadable idle volume backing", "idle-local", "", "", "", "", "denied", true, false},
		{"listed volume disappeared before inspect", "idle-local", "", "", "", "", "absent", true, false},
		{"third-party idle plugin not inspected", "idle", "", "", "", "", "", true, true},
		{"unconfirmed project absence", "survivor", "bind", "/private", "", "", "project-list-warning", true, false},
		{"duplicate container in global list", "survivor", "bind", "/private", "", "", "list-duplicate", true, false},
		{"partial global list with warning", "survivor", "bind", "/private", "", "", "list-warning", true, false},
		{"partial container inspection with warning", "survivor", "bind", "/private", "", "", "inspect-warning", true, false},
		{"failed global list", "survivor", "bind", "/private", "", "", "list", true, false},
		{"unreadable host path", "survivor", "bind", "/private", "", "", "realpath", true, false},
		{"unverifiable symbolic path", "survivor", "bind", "/private", "", "", "symlink", true, false},
		{"mountinfo unavailable", "survivor", "bind", "/private", "", "", "mountinfo", true, false},
		{"unrelated Docker network namespace", "survivor", "bind", "/private", "", "net:[4026532695] /run/docker/netns/fixture rw shared:2 - nsfs nsfs rw", "raw-mountinfo", true, true},
		{"namespace does not mask directory alias", "survivor", "bind", "/private", "", "net:[4026532695] /run/docker/netns/fixture rw - nsfs nsfs rw\n42 1 8:1 " + rvDir + " /private rw - ext4 /dev/root rw", "raw-mountinfo", true, false},
		{"namespace-like root on another filesystem", "survivor", "bind", "/private", "", "net:[4026532695] /run/docker/netns/fixture rw - ext4 /dev/root rw", "raw-mountinfo", true, false},
		{"malformed namespace identity", "survivor", "bind", "/private", "", "net:[x] /run/docker/netns/fixture rw - nsfs nsfs rw", "raw-mountinfo", true, false},
		{"invalid mountinfo", "survivor", "bind", "/private", "", "garbled\n", "", true, false},
		{"bind alias to directory", "survivor", "bind", "/alias/file", "", "8:1 " + rvDir + " /alias\n", "", true, false},
		{"alias of directory ancestor", "survivor", "bind", "/alias", "", "8:1 /opt/stackpier /alias\n", "", true, false},
		{"workload under bind mount", "survivor", "bind", "/other/workloads/blog/data", "", "8:1 /other /opt/stackpier\n", "", true, false},
		{"nested recursive bind alias", "survivor", "bind", "/private", "", "8:1 " + rvDir + " /private/nested\\040mount\n", "", true, false},
		{"bind alias to sibling", "survivor", "bind", "/alias", "", "8:1 " + rvDir + "-db /alias\n", "", true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := replica("d", "web", "False", true)
			c.Mounts = []replicaMount{{Type: tc.kind, Name: "data", Source: tc.source, Destination: "/ro", RW: false}}
			var down, removed, inspected bool
			var manifest []byte
			host := &mockStreamRemote{uploadFn: func(_ context.Context, _ remote.Target, p string, src io.Reader) error {
				var err error
				manifest, err = io.ReadAll(src)
				return err
			}, directoryReply: func(uri string) (int, any) {
				switch uri {
				case directoryAPI + "/info":
					if tc.fault == "replacement" {
						return 200, map[string]string{"ID": "replacement"}
					}
				case allURI:
					if !down {
						t.Fatal("survivor inventory before down")
					}
					if tc.fault == "list" {
						return 500, nil
					}
					if tc.fault == "list-warning" {
						return 200, nil
					}
					if tc.phase == "survivor" {
						row := map[string]any{"Id": c.ID, "Mounts": c.Mounts}
						if tc.fault == "inspect-warning" {
							delete(row, "Mounts")
						}
						rows := []any{row}
						if tc.fault == "list-duplicate" {
							rows = append(rows, row)
						}
						return 200, rows
					}
				case directoryAPI + "/networks?" + projectQuery:
					if tc.fault == "network" {
						return 200, []any{map[string]string{"Id": "residual"}}
					}
				case allURI + "&" + projectQuery:
					if tc.fault == "container" {
						return 200, []any{map[string]string{"Id": c.ID}}
					}
					if tc.fault == "project-list-warning" {
						return 200, nil
					}
				case localListURI:
					switch tc.fault {
					case "missing-warnings":
						return 200, map[string]any{"Volumes": []any{}}
					case "duplicate-warnings":
						return 200, json.RawMessage(`{"Volumes":[],"Warnings":["private diagnostic"],"Warnings":null}`)
					case "large-list":
						rows := []any{}
						for i := range 68 {
							rows = append(rows, map[string]any{"Name": fmt.Sprintf("data%d", i), "Labels": map[string]string{"private diagnostic": strings.Repeat("x", 64<<10)}})
						}
						return 200, map[string]any{"Volumes": rows, "Warnings": []string{}}
					}
					if tc.fault == "volume-list-failed" {
						return 500, nil
					}
					if tc.fault == "volume-list-warning" || tc.fault == "api-warnings" {
						return 200, map[string]any{"Volumes": []any{}, "Warnings": []string{"private diagnostic"}}
					}
					if tc.phase == "idle-local" {
						name := "data"
						if tc.fault == "volume-list-invalid" {
							name = "foo bad"
						}
						return 200, map[string]any{"Volumes": []any{directoryVolume(name, tc.device)}, "Warnings": nil}
					}
				case directoryAPI + "/volumes/data":
					inspected = true
					switch tc.fault {
					case "absent":
						return 404, map[string]string{"message": "get data: no such volume"}
					case "absent-cli":
						return 404, map[string]string{"message": "Error: No such volume: data"}
					case "denied":
						return 403, nil
					}
					device := tc.device
					if tc.fault == "changed device" && down {
						device = rvDir
					}
					v := directoryVolume("data", device)
					if tc.fault == "missing-options" {
						delete(v, "Options")
					}
					if tc.fault == "non-bind" {
						v["Options"] = map[string]string{"type": "nfs", "device": "private diagnostic"}
					}
					if tc.fault == "cluster" {
						v["Scope"] = "cluster"
					}
					return 200, v
				}
				if name, ok := strings.CutPrefix(uri, directoryAPI+"/volumes/"); ok && tc.fault == "large-list" {
					return 200, directoryVolume(name, "")
				}
				return 0, nil
			}, execFn: func(_ context.Context, _ remote.Target, cmd string) (remote.CommandResult, error) {
				var r remote.CommandResult
				switch {
				case isDockerProbeCmd(cmd):
					return formatDockerProbeOutput(dockerProbeSpec{uid: 0, dockerBin: true, directCompose: true, directInfoOK: true}), nil
				case isComposePathCheckCmd(cmd):
					r.Stdout = "COMPOSE_FILE_EXISTS=false\nENV_FILE_EXISTS=false\n"
				case strings.HasSuffix(cmd, " down"):
					down = true
				case strings.Contains(cmd, "docker container ls -aq --no-trunc --filter "):
					if tc.phase == "project" && !down {
						r.Stdout = c.ID
					}
				case strings.Contains(cmd, "docker container inspect"):
					r.Stdout = projectInspect(t, cmd, c.inspectedReplica)
					if down {
						t.Fatal("CLI survivor inspection after down")
					}
				case strings.Contains(cmd, "realpath -e -P -z"):
					r.Stdout = string(manifest)
					if tc.fault == "realpath" {
						r.ExitCode = 1
					} else if tc.fault == "symlink" {
						r.Stdout = rvDir + "\x00"
					}
				case strings.Contains(cmd, "print $3, $4, $5"):
					if tc.fault == "raw-mountinfo" {
						sh, err := exec.LookPath("sh")
						if err != nil {
							t.Skip("requires POSIX sh and awk")
						}
						probe := exec.Command(sh, "-c", strings.TrimSuffix(cmd, " /proc/self/mountinfo"))
						probe.Stdin = strings.NewReader("30 1 8:1 / / rw - ext4 /dev/root rw\n41 1 0:4 " + tc.mountTable + "\n")
						b, err := probe.CombinedOutput()
						if err != nil {
							t.Fatalf("mountinfo projection: %s: %v", b, err)
						}
						r.Stdout = string(b)
						if tc.name == "unrelated Docker network namespace" && !strings.Contains(r.Stdout, "0:4 /net:[4026532695] /run/docker/netns/fixture\n") {
							t.Fatal("lost the network namespace identity or mount point")
						}
					} else {
						r.Stdout = "8:1 / /\n" + tc.mountTable
					}
					if tc.fault == "mountinfo" {
						r.ExitCode = 1
					}
				case strings.HasSuffix(cmd, "rm -rf -- '"+rvDir+"'"):
					removed = true
				}
				return r, nil
			}}
			ref := driver.WorkloadRef{Target: remote.Target{Username: "root"}, ComposeEngine: testComposeEngine(), ManagedRoot: "/opt/stackpier", Slug: "blog"}
			req := driver.RemoveComposeRequest{ControlRequest: driver.ControlRequest{WorkloadRef: ref}}
			if tc.phase == "history" {
				req.ObservedVolumes = []string{"data"}
			}
			var out strings.Builder
			req.Output = &out
			var executor remote.Executor = host
			if tc.fault == "no-duplex" {
				executor = struct{ remote.Executor }{host}
			}
			err := driver.NewDockerComposeDriver(executor, host).Remove(t.Context(), req)
			if text := out.String() + fmt.Sprint(err); strings.Contains(text, "private diagnostic") || strings.Contains(text, "private-option") {
				t.Fatal("Engine output escaped directory check")
			}
			if tc.fault == "replacement" || tc.fault == "api-warnings" {
				want := []string{"GET /version", "GET " + directoryAPI + "/info"}
				if tc.fault == "api-warnings" {
					want = append(want, "GET "+allURI, "GET "+localListURI)
				}
				var got []string
				for _, c := range host.snapshotCmds() {
					if strings.HasPrefix(c.Cmd, "GET ") {
						got = append(got, c.Cmd)
					}
				}
				if !slices.Equal(got, want) {
					t.Fatalf("did not stop at veto: %q", got)
				}
			}
			if (err == nil) != tc.wantRemove || down != tc.wantDown || removed != tc.wantRemove {
				t.Fatalf("err=%v down=%t removed=%t volume inspected=%t", err, down, removed, inspected)
			}
		})
	}
}
