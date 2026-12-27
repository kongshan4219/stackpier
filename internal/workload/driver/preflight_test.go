package driver

import (
	"context"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/kongshan4219/stackpier/internal/apperr"
	"github.com/kongshan4219/stackpier/internal/remote"
)

func TestRemotePathChecks(t *testing.T) {
	sh, err := exec.LookPath("sh")
	if err != nil {
		t.Skip("requires POSIX sh")
	}
	dir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dir, "managed", "workloads", "demo", "config"), 0755); err != nil {
		t.Fatal(err)
	}
	// Use synthetic ownership for the temporary fixture so this exercises the
	// remote shell without requiring root or changing real directory ownership.
	const run = `
stat() {
 case "$4" in
  "$PWD/managed") printf '%s\n' "$META" ;;
  *) printf '%s\n' 0:755 ;;
 esac
}
check_file "$PWD/managed/workloads/demo/config/file"
`
	check := func(meta string, wantSafe bool) {
		t.Helper()
		cmd := exec.Command(sh, "-c", pathChecks+run)
		cmd.Dir = dir
		cmd.Env = append(os.Environ(), "META="+meta)
		out, err := cmd.CombinedOutput()
		if (err == nil) != wantSafe {
			t.Fatalf("meta %s: err=%v, output=%s", meta, err, out)
		}
	}
	check("0:755", true)
	check("0:775", false)
	check("0:1777", false)
	check("1000:555", false)
	t.Run("intermediate symlink", func(t *testing.T) {
		config := filepath.Join(dir, "managed", "workloads", "demo", "config")
		if err := os.Remove(config); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(dir, config); err != nil {
			t.Skipf("cannot create directory symlink: %v", err)
		}
		check("0:755", false)
	})
}

func TestWorkloadMountInfo(t *testing.T) {
	sh, err := exec.LookPath("sh")
	if err != nil {
		t.Skip("requires POSIX sh")
	}
	const root = "24 1 8:2 / / rw - ext4 /dev/root rw\n"
	const dir = "/opt/stackpier/workloads/demo"
	for _, tc := range []struct {
		name, table string
		safe        bool
	}{
		{"sibling with common prefix", root + "25 24 8:2 /source " + dir + "-other rw - ext4 /dev/root rw\n", true},
		{"directory itself", root + "25 24 8:2 /source " + dir + " rw - ext4 /dev/root rw\n", false},
		{"nested bind on same device", root + "25 24 8:2 /source " + dir + `/a\040b/data rw - ext4 /dev/root rw` + "\n", false},
		{"empty", "", false},
		{"truncated record", root + "25 24\n", false},
		{"missing file", "", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fixture := t.TempDir()
			if tc.name != "missing file" {
				if err := os.WriteFile(filepath.Join(fixture, "mountinfo"), []byte(tc.table), 0600); err != nil {
					t.Fatal(err)
				}
			}
			stub := &stubPreflightExec{fn: func(command string) (remote.CommandResult, error) {
				if !strings.HasSuffix(command, " /proc/self/mountinfo") {
					t.Fatalf("unexpected mount probe: %s", command)
				}
				cmd := exec.Command(sh, "-c", strings.TrimSuffix(command, "/proc/self/mountinfo")+"mountinfo")
				cmd.Dir = fixture
				out, err := cmd.Output()
				if exit, ok := err.(*exec.ExitError); ok {
					return remote.CommandResult{ExitCode: exit.ExitCode()}, nil
				}
				return remote.CommandResult{Stdout: string(out)}, err
			}}
			d := newRemoteDriver(stub, nil)
			err := d.checkWorkloadMounts(t.Context(), remote.Target{Username: "root"}, false, dir)
			if (err == nil) != tc.safe {
				t.Fatalf("safe=%t, got %v", tc.safe, err)
			}
		})
	}
}

func TestComposePublishedFileTrust(t *testing.T) {
	sh, err := exec.LookPath("sh")
	if err != nil {
		t.Skip("requires POSIX sh")
	}
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "compose.yaml"), []byte("fixture"), 0600); err != nil {
		t.Fatal(err)
	}
	stub := &stubPreflightExec{}
	d := NewDockerComposeDriver(stub, nil)
	pwd := exec.Command(sh, "-c", "pwd")
	pwd.Dir = dir
	b, err := pwd.Output()
	if err != nil {
		t.Fatal(err)
	}
	root := strings.TrimSpace(string(b))
	ns := ComposeNamespace{WorkloadDir: root, ComposePath: root + "/compose.yaml", EnvPath: root + "/.env"}
	for _, tc := range []struct {
		meta string
		ok   bool
	}{{"0:644", true}, {"123:644", false}, {"0:666", false}} {
		stub.fn = func(command string) (remote.CommandResult, error) {
			prefix := `stat() { case "$4" in */compose.yaml) echo ` + tc.meta + `;; *) echo 0:755;; esac; }; `
			command = strings.Replace(command, "set -eu\n", "set -eu\n"+prefix+"\n", 1)
			cmd := exec.Command(sh, "-c", command)
			cmd.Dir = dir
			out, err := cmd.Output()
			if err != nil {
				return remote.CommandResult{ExitCode: 1}, nil
			}
			return remote.CommandResult{Stdout: string(out)}, nil
		}
		_, _, err := d.checkComposePaths(t.Context(), remote.Target{Username: "root"}, dockerPrivilege{isRoot: true}, ns, false, false, false)
		if (err == nil) != tc.ok {
			t.Errorf("file metadata %s: err=%v", tc.meta, err)
		}
	}
}

