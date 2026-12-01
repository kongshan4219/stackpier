package driver_test

import (
	"context"
	"strings"
	"testing"

	"github.com/kongshan4219/stackpier/internal/remote"
	"github.com/kongshan4219/stackpier/internal/workload/driver"
)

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
