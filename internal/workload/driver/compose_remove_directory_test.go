package driver_test

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"os/exec"
	"strings"
	"testing"
	"text/template"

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
		{"confirmed absent history CLI diagnostic", "history", "volume", backing, "", "", "absent-cli", true, true},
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
			}, execFn: func(_ context.Context, _ remote.Target, cmd string) (remote.CommandResult, error) {
				var r remote.CommandResult
				switch {
				case isDockerProbeCmd(cmd):
					return formatDockerProbeOutput(dockerProbeSpec{uid: 0, dockerBin: true, directCompose: true, directInfoOK: true}), nil
				case isComposePathCheckCmd(cmd):
					r.Stdout = "COMPOSE_FILE_EXISTS=false\nENV_FILE_EXISTS=false\n"
				case strings.HasSuffix(cmd, " down"):
					down = true
				case strings.HasSuffix(cmd, "docker container ls -aq --no-trunc"):
					if !down {
						t.Fatal("expected survivor inventory after down")
					}
					if tc.fault == "list" {
						r.ExitCode = 1
					} else if tc.phase == "survivor" {
						r.Stdout = c.ID
						if tc.fault == "list-warning" {
							r.Stderr = "partial list"
						} else if tc.fault == "list-duplicate" {
							r.Stdout += "\n" + c.ID
						}
					}
				case strings.Contains(cmd, "docker container ls -aq --filter ") && tc.fault == "project-list-warning":
					r.Stderr = "partial list"
				case strings.Contains(cmd, "docker container ls -aq --no-trunc --filter "):
					if tc.phase == "project" && !down {
						r.Stdout = c.ID
					}
				case strings.Contains(cmd, "docker container inspect"):
					r.Stdout = projectInspect(t, cmd, c.inspectedReplica)
					if tc.fault == "inspect-warning" {
						r.Stderr = "partial inspection"
					}
				case strings.Contains(cmd, "docker volume ls"):
					if !down || !strings.HasSuffix(cmd, "docker volume ls -q --filter driver=local") {
						t.Fatal("directory check must read only local volume names on the bound Engine after down")
					}
					if tc.phase == "idle-local" {
						r.Stdout = "data\n"
					}
					switch tc.fault {
					case "volume-list-failed":
						r.ExitCode = 1
					case "volume-list-warning":
						r.Stderr = "partial list"
					case "volume-list-invalid":
						r.Stdout = "foo bad\n"
					}
				case strings.Contains(cmd, "docker volume inspect"):
					if tc.phase == "idle" || !strings.HasSuffix(cmd, " -- 'data'") {
						t.Fatal("inspected unrelated idle volume")
					}
					inspected = true
					if tc.fault == "modern" && strings.Contains(cmd, "DOCKER_API_VERSION=") {
						r.ExitCode = 1
						r.Stderr = "client API version too old"
						break
					}
					if tc.fault == "absent" || tc.fault == "absent-cli" || tc.fault == "denied" {
						r.ExitCode = 1
						r.Stderr = "Error response from daemon: get data: no such volume"
						if tc.fault == "absent-cli" {
							r.Stderr = "Error: No such volume: data"
						}
						if tc.fault == "denied" {
							r.Stderr = "permission denied"
						}
						break
					}
					device := tc.device
					if tc.fault == "changed device" && down {
						device = rvDir
					}
					opts := map[string]string{}
					if device != "" {
						opts = map[string]string{"type": "none", "device": device, "o": "ro,rbind,private-option"}
					}
					_, format, _ := strings.Cut(cmd, "inspect --format '")
					format, _, _ = strings.Cut(format, "' -- ")
					tpl := template.Must(template.New("volume").Funcs(template.FuncMap{"json": func(v any) (string, error) { b, e := json.Marshal(v); return string(b), e }, "split": strings.Split}).Parse(format))
					var b bytes.Buffer
					scope := "local"
					if tc.fault == "cluster" {
						scope = "cluster"
					}
					if err := tpl.Execute(&b, map[string]any{"Name": "data", "Driver": "local", "Scope": scope, "Mountpoint": backing, "Options": opts}); err != nil {
						t.Fatal(err)
					}
					r.Stdout = b.String()
					if strings.Contains(r.Stdout, "private-option") {
						t.Fatal("volume backing projection exposed unrelated options")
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
			ref := driver.WorkloadRef{ComposeEngine: testComposeEngine(), ManagedRoot: "/opt/stackpier", Slug: "blog"}
			req := driver.RemoveComposeRequest{ControlRequest: driver.ControlRequest{WorkloadRef: ref}}
			if tc.phase == "history" {
				req.ObservedVolumes = []string{"data"}
			}
			err := driver.NewDockerComposeDriver(host, nil).Remove(t.Context(), req)
			if (err == nil) != tc.wantRemove || down != tc.wantDown || removed != tc.wantRemove {
				t.Fatalf("err=%v down=%t removed=%t volume inspected=%t", err, down, removed, inspected)
			}
		})
	}
}