type stubPreflightExec struct {
	cmds []string
	fn   func(cmd string) (remote.CommandResult, error)
}

func (s *stubPreflightExec) Exec(_ context.Context, _ remote.Target, cmd string) (remote.CommandResult, error) {
	s.cmds = append(s.cmds, cmd)
	return s.fn(cmd)
}

func (s *stubPreflightExec) FetchHostKey(_ context.Context, _ remote.Target) (string, error) {
	return "SHA256:test", nil
}

func TestCheckManagedTimer(t *testing.T) {
	tns, err := ValidateTimerNamespace("/opt/stackpier", "demo", "", "", "")
	if err != nil {
		t.Fatalf("ValidateTimerNamespace failed: %v", err)
	}
	target := remote.Target{Host: "127.0.0.1", Port: 22, Username: "root"}

	cases := []struct {
		name        string
		res         remote.CommandResult
		allowAbsent bool
		wantErr     bool
		wantCode    string
		wantField   string
	}{
		{
			name: "both managed loaded",
			res: remote.CommandResult{
				Stdout: "Id=stackpier-demo.service\nFragmentPath=/etc/systemd/system/stackpier-demo.service\nLoadState=loaded\n\n" +
					"Id=stackpier-demo.timer\nFragmentPath=/etc/systemd/system/stackpier-demo.timer\nLoadState=loaded\n",
			},
			allowAbsent: false,
			wantErr:     false,
		},
		{
			name: "both absent allowed",
			res: remote.CommandResult{
				ExitCode: 4,
				Stdout: "Id=stackpier-demo.service\nFragmentPath=\nLoadState=not-found\n\n" +
					"Id=stackpier-demo.timer\nFragmentPath=\nLoadState=not-found\n",
			},
			allowAbsent: true,
			wantErr:     false,
		},
		{
			name: "both absent disallowed",
			res: remote.CommandResult{
				ExitCode: 4,
				Stdout: "Id=stackpier-demo.service\nFragmentPath=\nLoadState=not-found\n\n" +
					"Id=stackpier-demo.timer\nFragmentPath=\nLoadState=not-found\n",
			},
			allowAbsent: false,
			wantErr:     true,
			wantCode:    apperr.CodeValidationError,
		},
		{
			name: "service loaded and timer absent allowed",
			res: remote.CommandResult{
				ExitCode: 4,
				Stdout: "Id=stackpier-demo.service\nFragmentPath=/etc/systemd/system/stackpier-demo.service\nLoadState=loaded\n\n" +
					"Id=stackpier-demo.timer\nFragmentPath=\nLoadState=not-found\n",
			},
			allowAbsent: true,
			wantErr:     false,
		},
		{
			name: "unmanaged timer in /lib/systemd/system rejected",
			res: remote.CommandResult{
				Stdout: "Id=stackpier-demo.service\nFragmentPath=/etc/systemd/system/stackpier-demo.service\nLoadState=loaded\n\n" +
					"Id=stackpier-demo.timer\nFragmentPath=/lib/systemd/system/stackpier-demo.timer\nLoadState=loaded\n",
			},
			allowAbsent: true,
			wantErr:     true,
			wantCode:    apperr.CodeValidationError,
			wantField:   "timer_unit_name",
		},
		{
			name: "unmanaged service in /lib/systemd/system rejected",
			res: remote.CommandResult{
				Stdout: "Id=stackpier-demo.service\nFragmentPath=/lib/systemd/system/stackpier-demo.service\nLoadState=loaded\n\n" +
					"Id=stackpier-demo.timer\nFragmentPath=/etc/systemd/system/stackpier-demo.timer\nLoadState=loaded\n",
			},
			allowAbsent: true,
			wantErr:     true,
			wantCode:    apperr.CodeValidationError,
			wantField:   "unit_name",
		},
		{
			name: "alias timer unit rejected",
			res: remote.CommandResult{
				Stdout: "Id=stackpier-demo.service\nFragmentPath=/etc/systemd/system/stackpier-demo.service\nLoadState=loaded\n\n" +
					"Id=other.timer\nFragmentPath=/etc/systemd/system/stackpier-demo.timer\nLoadState=loaded\n",
			},
			allowAbsent: true,
			wantErr:     true,
			wantCode:    apperr.CodeValidationError,
			wantField:   "timer_unit_name",
		},
		{
			name: "single block incomplete output rejected",
			res: remote.CommandResult{
				Stdout: "Id=stackpier-demo.service\nFragmentPath=/etc/systemd/system/stackpier-demo.service\nLoadState=loaded\n",
			},
			allowAbsent: true,
			wantErr:     true,
			wantCode:    apperr.CodeValidationError,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			stub := &stubPreflightExec{
				fn: func(cmd string) (remote.CommandResult, error) {
					return tc.res, nil
				},
			}
			drv := NewSystemdDriver(stub, nil)
			err := drv.checkManagedTimer(context.Background(), target, false, tns, true, []string{"/opt/stackpier/workloads/demo/.env"}, tc.allowAbsent)
			if len(stub.cmds) != 1 {
				t.Fatalf("expected 1 single read-only command, got %d", len(stub.cmds))
			}
			cmd := stub.cmds[0]
			for _, want := range []string{
				"check_dir",
				"/opt/stackpier/workloads/demo",
				"check_file",
				"/etc/systemd/system/stackpier-demo.service",
				"/etc/systemd/system/stackpier-demo.timer",
				"/opt/stackpier/workloads/demo/.env",
				"systemctl show --all -p Id -p FragmentPath -p LoadState --",
				"stackpier-demo.service",
				"stackpier-demo.timer",
			} {
				if !strings.Contains(cmd, want) {
					t.Fatalf("checkManagedTimer script missing %q:\n%s", want, cmd)
				}
			}

			if !tc.wantErr {
				if err != nil {
					t.Fatalf("unexpected error: %v", err)
				}
				return
			}
			if err == nil {
				t.Fatal("expected error, got nil")
			}
			appErr, ok := err.(*apperr.AppError)
			if !ok {
				t.Fatalf("expected *apperr.AppError, got %T (%v)", err, err)
			}
			if appErr.Status != http.StatusBadRequest || appErr.Code != tc.wantCode {
				t.Fatalf("got status=%d code=%q, want 400 %q", appErr.Status, appErr.Code, tc.wantCode)
			}
			if tc.wantField != "" {
				details, _ := appErr.Details.(map[string]any)
				if details["field"] != tc.wantField {
					t.Fatalf("details.field = %v, want %q", details["field"], tc.wantField)
				}
			}
		})
	}
}

