package driver

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/kongshan4219/stackpier/internal/apperr"
	"github.com/kongshan4219/stackpier/internal/artifact"
	"github.com/kongshan4219/stackpier/internal/remote"
)

// localNoPythonExec runs commands through real /bin/sh with a restricted PATH
// that explicitly excludes python/python3 and provides fake root/systemd shims.
type localNoPythonExec struct {
	t        *testing.T
	binDir   string
	stateDir string
	commands []string
	// Optional overrides for failure injection.
	failStart    bool
	failCalendar bool
	nonRoot      bool
	sudoDenied   bool
}

func newLocalNoPythonExec(t *testing.T) *localNoPythonExec {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("requires /bin/sh and Unix filesystem semantics")
	}
	binDir := t.TempDir()
	stateDir := t.TempDir()

	// Symlink only standard POSIX/Linux core utilities (explicitly NO python/python3).
	tools := []string{
		"sh", "mkdir", "rm", "rmdir", "mv", "cp", "cat", "chmod", "chown",
		"install", "sha256sum", "awk", "basename", "dirname", "base64",
		"df", "find", "touch", "test", "[", "printf", "echo", "head", "tail", "tr", "cut", "sort",
	}
	for _, tool := range tools {
		if p, err := exec.LookPath(tool); err == nil {
			_ = os.Symlink(p, filepath.Join(binDir, tool))
		}
	}

	e := &localNoPythonExec{
		t:        t,
		binDir:   binDir,
		stateDir: stateDir,
	}
	e.writeShims()
	return e
}

func (e *localNoPythonExec) writeShims() {
	e.t.Helper()
	realStat, err := exec.LookPath("stat")
	if err != nil {
		e.t.Fatalf("stat not found: %v", err)
	}
	statScript := fmt.Sprintf(`#!/bin/sh
if [ "$1" = "-c" ] && [ "$2" = "DIR|%%n|%%u|%%a" ]; then
  printf 'DIR|%%s|0|755\n' "$3"
  exit 0
fi
if [ "$1" = "-c" ] && [ "$2" = "%%u" ]; then
  echo 0
  exit 0
fi
exec %q "$@"
`, realStat)
	mustWriteExec(e.t, filepath.Join(e.binDir, "stat"), statScript)

	// Fake id: reports uid 0 (or 1000 when nonRoot is set) so tests run without real root.
	idScript := fmt.Sprintf(`#!/bin/sh
if [ -f %q ]; then
  if [ "$1" = "-u" ]; then echo 1000; else echo 1000; fi
  exit 0
fi
if [ "$1" = "-u" ] || [ "$1" = "-g" ]; then
  echo 0
  exit 0
fi
echo "uid=0(root) gid=0(root)"
`, filepath.Join(e.stateDir, "nonroot"))
	mustWriteExec(e.t, filepath.Join(e.binDir, "id"), idScript)

	// Fake sudo: fails with password prompt when sudoDenied flag file exists, otherwise runs command.
	sudoScript := fmt.Sprintf(`#!/bin/sh
if [ -f %q ]; then
  echo "sudo: a password is required" >&2
  exit 1
fi
shift # -n
exec "$@"
`, filepath.Join(e.stateDir, "sudodenied"))
	mustWriteExec(e.t, filepath.Join(e.binDir, "sudo"), sudoScript)

	// Fake systemctl backed by files under stateDir + unitDir.
	systemctlScript := fmt.Sprintf(`#!/bin/sh
STATE=%q
UNITDIR=$(cat "$STATE/unitdir")
case "$1" in
  daemon-reload)
    exit 0
    ;;
  show)
    # Handle: systemctl show --all -p ... <name>
    # or:     systemctl show -p NeedDaemonReload --value <name>
    if [ "$2" = "-p" ] && [ "$3" = "NeedDaemonReload" ]; then
      echo "no"
      exit 0
    fi
    for last in "$@"; do :; done
    name="$last"
    upath="$UNITDIR/$name"
    if [ ! -f "$upath" ]; then
      printf 'Id=%%s\nLoadState=not-found\nActiveState=inactive\nFragmentPath=\nUnitFileState=\nDropInPaths=\nNeedDaemonReload=no\n' "$name"
      exit 0
    fi
    active="inactive"
    [ -f "$STATE/active-$name" ] && active=$(cat "$STATE/active-$name")
    enabled="disabled"
    [ -f "$STATE/enabled-$name" ] && enabled=$(cat "$STATE/enabled-$name")
    printf 'Id=%%s\nLoadState=loaded\nActiveState=%%s\nFragmentPath=%%s\nUnitFileState=%%s\nDropInPaths=\nNeedDaemonReload=no\n' "$name" "$active" "$upath" "$enabled"
    exit 0
    ;;
  enable)
    name="$2"
    echo "enabled" > "$STATE/enabled-$name"
    exit 0
    ;;
  disable)
    name="$2"
    echo "disabled" > "$STATE/enabled-$name"
    exit 0
    ;;
  start|restart)
    name="$2"
    if [ -f "$STATE/fail-start" ]; then
      echo "Job for $name failed" >&2
      exit 1
    fi
    echo "active" > "$STATE/active-$name"
    exit 0
    ;;
  stop)
    name="$2"
    echo "inactive" > "$STATE/active-$name"
    exit 0
    ;;
esac
exit 1
`, e.stateDir)
	mustWriteExec(e.t, filepath.Join(e.binDir, "systemctl"), systemctlScript)

	// Fake journalctl
	journalScript := `#!/bin/sh
echo "fake-journal-line-1"
echo "fake-journal-line-2"
`
	mustWriteExec(e.t, filepath.Join(e.binDir, "journalctl"), journalScript)

	// Fake systemd-analyze
	analyzeScript := fmt.Sprintf(`#!/bin/sh
if [ -f %q ]; then
  echo "Failed to parse calendar specification" >&2
  exit 1
fi
for last in "$@"; do :; done
case "$last" in
  *invalid*)
    echo "Failed to parse calendar specification" >&2
    exit 1
    ;;
esac
echo "Normalized form: $last"
exit 0
`, filepath.Join(e.stateDir, "fail-calendar"))
	mustWriteExec(e.t, filepath.Join(e.binDir, "systemd-analyze"), analyzeScript)
}

