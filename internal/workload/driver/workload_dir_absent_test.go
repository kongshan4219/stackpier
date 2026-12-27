package driver

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"

	"github.com/kongshan4219/stackpier/internal/apperr"
	"github.com/kongshan4219/stackpier/internal/remote"
)

func TestCheckWorkloadDirAbsent(t *testing.T) {
	const wd = "/opt/stackpier/workloads/demo"
	sh, err := exec.LookPath("sh")
	if err != nil {
		t.Skip("requires POSIX shell and GNU stat")
	}
	for _, tc := range []struct{ name, code string }{
		{"absent", ""},
		{"missing parent", ""},
		{"empty", apperr.CodeConflict},
		{"file", apperr.CodeConflict},
		{"dangling symlink", apperr.CodeConflict},
		{"untrusted parent", apperr.CodeInternalError},
		{"permission denied", apperr.CodeRemotePermissionDenied},
		{"stat I/O error", apperr.CodeInternalError},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			leaf := filepath.Join(root, "workloads", "demo")
			if tc.name != "missing parent" {
				if err := os.Mkdir(filepath.Dir(leaf), 0755); err != nil {
					t.Fatal(err)
				}
			}
			var setupErr error
			switch tc.name {
			case "empty":
				setupErr = os.Mkdir(leaf, 0755)
			case "file":
				setupErr = os.WriteFile(leaf, []byte("fixture"), 0600)
			case "dangling symlink":
				setupErr = os.Symlink("missing", leaf)
				if setupErr != nil && runtime.GOOS == "windows" {
					t.Skipf("symlink unavailable: %v", setupErr)
				}
			}
			if setupErr != nil {
				t.Fatal(setupErr)
			}
			pwd := exec.Command(sh, "-c", "pwd -P")
			pwd.Dir = root
			out, err := pwd.Output()
			if err != nil {
				t.Fatal(err)
			}
			sandbox := strings.TrimSpace(string(out))
			// Model ownership of the sandbox ancestors. GNU stat still inspects the actual leaf.
			meta := "0:755"
			if tc.name == "untrusted parent" {
				meta = "0:777"
			}
			stub := `stat() {
 if [ "$2" = "%u:%a" ]; then echo ` + meta + `; return; fi
`
			switch tc.name {
			case "permission denied":
				stub += ` echo "stat: Permission denied" >&2; return 1` + "\n"
			case "stat I/O error":
				stub += ` echo "stat: Input/output error" >&2; return 1` + "\n"
			}
			stub += " command stat \"$@\"\n}\n"
			f := &stubPreflightExec{fn: func(command string) (remote.CommandResult, error) {
				if !strings.Contains(command, "STACKPIER_CHECK_DIR_ABSENT") {
					t.Fatalf("unexpected command: %s", command)
				}
				command = strings.Replace(command, ShellQuote(wd), ShellQuote(sandbox+"/workloads/demo"), 1)
				command = strings.Replace(command, "set -eu\n", "set -eu\n"+stub, 1)
				cmd := exec.Command(sh, "-c", command)
				var stdout, stderr strings.Builder
				cmd.Stdout, cmd.Stderr = &stdout, &stderr
				if err := cmd.Run(); err != nil && cmd.ProcessState == nil {
					t.Fatal(err)
				}
				return remote.CommandResult{Stdout: stdout.String(), Stderr: stderr.String(), ExitCode: cmd.ProcessState.ExitCode()}, nil
			}}
			err = NewSystemdDriver(f, nil).CheckWorkloadDirAbsent(t.Context(), remote.Target{Username: "root"}, "/opt/stackpier", "demo", wd)
			if tc.code == "" {
				if err != nil {
					t.Fatal(err)
				}
				if _, err := os.Lstat(leaf); !os.IsNotExist(err) {
					t.Fatalf("leaf after check: %v", err)
				}
				return
			}
			var ae *apperr.AppError
			if !errors.As(err, &ae) || ae.Code != tc.code {
				t.Fatalf("got %v, want %s", err, tc.code)
			}
			if tc.code == apperr.CodeConflict {
				details := ae.Details.(map[string]any)
				paths, _ := details["paths"].([]string)
				if details["reason"] != "namespace_residuals_exist" || !slices.Equal(paths, []string{wd}) {
					t.Fatalf("details = %v", details)
				}
			}
		})
	}
}

func TestCheckWorkloadDirAbsentRejectsForeignPathBeforeExec(t *testing.T) {
	f := &stubPreflightExec{}
	err := NewSystemdDriver(f, nil).CheckWorkloadDirAbsent(t.Context(), remote.Target{Username: "root"}, "/opt/stackpier", "demo", "/opt/stackpier/workloads/other")
	var ae *apperr.AppError
	if !errors.As(err, &ae) || ae.Code != apperr.CodeValidationError || len(f.cmds) != 0 {
		t.Fatalf("err=%v, commands=%v", err, f.cmds)
	}
}

func TestCheckWorkloadDirAbsentUnverifiable(t *testing.T) {
	for _, tc := range []struct {
		name string
		res  remote.CommandResult
		err  error
	}{
		{"disconnected", remote.CommandResult{Stdout: "STACKPIER_DIR_ABSENT\n"}, &remote.ConnectError{}},
		{"failed command", remote.CommandResult{Stdout: "STACKPIER_DIR_ABSENT\n", ExitCode: 1}, nil},
		{"missing receipt", remote.CommandResult{}, nil},
		{"ambiguous receipt", remote.CommandResult{Stdout: "STACKPIER_DIR_ABSENT\nSTACKPIER_DIR_EXISTS\n"}, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := &stubPreflightExec{fn: func(string) (remote.CommandResult, error) { return tc.res, tc.err }}
			err := NewDockerComposeDriver(f, nil).CheckWorkloadDirAbsent(t.Context(), remote.Target{Username: "root"}, "/opt/stackpier", "demo", "")
			if err == nil || len(f.cmds) != 1 || strings.Contains(f.cmds[0], "sudo -n") {
				t.Fatalf("err=%v, commands=%v", err, f.cmds)
			}
		})
	}
}