func TestTimerPermissionErrorIsNotAnAbsentUnit(t *testing.T) {
	tns, err := ValidateTimerNamespace("/opt/stackpier", "demo", "", "", "")
	if err != nil {
		t.Fatal(err)
	}
	res := remote.CommandResult{ExitCode: 4, Stderr: "sudo: user is not allowed to execute systemctl show", Stdout: "Id=stackpier-demo.service\nFragmentPath=\nLoadState=not-found\n\nId=stackpier-demo.timer\nFragmentPath=\nLoadState=not-found\n"}
	app, ok := validateManagedTimerUnits(res, tns, true).(*apperr.AppError)
	if !ok || app.Code != apperr.CodeRemotePermissionDenied {
		t.Fatalf("permission failure reported as %+v", app)
	}
}

func TestComposeUserPathChecks(t *testing.T) {
	sh, err := exec.LookPath("sh")
	if err != nil {
		t.Skip("requires POSIX sh")
	}
	dir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dir, "managed", "workloads", "demo"), 0755); err != nil {
		t.Fatal(err)
	}
	const run = `
CUR_UID=1000
stat() {
 case "$4" in
  "$PWD/managed") printf '%s\n' "$META" ;;
  *) printf '%s\n' 0:755 ;;
 esac
}
check_file "$PWD/managed/workloads/demo/compose.yaml"
`
	check := func(meta string, wantSafe bool) {
		t.Helper()
		cmd := exec.Command(sh, "-c", composeUserPathChecks+run)
		cmd.Dir = dir
		cmd.Env = append(os.Environ(), "META="+meta)
		out, err := cmd.CombinedOutput()
		if (err == nil) != wantSafe {
			t.Fatalf("meta %s: err=%v, output=%s", meta, err, out)
		}
	}
	check("0:755", true)
	check("1000:755", true)
	check("1000:700", true)
	check("1000:775", false)
	check("0:775", false)
	check("0:1777", false)
	check("1001:755", false)
	t.Run("intermediate symlink rejected", func(t *testing.T) {
		demo := filepath.Join(dir, "managed", "workloads", "demo")
		if err := os.Remove(demo); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(dir, demo); err != nil {
			t.Skipf("cannot create directory symlink: %v", err)
		}
		check("1000:755", false)
	})

	t.Run("non-traversable ancestor reports TRAVERSE_NEEDS_SUDO only for safe root-owned dir under non-root user", func(t *testing.T) {
		dir2 := t.TempDir()
		if err := os.MkdirAll(filepath.Join(dir2, "managed", "workloads", "demo"), 0755); err != nil {
			t.Fatal(err)
		}
		const runLocked = `
CUR_UID=$TEST_UID
stat() {
 case "$4" in
  "$PWD/managed") printf '%s\n' "$META" ;;
  *) printf '%s\n' 0:755 ;;
 esac
}
test() {
 if command test "$1" = "-x" && command test "$2" = "$PWD/managed"; then
  return 1
 fi
 command test "$@"
}
check_file "$PWD/managed/workloads/demo/compose.yaml"
`
		cases := []struct {
			name         string
			uid          string
			meta         string
			wantErr      bool
			wantTraverse bool
		}{
			{
				name:         "root-owned 0700 under non-root user emits TRAVERSE_NEEDS_SUDO=true",
				uid:          "1000",
				meta:         "0:700",
				wantErr:      false,
				wantTraverse: true,
			},
			{
				name:         "current-user-owned 0600 exits non-zero",
				uid:          "1000",
				meta:         "1000:600",
				wantErr:      true,
				wantTraverse: false,
			},
			{
				name:         "root-owned 0700 under root user exits non-zero",
				uid:          "0",
				meta:         "0:700",
				wantErr:      true,
				wantTraverse: false,
			},
			{
				name:         "root-owned group-writable 0720 exits non-zero before traverse escalation",
				uid:          "1000",
				meta:         "0:720",
				wantErr:      true,
				wantTraverse: false,
			},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				cmd := exec.Command(sh, "-c", composeUserPathChecks+runLocked)
				cmd.Dir = dir2
				cmd.Env = append(os.Environ(), "TEST_UID="+tc.uid, "META="+tc.meta)
				out, err := cmd.CombinedOutput()
				if (err != nil) != tc.wantErr {
					t.Fatalf("uid=%s meta=%s: err=%v, wantErr=%v, output=%q", tc.uid, tc.meta, err, tc.wantErr, string(out))
				}
				gotOut := strings.ReplaceAll(string(out), "\r\n", "\n")
				if tc.wantTraverse {
					want := "NEEDS_FILE_SUDO=true\nTRAVERSE_NEEDS_SUDO=true\n"
					if gotOut != want {
						t.Fatalf("output = %q, want %q", gotOut, want)
					}
				} else if strings.Contains(gotOut, "TRAVERSE_NEEDS_SUDO") {
					t.Fatalf("unexpected TRAVERSE_NEEDS_SUDO output: %q", gotOut)
				}
			})
		}
	})
}