func (e *localNoPythonExec) setUnitDir(dir string) {
	if err := os.WriteFile(filepath.Join(e.stateDir, "unitdir"), []byte(dir), 0o600); err != nil {
		e.t.Fatal(err)
	}
}

func (e *localNoPythonExec) setFlag(name string, on bool) {
	p := filepath.Join(e.stateDir, name)
	if on {
		if err := os.WriteFile(p, []byte("1"), 0o600); err != nil {
			e.t.Fatal(err)
		}
	} else {
		_ = os.Remove(p)
	}
}

func (e *localNoPythonExec) Exec(ctx context.Context, _ remote.Target, cmd string) (remote.CommandResult, error) {
	e.commands = append(e.commands, cmd)
	if strings.Contains(cmd, "python3") || strings.Contains(cmd, "python ") {
		e.t.Fatalf("systemd Go executor must not invoke python, got cmd: %s", cmd)
	}
	c := exec.CommandContext(ctx, "/bin/sh", "-c", cmd)
	// Restricted PATH with zero python/python3 binaries.
	c.Env = []string{"PATH=" + e.binDir, "LC_ALL=C"}
	var stdout, stderr bytes.Buffer
	c.Stdout = &stdout
	c.Stderr = &stderr
	err := c.Run()
	exitCode := 0
	if err != nil {
		var ee *exec.ExitError
		if errors.As(err, &ee) {
			exitCode = ee.ExitCode()
		} else {
			return remote.CommandResult{}, err
		}
	}
	return remote.CommandResult{
		Stdout:   stdout.String(),
		Stderr:   stderr.String(),
		ExitCode: exitCode,
	}, nil
}

