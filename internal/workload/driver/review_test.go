package driver_test

import (
	"context"
	"net/http"
	"strings"
	"testing"

	"github.com/kongshan4219/stackpier/internal/apperr"
	"github.com/kongshan4219/stackpier/internal/remote"
	"github.com/kongshan4219/stackpier/internal/workload/driver"
)

func TestRemoveMountProbeFailure(t *testing.T) {
	for _, kind := range []string{"service", "timer", "compose", "compose without yaml"} {
		for _, phase := range []string{"before teardown", "after teardown"} {
			t.Run(kind+"/"+phase, func(t *testing.T) {
				tornDown, removed := false, false
				rm := &mockStreamRemote{customCheck: true, execFn: func(_ context.Context, _ remote.Target, cmd string) (remote.CommandResult, error) {
					switch {
					case strings.Contains(cmd, "CAP_SYSTEMD="):
						return preflightResponse(true, 0, true), nil
					case isDockerProbeCmd(cmd):
						return formatDockerProbeOutput(dockerProbeSpec{uid: 0, directCompose: true, directInfoOK: true}), nil
					case isComposePathCheckCmd(cmd):
						if kind == "compose without yaml" {
							return remote.CommandResult{Stdout: "COMPOSE_FILE_EXISTS=false\nENV_FILE_EXISTS=false"}, nil
						}
						return remote.CommandResult{Stdout: "COMPOSE_FILE_EXISTS=true\nENV_FILE_EXISTS=true"}, nil
					case strings.Contains(cmd, "systemctl show --all -p Id"):
						return managedTimerIdentity(cmd), nil
					case strings.Contains(cmd, "/proc/self/mountinfo"):
						if phase == "before teardown" || tornDown {
							return remote.CommandResult{}, &remote.TimeoutError{Message: "mount probe timed out"}
						}
					case strings.Contains(cmd, "daemon-reload"), strings.Contains(cmd, " down"):
						tornDown = true
					case strings.Contains(cmd, "rm -rf -- '/opt/stackpier/workloads/demo'"):
						removed = true
					}
					return remote.CommandResult{}, nil
				}}
				req := driver.ControlRequest{WorkloadRef: driver.WorkloadRef{ComposeEngine: testComposeEngine(), Target: rootTarget(), ManagedRoot: "/opt/stackpier", Slug: "demo"}}
				var err error
				switch kind {
				case "service":
					err = driver.NewSystemdDriver(rm, nil).Remove(t.Context(), req)
				case "timer":
					err = driver.NewSystemdDriver(rm, nil).RemoveTimer(t.Context(), req)
				default:
					err = driver.NewDockerComposeDriver(rm, nil).Remove(t.Context(), driver.RemoveComposeRequest{ControlRequest: req})
				}
				assertAppErr(t, err, http.StatusGatewayTimeout, apperr.CodeSSHTimeout)
				if removed || phase == "before teardown" && rm.streamCalls != 0 {
					t.Fatalf("unsafe remove: removed=%t action calls=%d", removed, rm.streamCalls)
				}
			})
		}
	}
}

func TestReviewGuards(t *testing.T) {
	ctx := context.Background()
	ref := driver.WorkloadRef{Target: rootTarget(), ManagedRoot: "/opt/app..data", Slug: "demo"}
	for _, tc := range []struct {
		name, identity string
		fail           bool
	}{
		{"remove double dot", "Id=stackpier-demo.service\nLoadState=not-found\nFragmentPath=", false},
		{"alias", "Id=other.service\nLoadState=loaded\nFragmentPath=/etc/systemd/system/stackpier-demo.service", true},
		{"foreign fragment", "Id=stackpier-demo.service\nLoadState=loaded\nFragmentPath=/usr/lib/systemd/system/demo.service", true},
		{"incomplete identity", "LoadState=loaded", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rm := &mockStreamRemote{execFn: func(_ context.Context, _ remote.Target, cmd string) (remote.CommandResult, error) {
				if strings.Contains(cmd, "CAP_SYSTEMD=") {
					return preflightResponse(true, 0, true), nil
				}
				return remote.CommandResult{Stdout: tc.identity}, nil
			}}
			rm.customCheck = true
			drv := driver.NewSystemdDriver(rm, nil)
			req := driver.ControlRequest{WorkloadRef: ref}
			if tc.fail {
				for _, action := range []func(context.Context, driver.ControlRequest) (string, error){drv.Start, drv.Stop, drv.Restart} {
					if _, err := action(ctx, req); err == nil {
						t.Fatal("control accepted invalid identity")
					}
				}
				if _, err := drv.ReadLogs(ctx, driver.ReadLogsRequest{WorkloadRef: ref}); err == nil {
					t.Fatal("journal read accepted invalid identity")
				}
			}
			err := drv.Remove(ctx, req)
			if (err != nil) != tc.fail || tc.fail && rm.streamCalls != 0 {
				t.Fatalf("remove error=%v, action count=%d", err, rm.streamCalls)
			}
		})
	}
	t.Run("binary path preflight before mutations", func(t *testing.T) {
		rm := &mockStreamRemote{execFn: func(_ context.Context, _ remote.Target, cmd string) (remote.CommandResult, error) {
			if strings.Contains(cmd, "CAP_SYSTEMD=") {
				return preflightResponse(true, 0, true), nil
			}
			if strings.Contains(cmd, "stat ") && strings.Contains(cmd, "config/nested/file") && strings.Contains(cmd, "releases/art/app") {
				return remote.CommandResult{ExitCode: 1}, nil
			}
			return remote.CommandResult{Stdout: "Id=stackpier-demo.service\nLoadState=not-found\nFragmentPath="}, nil
		}}
		rm.customCheck = true
		_, err := driver.NewSystemdDriver(rm, nil).DeployBinary(ctx, driver.DeployBinaryRequest{WorkloadRef: ref, ArtifactID: "art", ArtifactFilename: "app", ArtifactSHA256: sha256Hex(nil), ArtifactContent: strings.NewReader(""), ConfigFiles: []driver.ConfigFile{{Path: "config/nested/file"}}})
		if err == nil || rm.streamCalls != 0 || rm.uploadCalls != 0 {
			t.Fatalf("error=%v actions=%d uploads=%d", err, rm.streamCalls, rm.uploadCalls)
		}
	})
	t.Run("deploy mismatch", func(t *testing.T) {
		rm := &mockStreamRemote{execFn: func(_ context.Context, _ remote.Target, cmd string) (remote.CommandResult, error) {
			if strings.Contains(cmd, "CAP_SYSTEMD=") {
				return preflightResponse(true, 0, true), nil
			}
			return remote.CommandResult{Stdout: "Id=stackpier-demo.service\nFragmentPath=/etc/systemd/system/stackpier-demo.service\nLoadState=loaded\nActiveState=inactive\nSubState=dead"}, nil
		}}
		_, err := driver.NewSystemdDriver(rm, nil).DeploySystemdService(ctx, driver.DeploySystemdServiceRequest{WorkloadRef: ref, ExecStart: "/bin/true"})
		if err == nil || rm.uploadCalls == 0 {
			t.Fatalf("deploy error=%v, uploads=%d", err, rm.uploadCalls)
		}
	})
}
