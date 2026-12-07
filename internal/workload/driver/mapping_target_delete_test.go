package driver

import (
	"bytes"
	"context"
	"errors"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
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
		if !strings.Contains(fake.commands[2], "rm -f --") || strings.Contains(fake.commands[2], "rmdir --") || !strings.Contains(fake.commands[2], "/proc/self/mountinfo") {
			t.Fatal("delete must recheck the target and only remove its confirmed path")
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

func TestDeleteMappingTarget_ScriptDistinguishesPermissionDeniedFromAbsent(t *testing.T) {
	t.Parallel()
	sh, err := exec.LookPath("sh")
	if err != nil {
		t.Skip("POSIX sh unavailable for delete script semantics verification")
	}

	// Build a controlled remote runner that executes the exact generated
	// STACKPIER_CHECK_MAPPING_TARGET script with a stub stat/realpath and synthetic mountinfo.
	runCheckScript := func(t *testing.T, statBehavior string) (DeleteMappingTargetResult, error) {
		t.Helper()
		dir := t.TempDir()
		root := filepath.Join(dir, "fs")
		parentDir := filepath.Join(root, "opt", "stackpier", "workloads", "app", "config")
		if err := os.MkdirAll(parentDir, 0o755); err != nil {
			t.Fatal(err)
		}
		miPath := filepath.Join(dir, "mountinfo")
		if err := os.WriteFile(miPath, []byte("21 1 8:1 / / rw - ext4 /dev/root rw\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		binDir := filepath.Join(dir, "bin")
		if err := os.MkdirAll(binDir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(binDir, "stat"), []byte(statBehavior), 0o755); err != nil {
			t.Fatal(err)
		}

		var rmExec *deleteTargetFakeRemote
		execShim := &scriptRunnerRemote{
			execFn: func(_ context.Context, _ remote.Target, cmd string) (remote.CommandResult, error) {
				if strings.Contains(cmd, "STACKPIER_SYNC_PROBE") {
					return remote.CommandResult{Stdout: "UID=1000\nUSER=deploy\nSUDO_OK=false\n"}, nil
				}
				if strings.Contains(cmd, "STACKPIER_CHECK_MAPPING_TARGET") {
					toPOSIX := func(p string) string {
						s := filepath.ToSlash(p)
						if len(s) >= 2 && s[1] == ':' && ((s[0] >= 'A' && s[0] <= 'Z') || (s[0] >= 'a' && s[0] <= 'z')) {
							return "/" + strings.ToLower(s[:1]) + s[2:]
						}
						return s
					}
					runCmd := "PATH=" + ShellQuote(toPOSIX(binDir)) + ":\"$PATH\"; export PATH\n" + strings.NewReplacer(
						"/opt/stackpier", toPOSIX(filepath.Join(root, "opt", "stackpier")),
						"/proc/self/mountinfo", toPOSIX(miPath),
					).Replace(cmd)
					c := exec.Command(sh, "-c", runCmd)
					var stdout, stderr bytes.Buffer
					c.Stdout = &stdout
					c.Stderr = &stderr
					runErr := c.Run()
					code := 0
					if runErr != nil {
						var exitErr *exec.ExitError
						if errors.As(runErr, &exitErr) {
							code = exitErr.ExitCode()
						} else {
							t.Fatalf("exec sh failed: %v", runErr)
						}
					}
					return remote.CommandResult{ExitCode: code, Stdout: stdout.String(), Stderr: stderr.String()}, nil
				}
				t.Fatalf("unexpected remote command (must not reach delete): %s", cmd)
				return remote.CommandResult{}, nil
			},
		}
		_ = rmExec
		drv := NewSystemdDriver(execShim, nil)
		return drv.DeleteMappingTarget(context.Background(), DeleteMappingTargetRequest{
			Target:       remote.Target{ServerID: "srv-1", Host: "127.0.0.1", Port: 22, Username: "deploy"},
			ManagedRoot:  "/opt/stackpier",
			WorkloadSlug: "app",
			TargetPath:   "/opt/stackpier/workloads/app/config/app.toml",
			Kind:         "file",
		})
	}

	t.Run("untraversable parent permission denied is never misclassified as absent", func(t *testing.T) {
		t.Parallel()
		// Simulate stat returning Permission denied for the target path (as when parent lacks +x).
		statStub := `#!/bin/sh
last=""
for a in "$@"; do last="$a"; done
case "$last" in
  */config/app.toml)
    printf "stat: cannot stat '%s': Permission denied\n" "$last" >&2
    exit 1
    ;;
esac
exec /usr/bin/stat "$@"
`
		res, err := runCheckScript(t, statStub)
		if err == nil {
			t.Fatalf("expected error on EACCES, got res=%+v err=nil", res)
		}
		if res.Result == MappingDeleteResultAbsent {
			t.Fatalf("EACCES must never be reported as absent, got res=%+v err=%v", res, err)
		}
		var appErr *apperr.AppError
		if !errors.As(err, &appErr) || appErr.Code != apperr.CodeRemotePermissionDenied {
			t.Fatalf("err = %v, want REMOTE_PERMISSION_DENIED", err)
		}
	})

	t.Run("non-ENOENT stat failure reports conflict instead of absent", func(t *testing.T) {
		t.Parallel()
		statStub := `#!/bin/sh
last=""
for a in "$@"; do last="$a"; done
case "$last" in
  */config/app.toml)
    printf "stat: cannot stat '%s': Input/output error\n" "$last" >&2
    exit 1
    ;;
esac
exec /usr/bin/stat "$@"
`
		res, err := runCheckScript(t, statStub)
		if err == nil || res.Result != MappingDeleteResultConflict {
			t.Fatalf("expected conflict on stat I/O error, got res=%+v err=%v", res, err)
		}
	})

	t.Run("confirmed ENOENT reports absent", func(t *testing.T) {
		t.Parallel()
		statStub := `#!/bin/sh
exec /usr/bin/stat "$@"
`
		res, err := runCheckScript(t, statStub)
		if err != nil || res.Result != MappingDeleteResultAbsent {
			t.Fatalf("expected absent on confirmed ENOENT, got res=%+v err=%v", res, err)
		}
	})

	t.Run("mountinfo escaped spaces and literal backslash-040 under directory target", func(t *testing.T) {
		t.Parallel()
		dir := t.TempDir()
		root := filepath.Join(dir, "fs")
		targetDir := filepath.Join(root, "opt", "stackpier", "workloads", "app", "data")
		if err := os.MkdirAll(targetDir, 0o755); err != nil {
			t.Fatal(err)
		}
		toPOSIX := func(p string) string {
			s := filepath.ToSlash(p)
			if len(s) >= 2 && s[1] == ':' && ((s[0] >= 'A' && s[0] <= 'Z') || (s[0] >= 'a' && s[0] <= 'z')) {
				return "/" + strings.ToLower(s[:1]) + s[2:]
			}
			return s
		}
		posixRoot := toPOSIX(filepath.Join(root, "opt", "stackpier"))
		miPath := filepath.Join(dir, "mountinfo")
		mi := "21 1 8:1 / / rw - ext4 /dev/root rw\n" +
			"22 21 8:2 /src " + posixRoot + `/workloads/app/data/sub\040dir\134040 rw - tmpfs tmpfs rw` + "\n"
		if err := os.WriteFile(miPath, []byte(mi), 0o600); err != nil {
			t.Fatal(err)
		}
		execShim := &scriptRunnerRemote{
			execFn: func(_ context.Context, _ remote.Target, cmd string) (remote.CommandResult, error) {
				if strings.Contains(cmd, "STACKPIER_SYNC_PROBE") {
					return remote.CommandResult{Stdout: "UID=0\nUSER=root\nSUDO_OK=false\n"}, nil
				}
				if strings.Contains(cmd, "STACKPIER_CHECK_MAPPING_TARGET") {
					runCmd := strings.NewReplacer(
						"/opt/stackpier", posixRoot,
						"/proc/self/mountinfo", toPOSIX(miPath),
					).Replace(cmd)
					c := exec.Command(sh, "-c", runCmd)
					var stdout, stderr bytes.Buffer
					c.Stdout = &stdout
					c.Stderr = &stderr
					runErr := c.Run()
					code := 0
					if runErr != nil {
						var exitErr *exec.ExitError
						if errors.As(runErr, &exitErr) {
							code = exitErr.ExitCode()
						} else {
							t.Fatalf("exec sh failed: %v", runErr)
						}
					}
					return remote.CommandResult{ExitCode: code, Stdout: stdout.String(), Stderr: stderr.String()}, nil
				}
				t.Fatalf("unexpected remote command (must not delete mounted dir): %s", cmd)
				return remote.CommandResult{}, nil
			},
		}
		drv := NewSystemdDriver(execShim, nil)
		res, err := drv.DeleteMappingTarget(context.Background(), DeleteMappingTargetRequest{
			Target:       remote.Target{ServerID: "srv-1", Host: "127.0.0.1", Port: 22, Username: "root"},
			ManagedRoot:  "/opt/stackpier",
			WorkloadSlug: "app",
			TargetPath:   "/opt/stackpier/workloads/app/data",
			Kind:         "directory",
		})
		if err == nil || res.Result != MappingDeleteResultConflict {
			t.Fatalf("expected conflict for escaped mountpoint under directory, got res=%+v err=%v", res, err)
		}
		var appErr *apperr.AppError
		if !errors.As(err, &appErr) {
			t.Fatalf("expected AppError, got %T: %v", err, err)
		}
		details, _ := appErr.Details.(map[string]any)
		paths, _ := details["paths"].([]string)
		wantPath := posixRoot + `/workloads/app/data/sub dir\040`
		if len(paths) != 1 || paths[0] != wantPath {
			t.Fatalf("decoded mount path = %v, want [%q]", paths, wantPath)
		}
	})
}

type scriptRunnerRemote struct {
	execFn func(ctx context.Context, target remote.Target, cmd string) (remote.CommandResult, error)
}

func (r *scriptRunnerRemote) FetchHostKey(_ context.Context, _ remote.Target) (string, error) {
	return "SHA256:fixture", nil
}

func (r *scriptRunnerRemote) Exec(ctx context.Context, target remote.Target, cmd string) (remote.CommandResult, error) {
	return r.execFn(ctx, target, cmd)
}