func (e *localNoPythonExec) FetchHostKey(context.Context, remote.Target) (string, error) {
	return "", nil
}

func (e *localNoPythonExec) Upload(_ context.Context, _ remote.Target, remotePath string, src io.Reader) error {
	data, err := io.ReadAll(src)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(remotePath), 0o755); err != nil {
		return err
	}
	return os.WriteFile(remotePath, data, 0o600)
}

func mustWriteExec(t *testing.T, p, content string) {
	t.Helper()
	if err := os.WriteFile(p, []byte(content), 0o755); err != nil {
		t.Fatal(err)
	}
}

func shaHex(b []byte) string {
	s := sha256.Sum256(b)
	return hex.EncodeToString(s[:])
}

func TestSystemdInstallConsumesOnlyPrivateUpload(t *testing.T) {
	ex := newLocalNoPythonExec(t)
	runner := &systemdProjectRunner{d: &NewSystemdDriver(ex, ex).remoteDriver}
	dir := t.TempDir()
	data := []byte("identity")
	for _, consume := range []bool{true, false} {
		src, dest := filepath.Join(dir, "source"), filepath.Join(dir, "record")
		if err := os.WriteFile(src, data, 0600); err != nil {
			t.Fatal(err)
		}
		if err := runner.installFile(t.Context(), src, dest, 0600, shaHex(data), consume); err != nil {
			t.Fatal(err)
		}
		if got, err := os.ReadFile(dest); err != nil || !bytes.Equal(got, data) {
			t.Fatalf("installed file: %q, %v", got, err)
		}
		if _, err := os.Stat(src); consume && !os.IsNotExist(err) || !consume && err != nil {
			t.Fatalf("consume=%t: source stat: %v", consume, err)
		}
	}
}

func TestSystemdInstallChecksumFailure(t *testing.T) {
	for _, consume := range []bool{true, false} {
		t.Run(fmt.Sprintf("consume=%t", consume), func(t *testing.T) {
			ex := newLocalNoPythonExec(t)
			runner := &systemdProjectRunner{d: &NewSystemdDriver(ex, ex).remoteDriver}
			dir := t.TempDir()
			src, dest := filepath.Join(dir, "source"), filepath.Join(dir, "record")
			for name, data := range map[string]string{src: "corrupt", dest: "original"} {
				if err := os.WriteFile(name, []byte(data), 0600); err != nil {
					t.Fatal(err)
				}
			}
			err := runner.installFile(t.Context(), src, dest, 0600, shaHex([]byte("expected")), consume)
			var refused *projectRefused
			if !errors.As(err, &refused) || refused.reason != "transfer_mismatch" {
				t.Fatalf("checksum error: %v", err)
			}
			if got, err := os.ReadFile(dest); err != nil || string(got) != "original" {
				t.Fatalf("destination changed: %q, %v", got, err)
			}
			if got, err := os.ReadFile(src); consume && !os.IsNotExist(err) || !consume && (err != nil || string(got) != "corrupt") {
				t.Fatalf("unexpected source: %q, %v", got, err)
			}
			if tmp, _ := filepath.Glob(filepath.Join(dir, ".stackpier.tmp.*")); len(tmp) != 0 {
				t.Fatalf("leftover files: %v", tmp)
			}
			if !strings.Contains(ex.commands[len(ex.commands)-1], "install -m") {
				t.Fatal("expected remote cleanup without another SSH command")
			}
		})
	}
}

type cancelAfterUpload struct {
	*localNoPythonExec
	cancel context.CancelFunc
	source string
}

func (e *cancelAfterUpload) Upload(ctx context.Context, target remote.Target, name string, src io.Reader) error {
	e.source = name
	err := e.localNoPythonExec.Upload(ctx, target, name, src)
	e.cancel()
	return err
}