// composeUserPathChecks mirrors pathChecks for non-root Docker Compose operations
// running without file-level sudo: every directory from / downwards must be non-symlink,
// have no group/other write bits (022), and be owned by either root (0) or the current UID.
// If an existing root-owned directory is not traversable by the current user (e.g. 0700),
// it reports NEEDS_FILE_SUDO=true and TRAVERSE_NEEDS_SUDO=true so the caller can escalate
// to strict root-only checks under sudo -n when permitted.
const composeUserPathChecks = `set -eu
CUR_UID=$(id -u)
check_dir() {
 if [ "$1" != / ]; then
  parent=${1%/*}
  check_dir "${parent:-/}"
 fi
 [ ! -L "$1" ] || exit 1
 if [ -e "$1" ]; then
  [ -d "$1" ] || exit 1
  meta=$(stat -c '%u:%a' -- "$1")
  owner=${meta%%:*}
  mode=${meta#*:}
  { [ "$owner" = 0 ] || [ "$owner" = "$CUR_UID" ]; } && [ $((0$mode & 022)) -eq 0 ] || exit 1
  if ! test -x "$1"; then
   if [ "$owner" = 0 ] && [ "$CUR_UID" != 0 ]; then
    printf 'NEEDS_FILE_SUDO=true\nTRAVERSE_NEEDS_SUDO=true\n'
    exit 0
   fi
   exit 1
  fi
 fi
}
check_file() {
 parent=${1%/*}
 check_dir "${parent:-/}"
 [ ! -L "$1" ] && { [ ! -e "$1" ] || [ -f "$1" ]; } || exit 1
}
`
