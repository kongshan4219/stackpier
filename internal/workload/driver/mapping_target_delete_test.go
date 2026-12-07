package driver

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"testing"

	"github.com/kongshan4219/stackpier/internal/apperr"
	"github.com/kongshan4219/stackpier/internal/remote"
)

type deleteTargetFakeRemote struct {
	commands    []string
	checkStdout string
	checkStderr string
	checkExit   int
	checkErr    error
	delStdout   string
	delStderr   string
	delExit     int
	delErr      error
}

func (f *deleteTargetFakeRemote) FetchHostKey(_ context.Context, _ remote.Target) (string, error) {
	return "SHA256:fixture", nil
}

func (f *deleteTargetFakeRemote) Exec(_ context.Context, _ remote.Target, cmd string) (remote.CommandResult, error) {
	f.commands = append(f.commands, cmd)
	if strings.Contains(cmd, "STACKPIER_SYNC_PROBE") {
		return remote.CommandResult{Stdout: "UID=0\nCAP_SUDO=true\n"}, nil
	}
	if strings.Contains(cmd, "STACKPIER_CHECK_MAPPING_TARGET") {
		if f.checkErr != nil {
			return remote.CommandResult{}, f.checkErr
		}
		if f.checkExit != 0 || f.checkStderr != "" {
			return remote.CommandResult{ExitCode: f.checkExit, Stdout: f.checkStdout, Stderr: f.checkStderr}, nil
		}
		out := f.checkStdout
		if out == "" {
			out = "STACKPIER_MAPPING_READY\n"
		}
		return remote.CommandResult{Stdout: out}, nil
	}
	if strings.Contains(cmd, "STACKPIER_DELETE_MAPPING_TARGET") {
		if f.delErr != nil {
			return remote.CommandResult{}, f.delErr
		}
		if f.delExit != 0 || f.delStderr != "" {
			return remote.CommandResult{ExitCode: f.delExit, Stdout: f.delStdout, Stderr: f.delStderr}, nil
		}
		out := f.delStdout
		if out == "" {
			out = "STACKPIER_MAPPING_DELETED\n"
		}
		return remote.CommandResult{Stdout: out}, nil
	}
	return remote.CommandResult{}, nil
}

func TestDeleteMappingTarget_DefenseAssertionsZeroRemoteCommands(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name string
		req  DeleteMappingTargetRequest
	}{
		{
			name: "outside managed workload dir",
			req: DeleteMappingTargetRequest{
				ManagedRoot:  "/opt/stackpier",
				WorkloadSlug: "app",
				TargetPath:   "/etc/passwd",
				Kind:         "file",
			},
		},
		{
			name: "workload dir itself",
			req: DeleteMappingTargetRequest{
				ManagedRoot:  "/opt/stackpier",
				WorkloadSlug: "app",
				TargetPath:   "/opt/stackpier/workloads/app",
				Kind:         "directory",
			},
		},
		{
			name: "sibling workload dir",
			req: DeleteMappingTargetRequest{
				ManagedRoot:  "/opt/stackpier",
				WorkloadSlug: "app",
				TargetPath:   "/opt/stackpier/workloads/app2/config/a.conf",
				Kind:         "file",
			},
		},
		{
			name: "dotdot traversal",
			req: DeleteMappingTargetRequest{
				ManagedRoot:  "/opt/stackpier",
				WorkloadSlug: "app",
				TargetPath:   "/opt/stackpier/workloads/app/../other/a.conf",
				Kind:         "file",
			},
		},
		{
			name: "invalid kind",
			req: DeleteMappingTargetRequest{
				ManagedRoot:  "/opt/stackpier",
				WorkloadSlug: "app",
				TargetPath:   "/opt/stackpier/workloads/app/config/a.conf",
				Kind:         "symlink",
			},
		},
		{
			name: "control character in path",
			req: DeleteMappingTargetRequest{
				ManagedRoot:  "/opt/stackpier",
				WorkloadSlug: "app",
				TargetPath:   "/opt/stackpier/workloads/app/config/a\n.conf",
				Kind:         "file",
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			fake := &deleteTargetFakeRemote{}
			drv := NewSystemdDriver(fake, nil)
			tc.req.Target = remote.Target{ServerID: "srv-1", Host: "127.0.0.1", Port: 22, Username: "root"}
			res, err := drv.DeleteMappingTarget(context.Background(), tc.req)
			if err == nil {
				t.Fatalf("expected validation error, got nil (res=%+v)", res)
			}
			if len(fake.commands) != 0 {
				t.Fatalf("defense assertion violated: sent %d remote commands: %v", len(fake.commands), fake.commands)
			}
		})
	}
}