func TestSystemdInstallCanceledAfterUpload(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	ex := &cancelAfterUpload{localNoPythonExec: newLocalNoPythonExec(t), cancel: cancel}
	runner := &systemdProjectRunner{d: &NewSystemdDriver(ex, ex).remoteDriver}
	dest := filepath.Join(t.TempDir(), "record")
	err := runner.writeFileAtomic(ctx, dest, []byte("private"), 0600)
	if ex.source == "" {
		t.Fatalf("upload not reached: %v", err)
	}
	defer os.Remove(ex.source)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("expected cancellation, got %v", err)
	}
	for _, name := range []string{dest, ex.source} {
		if _, err := os.Stat(name); !os.IsNotExist(err) {
			t.Fatalf("%s left after cancellation: %v", name, err)
		}
	}
}

func TestParseMountInfoPointsAndBoundary(t *testing.T) {
	sample := strings.Join([]string{
		"22 1 8:1 / / rw,relatime - ext4 /dev/sda1 rw",
		"35 22 0:25 / /opt/stackpier/workloads/demo/project/data rw - tmpfs tmpfs rw",
		"36 22 0:26 / /mnt/with\\040space rw - ext4 /dev/sdb1 rw",
	}, "\n")
	mounts, err := parseMountInfoPoints(sample)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(mounts) != 3 || mounts[2] != "/mnt/with space" {
		t.Fatalf("unexpected parsed mounts: %#v", mounts)
	}
	if p, bad := matchMountBoundary(mounts, "/opt/stackpier/workloads/demo", "/etc/systemd/system/stackpier-demo.service"); !bad || p != "/opt/stackpier/workloads/demo/project/data" {
		t.Fatalf("expected mount boundary hit, got (%q, %v)", p, bad)
	}
	if _, bad := matchMountBoundary(mounts, "/opt/stackpier/workloads/other", "/etc/systemd/system/stackpier-other.service"); bad {
		t.Fatalf("did not expect mount boundary hit for unrelated workload")
	}
}

func TestBackupCleanupDeleteFailure(t *testing.T) {
	for _, script := range []string{
		`[ "$1" != -f ] || exit 1; exec /bin/rm "$@"`,
		`[ "$1" != -rf ] || exit 1; exec /bin/rm "$@"`,
		"exit 0", // A successful exit is insufficient if the attempt still exists.
	} {
		ex := newLocalNoPythonExec(t)
		base := t.TempDir()
		dir := filepath.Join(base, "attempt")
		if err := os.Mkdir(dir, 0700); err != nil {
			t.Fatal(err)
		}
		env := filepath.Join(dir, "env.file")
		if err := os.WriteFile(env, nil, 0600); err != nil {
			t.Fatal(err)
		}
		rm := filepath.Join(ex.binDir, "rm")
		if err := os.Remove(rm); err != nil {
			t.Fatal(err)
		}
		mustWriteExec(t, rm, "#!/bin/sh\n"+script+"\n")
		r := &systemdProjectRunner{d: &NewSystemdDriver(ex, ex).remoteDriver}
		var ref *projectRefused
		if err := r.cleanupBackupAttempt(t.Context(), base, dir, env, "test.service"); !errors.As(err, &ref) || ref.reason != "cleanup_failed" {
			t.Fatalf("%s: %v", script, err)
		}
		if err := os.Remove(rm); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink("/bin/rm", rm); err != nil {
			t.Fatal(err)
		}
		if err := r.cleanupBackupAttempt(t.Context(), base, dir, env, "test.service"); err != nil {
			t.Fatal(err)
		}
		if _, err := os.Stat(dir); !os.IsNotExist(err) {
			t.Fatalf("attempt remains: %v", err)
		}
	}
}

