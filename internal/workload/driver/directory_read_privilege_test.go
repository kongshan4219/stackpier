package driver_test

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/kongshan4219/stackpier/internal/remote"
	"github.com/kongshan4219/stackpier/internal/workload/driver"
)

func TestDirectoryReadPrivilege(t *testing.T) {
	// D and S are direct and sudo reads of the same private manifest. The
	// mount table and workload directory removal must retain the file identity.
	for _, tc := range []struct {
		name, direct, elevated, wantReads        string
		useSudo, capSudo, mountAlias, wantRemove bool
	}{
		{"direct read sufficient despite restricted sudo", "ok", "denied", "D", true, true, false, true},
		{"authorized traversal retry", "denied", "ok", "DS", true, true, false, true},
		{"configuration disallows retry", "denied", "ok", "D", false, true, false, false},
		{"probe disallows retry", "denied", "ok", "D", true, false, false, false},
		{"failed authorized retry", "denied", "denied", "DS", true, true, false, false},
		{"direct mismatch veto", "mismatch", "ok", "D", true, true, false, false},
		{"direct warning veto", "warning", "ok", "D", true, true, false, false},
		{"transport failure veto", "transport", "ok", "D", true, true, false, false},
		{"retry mismatch veto", "denied", "mismatch", "DS", true, true, false, false},
		{"retry warning veto", "denied", "warning", "DS", true, true, false, false},
		{"mount alias veto", "ok", "ok", "D", false, true, true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			host := &mockStreamRemote{directoryReply: func(uri string) (int, any) {
				if uri == directoryAPI+"/volumes/data" {
					return 200, directoryVolume("data", "")
				}
				return 0, nil
			}}
			var reads, directCmd string
			var removed bool
			host.execFn = func(_ context.Context, _ remote.Target, cmd string) (remote.CommandResult, error) {
				var r remote.CommandResult
				switch {
				case isDockerProbeCmd(cmd):
					return formatDockerProbeOutput(dockerProbeSpec{uid: 0, capSudo: tc.capSudo, dockerBin: true, directCompose: true, directInfoOK: true}), nil
				case isComposePathCheckCmd(cmd):
					r.Stdout = "COMPOSE_FILE_EXISTS=false\nENV_FILE_EXISTS=false\n"
				case strings.Contains(cmd, "realpath -e -P -z --"):
					result := tc.direct
					if strings.Contains(cmd, "sudo -n realpath") {
						reads += "S"
						result = tc.elevated
						if strings.Replace(cmd, "sudo -n realpath", "realpath", 1) != directCmd {
							t.Error("sudo read is not a retry of the same realpath command and manifest")
						}
					} else {
						reads += "D"
						directCmd = cmd
					}
					manifest, ok := host.uploadedBySuffix("/paths")
					if !ok {
						t.Fatal("missing path manifest")
					}
					r.Stdout = string(manifest.Content)
					switch result {
					case "ok":
					case "denied":
						r = remote.CommandResult{ExitCode: 123, Stderr: "realpath: fixture: Permission denied\n"}
					case "warning":
						r.Stderr = "fixture warning"
					case "mismatch":
						r.Stdout = "/different\x00"
					case "transport":
						return r, errors.New("fixture transport failure")
					default:
						t.Fatalf("bad fixture %q", result)
					}
				case strings.Contains(cmd, "print $3, $4, $5"):
					r.Stdout = "8:1 / /\n"
					if tc.mountAlias {
						r.Stdout += "8:1 " + rvDir + " /var/lib/docker/volumes/data/_data\n"
					}
				case strings.HasSuffix(cmd, "rm -rf -- '"+rvDir+"'"):
					removed = true
				}
				if !isDockerProbeCmd(cmd) && !strings.Contains(cmd, "realpath -e -P -z --") && strings.Contains(cmd, "sudo -n ") {
					t.Fatalf("unexpected elevation: %s", cmd)
				}
				return r, nil
			}
			ref := driver.WorkloadRef{ComposeEngine: testComposeEngine(), ManagedRoot: "/opt/stackpier", Slug: "blog", Target: remote.Target{Username: "root"}}
			req := driver.RemoveComposeRequest{ControlRequest: driver.ControlRequest{WorkloadRef: ref}, ObservedVolumes: []string{"data"}}
			err := driver.NewDockerComposeDriver(host, host).Remove(t.Context(), req)
			wantRemove := tc.direct == "ok" && !tc.mountAlias
			if reads != "D" || removed != wantRemove || (err == nil) != wantRemove {
				t.Fatalf("reads=%s removed=%t err=%v", reads, removed, err)
			}
		})
	}
}