func TestDeleteMappingTarget_Outcomes(t *testing.T) {
	t.Parallel()
	baseReq := func() DeleteMappingTargetRequest {
		return DeleteMappingTargetRequest{
			Target:       remote.Target{ServerID: "srv-1", Host: "127.0.0.1", Port: 22, Username: "root"},
			ManagedRoot:  "/opt/stackpier",
			WorkloadSlug: "app",
			TargetPath:   "/opt/stackpier/workloads/app/config/app.toml",
			Kind:         "file",
		}
	}

	t.Run("deleted file", func(t *testing.T) {
		t.Parallel()
		fake := &deleteTargetFakeRemote{}
		drv := NewSystemdDriver(fake, nil)
		res, err := drv.DeleteMappingTarget(context.Background(), baseReq())
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if res.Result != MappingDeleteResultDeleted {
			t.Fatalf("Result = %q, want deleted", res.Result)
		}
		if len(fake.commands) != 3 {
			t.Fatalf("expected probe + check + delete (3 cmds), got %d", len(fake.commands))
		}
		if !strings.Contains(fake.commands[2], "rm -f --") || !strings.Contains(fake.commands[2], "rmdir --") {
			t.Fatalf("delete command missing expected file rm and empty-parent rmdir: %s", fake.commands[2])
		}
	})

	t.Run("absent on inspection skips delete command", func(t *testing.T) {
		t.Parallel()
		fake := &deleteTargetFakeRemote{checkStdout: "STACKPIER_MAPPING_ABSENT\n"}
		drv := NewSystemdDriver(fake, nil)
		res, err := drv.DeleteMappingTarget(context.Background(), baseReq())
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if res.Result != MappingDeleteResultAbsent {
			t.Fatalf("Result = %q, want absent", res.Result)
		}
		if len(fake.commands) != 2 {
			t.Fatalf("expected only probe + check (2 cmds), got %d", len(fake.commands))
		}
	})

	t.Run("mount point or type conflict blocks delete", func(t *testing.T) {
		t.Parallel()
		fake := &deleteTargetFakeRemote{
			checkExit:   1,
			checkStderr: "STACKPIER_MAPPING_CONFLICT|mount_point|/opt/stackpier/workloads/app/config/app.toml\n",
		}
		drv := NewSystemdDriver(fake, nil)
		res, err := drv.DeleteMappingTarget(context.Background(), baseReq())
		var appErr *apperr.AppError
		if !errors.As(err, &appErr) || appErr.Status != http.StatusConflict {
			t.Fatalf("err = %v, want 409 CONFLICT", err)
		}
		if res.Result != MappingDeleteResultConflict {
			t.Fatalf("Result = %q, want conflict", res.Result)
		}
		if len(fake.commands) != 2 {
			t.Fatalf("delete command must not run on conflict, got %d cmds", len(fake.commands))
		}
	})

	t.Run("CheckOccupied hook rejects with conflict before delete", func(t *testing.T) {
		t.Parallel()
		fake := &deleteTargetFakeRemote{}
		drv := NewSystemdDriver(fake, nil)
		req := baseReq()
		req.CheckOccupied = func(context.Context) error {
			return apperr.New(http.StatusConflict, apperr.CodeConflict, "occupied by container", map[string]any{"reason": "mapping_target_occupied"})
		}
		res, err := drv.DeleteMappingTarget(context.Background(), req)
		if err == nil || res.Result != MappingDeleteResultConflict {
			t.Fatalf("got (res=%+v, err=%v), want conflict error", res, err)
		}
		if len(fake.commands) != 2 {
			t.Fatalf("delete command must not run when CheckOccupied fails, got %d cmds", len(fake.commands))
		}
	})

	t.Run("transport error during delete records unknown without retry", func(t *testing.T) {
		t.Parallel()
		fake := &deleteTargetFakeRemote{
			delErr: &remote.TimeoutError{Message: "read timeout waiting for rm"},
		}
		drv := NewSystemdDriver(fake, nil)
		res, err := drv.DeleteMappingTarget(context.Background(), baseReq())
		if err == nil {
			t.Fatalf("expected timeout error")
		}
		if res.Result != MappingDeleteResultUnknown {
			t.Fatalf("Result = %q, want unknown", res.Result)
		}
		// Must not auto-retry delete command (probe + check + exactly 1 delete).
		if len(fake.commands) != 3 {
			t.Fatalf("expected 3 commands (no auto-retry), got %d", len(fake.commands))
		}
	})

	t.Run("exit 0 without confirmation marker records unknown", func(t *testing.T) {
		t.Parallel()
		fake := &deleteTargetFakeRemote{delStdout: "unexpected stdout without marker\n"}
		drv := NewSystemdDriver(fake, nil)
		res, err := drv.DeleteMappingTarget(context.Background(), baseReq())
		if err == nil {
			t.Fatalf("expected error on missing confirmation marker")
		}
		if res.Result != MappingDeleteResultUnknown {
			t.Fatalf("Result = %q, want unknown", res.Result)
		}
	})

	t.Run("permission denied during delete records failed", func(t *testing.T) {
		t.Parallel()
		fake := &deleteTargetFakeRemote{delExit: 1, delStderr: "rm: cannot remove: Permission denied\n"}
		drv := NewSystemdDriver(fake, nil)
		res, err := drv.DeleteMappingTarget(context.Background(), baseReq())
		var appErr *apperr.AppError
		if !errors.As(err, &appErr) || appErr.Code != apperr.CodeRemotePermissionDenied {
			t.Fatalf("err = %v, want REMOTE_PERMISSION_DENIED", err)
		}
		if res.Result != MappingDeleteResultFailed {
			t.Fatalf("Result = %q, want failed", res.Result)
		}
	})
}