func TestSystemdRestorePublishConsumed(t *testing.T) {
	for _, mode := range []string{"script", "extract"} {
		t.Run(mode, func(t *testing.T) {
			ctx := t.Context()
			ex := newLocalNoPythonExec(t)
			base := t.TempDir()
			root := filepath.Join(base, "workloads", "demo")
			unitDir := filepath.Join(base, "system")
			if err := os.Mkdir(unitDir, 0755); err != nil {
				t.Fatal(err)
			}
			ex.setUnitDir(unitDir)
			unit := filepath.Join(unitDir, "stackpier-demo.service")
			ref, req, _ := sampleRestoreFixture("binary", mode)
			r := &systemdProjectRunner{d: &NewSystemdDriver(ex, ex).remoteDriver, target: ref.Target}
			if err := r.establish(ctx, root, req.Identity); err != nil {
				t.Fatal(err)
			}
			manifest := RemoteVersion{ID: req.Identity.ID, Task: req.TaskID, Version: req.Version}
			if err := r.writeJSON(ctx, filepath.Join(root, "state", "version.json"), manifest, 0600); err != nil {
				t.Fatal(err)
			}
			site, err := r.inspect(ctx, root, unit, req.Identity)
			if err != nil {
				t.Fatal(err)
			}
			req.Project = &site
			dir := filepath.Join(root, "project")
			if err := r.checkRestoreInventory(ctx, dir, req, false); err != nil {
				t.Fatal(err)
			}
			if mode == "extract" {
				if err := os.Mkdir(filepath.Join(dir, req.ExtractSubdir), 0700); err != nil {
					t.Fatal(err)
				}
			}
			if err := os.WriteFile(filepath.Join(dir, req.ExtractSubdir, "restored"), []byte("data"), 0600); err != nil {
				t.Fatal(err)
			}
			if err := r.checkRestoreInventory(ctx, dir, req, true); err != nil {
				t.Fatal(err)
			}
			receipt := RestoreReceipt{RestoreBinding: req.binding(), Identity: req.Identity, Phase: "restored"}
			if err := r.writeJSON(ctx, filepath.Join(root, "state", "restore.json"), receipt, 0600); err != nil {
				t.Fatal(err)
			}
			out, err := r.reply(ctx, ProjectCommand{
				Op: "publish", Identity: req.Identity, Expected: &site, RestoreID: req.RestoreID, RestoreBackupID: req.BackupID,
				Restore: &RestoreCommand{RestoreBinding: req.binding()}, Desired: "running",
				Release: &Release{ID: req.Identity.ID, Task: req.TaskID, Version: req.Version, Revision: req.Revision},
				Unit:    "# StackPier workload " + req.Identity.ID + "\n[Service]\nExecStart=/bin/true\n",
			}, root, unit)
			if err != nil || out.Error != "" || out.Unit != "running" || out.Restore == nil || out.Restore.Phase != "consumed" {
				t.Fatalf("publish=%+v err=%v", out, err)
			}
		})
	}
}

func TestProjectSystemdGoBinaryLifecycleNoPython(t *testing.T) {
	ex := newLocalNoPythonExec(t)
	base := t.TempDir()
	root := filepath.Join(base, "opt", "stackpier", "workloads", "demo")
	unitDir := filepath.Join(base, "etc", "systemd", "system")
	if err := os.MkdirAll(unitDir, 0o755); err != nil {
		t.Fatal(err)
	}
	ex.setUnitDir(unitDir)
	unit := filepath.Join(unitDir, "stackpier-demo.service")

	drv := &NewSystemdDriver(ex, ex).remoteDriver
	runner := &systemdProjectRunner{
		d:      drv,
		target: remote.Target{ServerID: "srv-1", Username: "root"},
	}
	ident := ProjectIdentity{
		Server:     "srv-1",
		ID:         "wl-1",
		Slug:       "demo",
		Type:       "binary",
		Template:   "app",
		TemplateID: "tpl-1",
	}
	ctx := context.Background()

	// 1. Inspect absent site
	site, err := runner.reply(ctx, ProjectCommand{Op: "inspect", Identity: ident}, root, unit)
	if err != nil || site.Error != "" {
		t.Fatalf("inspect absent failed: site=%+v err=%v", site, err)
	}
	if site.Exists || site.Unit != "absent" {
		t.Fatalf("expected absent site, got %+v", site)
	}

	// 2. Establish creates namespace atomically; direct second establish hits mkdir collision guard
	absentSite := site
	site, err = runner.reply(ctx, ProjectCommand{Op: "establish", Identity: ident, Expected: &absentSite}, root, unit)
	if err != nil || site.Error != "" || !site.Exists {
		t.Fatalf("establish failed: site=%+v err=%v", site, err)
	}
	if err := runner.establish(ctx, root, ident); err == nil {
		t.Fatal("expected mkdir collision error on second establish")
	} else {
		var ref *projectRefused
		if !errors.As(err, &ref) || ref.reason != "namespace_occupied" {
			t.Fatalf("expected namespace_occupied on second establish, got %v", err)
		}
	}

	// 3. Stage + upload v1 binary
	binV1 := []byte("#!/bin/sh\necho v1\n")
	shaV1 := shaHex(binV1)
	stageDir := filepath.Join("/tmp", "stackpier-stage-deadbeef-"+shaV1[:16])
	t.Cleanup(func() { _ = os.RemoveAll(stageDir) })
	ownerToken := "0123456789abcdef0123456789abcdef"
	if err := os.MkdirAll(stageDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(stageDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(stageDir, ".owner-"+ownerToken), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(stageDir, shaV1), binV1, 0o600); err != nil {
		t.Fatal(err)
	}

	// check_stage & verify
	if res, err := runner.reply(ctx, ProjectCommand{Op: "check_stage", Identity: ident, Stage: stageDir, StageOwner: ownerToken}, root, unit); err != nil || res.Error != "" {
		t.Fatalf("check_stage failed: res=%+v err=%v", res, err)
	}
	if res, err := runner.reply(ctx, ProjectCommand{Op: "verify", Identity: ident, Stage: stageDir, Hashes: []string{shaV1}}, root, unit); err != nil || res.Error != "" {
		t.Fatalf("verify failed: res=%+v err=%v", res, err)
	}

	// 4. Sync v1
	manifestV1 := &RemoteVersion{
		ID: ident.ID, Task: "task-1", Template: ident.Template, TemplateID: ident.TemplateID, Version: 1,
		Entries: []artifact.Entry{
			{Path: "bin", Type: "directory", Mode: 0o755},
			{Path: "bin/server", Type: "file", Mode: 0o755, SHA: shaV1},
		},
	}
	planV1 := &SyncPlan{
		ID: ident.ID, Task: "task-1", To: 1,
		Ops: []StepOperation{
			{Action: "mkdir", Path: "bin", Type: "directory"},
			{Action: "write", Path: "bin/server", Type: "file", SHA: shaV1},
		},
	}
	site, err = runner.reply(ctx, ProjectCommand{
		Op: "sync", Identity: ident, Stage: stageDir, Expected: &site, Plan: planV1, Manifest: manifestV1,
	}, root, unit)
	if err != nil || site.Error != "" || site.Manifest == nil || site.Manifest.Version != 1 {
		t.Fatalf("sync v1 failed: site=%+v err=%v", site, err)
	}

	// 5. Publish v1
	unitContentV1 := fmt.Sprintf("# StackPier workload %s\n[Unit]\nDescription=demo\n[Service]\nExecStart=%s/project/bin/server\n",
		ident.ID, root)
	relV1 := &Release{ID: ident.ID, Task: "task-1", Version: 1, Revision: 1, At: "2026-12-20T00:00:00Z"}
	site, err = runner.reply(ctx, ProjectCommand{
		Op: "publish", Identity: ident, Expected: &site, Release: relV1,
		Unit: unitContentV1, Env: "PORT=8080\n", Executable: "bin/server", Desired: "running",
	}, root, unit)
	if err != nil || site.Error != "" || site.Unit != "running" || !site.Enabled || site.Release == nil || site.Release.Version != 1 {
		t.Fatalf("publish v1 failed: site=%+v err=%v", site, err)
	}

	// 6. Transaction boundary test: if v2 verify fails (corrupted staged hash), v1 remains running and untouched
	badSHA := shaHex([]byte("expected-v2"))
	if err := os.WriteFile(filepath.Join(stageDir, badSHA), []byte("corrupted-bytes"), 0o600); err != nil {
		t.Fatal(err)
	}
	badRes, err := runner.reply(ctx, ProjectCommand{Op: "verify", Identity: ident, Stage: stageDir, Hashes: []string{badSHA}}, root, unit)
	if err != nil || badRes.Error != "transfer_mismatch" {
		t.Fatalf("expected transfer_mismatch on corrupted staged file, got res=%+v err=%v", badRes, err)
	}
	afterBad, err := runner.reply(ctx, ProjectCommand{Op: "inspect", Identity: ident}, root, unit)
	if err != nil || afterBad.Unit != "running" || afterBad.Release == nil || afterBad.Release.Version != 1 {
		t.Fatalf("v1 should remain intact after failed v2 verify: %+v err=%v", afterBad, err)
	}

	// 7. Logs, stop, restart
	logsRes, err := runner.reply(ctx, ProjectCommand{Op: "logs", Identity: ident, Lines: 20}, root, unit)
	if err != nil || !strings.Contains(logsRes.Logs, "fake-journal-line-1") {
		t.Fatalf("logs failed: res=%+v err=%v", logsRes, err)
	}
	stopRes, err := runner.reply(ctx, ProjectCommand{Op: "stop", Identity: ident, Expected: &afterBad}, root, unit)
	if err != nil || stopRes.Unit != "stopped" {
		t.Fatalf("stop failed: res=%+v err=%v", stopRes, err)
	}
	// Inject start failure and confirm start_failed + journal logs returned
	ex.setFlag("fail-start", true)
	failStartRes, err := runner.reply(ctx, ProjectCommand{
		Op: "publish", Identity: ident, Expected: &stopRes, Release: relV1,
		Unit: unitContentV1, Env: "PORT=8080\n", Executable: "bin/server", Desired: "running",
	}, root, unit)
	if err != nil || failStartRes.Error != "start_failed" || !strings.Contains(failStartRes.Logs, "fake-journal-line-1") {
		t.Fatalf("expected start_failed with logs, got res=%+v err=%v", failStartRes, err)
	}
	ex.setFlag("fail-start", false)

	// 8. Symlink safety check inside managed project dir
	if err := os.Symlink("/etc/passwd", filepath.Join(root, "project", "evil-link")); err != nil {
		t.Fatal(err)
	}
	symRes, err := runner.reply(ctx, ProjectCommand{Op: "inspect", Identity: ident}, root, unit)
	if err != nil || symRes.Error != "unsafe_entry" {
		t.Fatalf("expected unsafe_entry for symlink in project dir, got res=%+v err=%v", symRes, err)
	}
	_ = os.Remove(filepath.Join(root, "project", "evil-link"))

	// 9. Remove (full) + discard_stage
	remSite, err := runner.reply(ctx, ProjectCommand{Op: "inspect", Identity: ident}, root, unit)
	if err != nil || remSite.Error != "" {
		t.Fatalf("inspect before remove failed: %+v err=%v", remSite, err)
	}
	removed, err := runner.reply(ctx, ProjectCommand{Op: "remove", Identity: ident, Mode: "full", Expected: &remSite}, root, unit)
	if err != nil || removed.Error != "" || removed.Exists || removed.Unit != "absent" {
		t.Fatalf("remove full failed: res=%+v err=%v", removed, err)
	}
	if res, err := runner.reply(ctx, ProjectCommand{Op: "discard_stage", Identity: ident, Stage: stageDir, StageOwner: ownerToken}, root, unit); err != nil || res.Error != "" {
		t.Fatalf("discard_stage failed: res=%+v err=%v", res, err)
	}
	if _, err := os.Stat(stageDir); !os.IsNotExist(err) {
		t.Fatalf("expected stageDir to be removed, stat err=%v", err)
	}
	if len(ex.commands) == 0 {
		t.Fatal("expected commands to be executed")
	}
}

func TestProjectSystemdGoTimerAndPermissionDenied(t *testing.T) {
	ex := newLocalNoPythonExec(t)
	base := t.TempDir()
	root := filepath.Join(base, "opt", "stackpier", "workloads", "cronjob")
	unitDir := filepath.Join(base, "etc", "systemd", "system")
	if err := os.MkdirAll(unitDir, 0o755); err != nil {
		t.Fatal(err)
	}
	ex.setUnitDir(unitDir)
	unit := filepath.Join(unitDir, "stackpier-cronjob.service")

	drv := &NewSystemdDriver(ex, ex).remoteDriver
	runner := &systemdProjectRunner{
		d:        drv,
		target:   remote.Target{ServerID: "srv-1", Username: "ops", UseSudo: true},
		needSudo: true,
	}
	ident := ProjectIdentity{
		Server:     "srv-1",
		ID:         "wl-timer",
		Slug:       "cronjob",
		Type:       "systemd_timer",
		Template:   "job",
		TemplateID: "tpl-job",
	}
	ctx := context.Background()

	// 1. sudo -n denied -> permission_denied (maps to 422 CodeRemotePermissionDenied)
	ex.setFlag("sudodenied", true)
	res, err := runner.reply(ctx, ProjectCommand{Op: "inspect", Identity: ident}, root, unit)
	if err != nil || res.Error != "permission_denied" {
		t.Fatalf("expected permission_denied on sudo failure, got res=%+v err=%v", res, err)
	}
	mapped := projectSiteError(res)
	var appErr *apperr.AppError
	if !errors.As(mapped, &appErr) || appErr.Status != 422 || appErr.Code != apperr.CodeRemotePermissionDenied {
		t.Fatalf("unexpected mapped permission error: %v", mapped)
	}
	ex.setFlag("sudodenied", false)

	// 2. Calendar validation via systemd-analyze calendar
	okSite, err := runner.reply(ctx, ProjectCommand{Op: "inspect", Identity: ident, Calendars: []string{"daily"}}, root, unit)
	if err != nil || okSite.Error != "" {
		t.Fatalf("expected valid calendar to pass, got res=%+v err=%v", okSite, err)
	}
	badCal, err := runner.reply(ctx, ProjectCommand{Op: "inspect", Identity: ident, Calendars: []string{"invalid-expr"}}, root, unit)
	if err != nil || badCal.Error != "invalid_calendar" {
		t.Fatalf("expected invalid_calendar, got res=%+v err=%v", badCal, err)
	}
}

func TestProjectRoutesSystemdWithoutDuplexOrPython(t *testing.T) {
	// Verify remoteDriver.Project routes non-docker_compose types to projectSystemdGo
	// even when d.exec does NOT implement remote.DuplexExecutor.
	ex := newLocalNoPythonExec(t)
	ex.setFlag("nonroot", true)
	drv := &NewSystemdDriver(ex, ex).remoteDriver
	ref := WorkloadRef{
		Target:      remote.Target{ServerID: "srv-1", Username: "root"},
		ManagedRoot: "/opt/stackpier",
		Slug:        "demo",
		WorkloadDir: path.Join("/opt/stackpier/workloads", "demo"),
	}
	ident := ProjectIdentity{Server: "srv-1", ID: "wl-1", Slug: "demo", Type: "systemd_service"}
	_, err := drv.Project(context.Background(), ref, ProjectCommand{Op: "inspect", Identity: ident})
	if err == nil {
		t.Fatal("expected permission_denied error when id -u returns 1000")
	}
	var appErr *apperr.AppError
	if !errors.As(err, &appErr) || appErr.Code != apperr.CodeRemotePermissionDenied {
		t.Fatalf("expected CodeRemotePermissionDenied from Go path, got %v", err)
	}
}
