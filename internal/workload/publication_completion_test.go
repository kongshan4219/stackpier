package workload_test

import (
	"context"
	"errors"
	"io"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/kongshan4219/stackpier/internal/config"
	"github.com/kongshan4219/stackpier/internal/remote"
	"github.com/kongshan4219/stackpier/internal/task"
	"github.com/kongshan4219/stackpier/internal/workload"
	"github.com/kongshan4219/stackpier/internal/workload/driver"
)

// Docker, SSH, and path discovery remain fakes. Only the driver's file publication
// scripts run in a local sh, with the remote filesystem mapped under t.TempDir().
type publicationHost struct {
	*m4FakeRemote
	t                   *testing.T
	sh, root, posixRoot string
	restoreFault        string
	finishes            int
}

func (h *publicationHost) Upload(ctx context.Context, target remote.Target, name string, body io.Reader) error {
	data, err := io.ReadAll(body)
	if err != nil {
		return err
	}
	stage := path.Base(path.Dir(name))
	dir := filepath.Join(h.root, stage)
	if !strings.HasPrefix(stage, "stackpier-stage-") {
		return errors.New("unexpected fixture upload directory")
	}
	if err := os.MkdirAll(dir, 0700); err != nil {
		return err
	}
	if err := os.WriteFile(filepath.Join(dir, path.Base(name)), data, 0600); err != nil {
		return err
	}
	return h.m4FakeRemote.Upload(ctx, target, name, strings.NewReader(string(data)))
}

func (h *publicationHost) Exec(ctx context.Context, target remote.Target, cmd string) (remote.CommandResult, error) {
	if strings.Contains(cmd, ".stackpier.tmp.") && (strings.Contains(cmd, "install ") || strings.Contains(cmd, "# finish compose publication")) {
		if strings.Contains(cmd, "# finish compose publication") {
			h.finishes++
		}
		if strings.Contains(cmd, "# restore previous controls") {
			switch h.restoreFault {
			case "transport":
				return remote.CommandResult{ExitCode: 1, Stderr: "private-restore-diagnostic"}, nil
			case "symlink":
				dir := filepath.Join(h.root, "web")
				if err := os.Rename(dir, dir+".original"); err != nil {
					return remote.CommandResult{}, err
				}
				if err := os.Symlink(dir+".original", dir); err != nil {
					return remote.CommandResult{}, err
				}
			case "replacement":
				// Another writer replaced even just ONE of the files. Do not
				// overwrite that file or restore its still-matching peer.
				name := filepath.Join(h.root, "web", ".env")
				if err := os.Rename(name, name+".replaced"); err != nil {
					return remote.CommandResult{}, err
				}
				if err := os.WriteFile(name, []byte("newer publication"), 0600); err != nil {
					return remote.CommandResult{}, err
				}
			}
		}
		local := strings.NewReplacer("/opt/stackpier/workloads/web", h.posixRoot+"/web", "/tmp/stackpier-stage-", h.posixRoot+"/stackpier-stage-").Replace(cmd)
		// Git for Windows' bin/sh launcher prepends its own utilities to the
		// inherited PATH. Select our fixture commands after the shell starts.
		c := exec.CommandContext(ctx, h.sh, "-c", "export PATH=\"$PWD/bin:$PATH\"\n"+local)
		c.Dir = h.root
		if out, err := c.CombinedOutput(); err != nil {
			h.t.Logf("fixture file command: %s: %v", out, err)
			return remote.CommandResult{ExitCode: 1}, nil
		}
	}
	return h.m4FakeRemote.Exec(ctx, target, cmd)
}

func TestUpdatePublicationCompletion(t *testing.T) {
	sh, err := exec.LookPath("sh")
	if err != nil {
		t.Skip("requires POSIX sh")
	}
	for _, tc := range []struct {
		name, trigger, restoreFault string
	}{
		{"success", "", ""},
		{"receipt rollback", `BEFORE UPDATE OF deployed_revision ON workloads`, ""},
		{"terminal rollback", `BEFORE UPDATE OF status ON tasks WHEN NEW.status='succeeded'`, ""},
		{"restore refused", `BEFORE UPDATE OF status ON tasks WHEN NEW.status='succeeded'`, "transport"},
		{"changed destination", `BEFORE UPDATE OF status ON tasks WHEN NEW.status='succeeded'`, "replacement"},
		{"symlinked workload directory", `BEFORE UPDATE OF status ON tasks WHEN NEW.status='succeeded'`, "symlink"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if tc.restoreFault == "symlink" {
				d := t.TempDir()
				if err := os.Symlink(d, filepath.Join(t.TempDir(), "dir")); err != nil {
					t.Skipf("directory symlinks unavailable: %v", err)
				}
			}
			f := newComposeHistory(t, historyV1, 1)
			h := &publicationHost{t: t, m4FakeRemote: f.remote, root: t.TempDir(), sh: sh, restoreFault: tc.restoreFault}
			pwd := exec.Command(sh, "-c", "pwd")
			pwd.Dir = h.root
			p, err := pwd.Output()
			if err != nil {
				t.Fatal(err)
			}
			h.posixRoot = strings.TrimSpace(string(p))
			for _, dir := range []string{"bin", "web"} {
				if err := os.Mkdir(filepath.Join(h.root, dir), 0700); err != nil {
					t.Fatal(err)
				}
			}
			put := func(name, content string, mode os.FileMode) {
				t.Helper()
				if err := os.WriteFile(filepath.Join(h.root, name), []byte(content), mode); err != nil {
					t.Fatal(err)
				}
			}
			// Temp roots aren't owned by a remote UID 0 (and /tmp permits writes).
			// Supply trusted owner/mode metadata only; file type/identity checks are real.
			put("bin/stat", "#!/bin/sh\ncase \"$2:$4\" in %u:%a:.stackpier.tmp.*/*) echo 0:700;; %u:%a:.stackpier.tmp.*) echo $(id -u):700;; %u:%a:*) echo 0:700;; *) exec /usr/bin/stat \"$@\";; esac\n", 0700)
			if runtime.GOOS == "windows" {
				// NTFS ACLs do not implement install/mkdir's POSIX mode changes.
				put("bin/mkdir", "#!/bin/sh\nif [ \"$1\" = -m ]; then shift 2; fi\nexec /usr/bin/mkdir \"$@\"\n", 0700)
				put("bin/install", "#!/bin/sh\nwhile [ \"$1\" != -- ]; do shift; done\nexec cp \"$@\"\n", 0700)
			}
			if _, err := exec.LookPath("flock"); err != nil {
				put("bin/flock", "#!/bin/sh\nexit 0\n", 0700)
			}
			put("web/compose.yaml", historyV1, 0644)
			put("web/.env", "OLD_ENV=private-v1\n", 0600)
			if err := f.tasks.Stop(t.Context()); err != nil {
				t.Fatal(err)
			}
			completed := make(chan struct{}, 1)
			ts := task.NewService(f.db, nil, task.WithMaxConcurrency(1), task.WithCompletionSignal(completed))
			ops := workload.NewM5FixtureOperations(f.svc, ts, f.servers, nil, driver.NewDockerComposeDriver(h, nil), config.Config{DataDir: f.dataDir, MasterKey: m4MasterKey})
			if err := ops.InitializeHistory(t.Context()); err != nil {
				t.Fatal(err)
			}
			ts.SetRunner(task.RunnerFunc(ops.RunM5Fixture))
			if err := ts.Start(t.Context()); err != nil {
				t.Fatal(err)
			}
			defer ts.Stop(context.Background())
			f.patch(t, historyV2)
			if tc.trigger != "" {
				if _, err := f.db.Exec(`CREATE TRIGGER reject_publish ` + tc.trigger + ` BEGIN SELECT RAISE(ABORT,'fixture receipt rejected'); END`); err != nil {
					t.Fatal(err)
				}
			}
			f.remote.clearCommands()
			f.remote.mu.Lock()
			f.remote.candidateModel = historyV2
			f.remote.mu.Unlock()
			q, err := ops.Enqueue(t.Context(), f.w.ID, task.ActionDeploy, nil)
			if err != nil {
				t.Fatal(err)
			}
			select {
			case <-completed:
			case <-time.After(time.Minute):
				t.Fatal("publication did not finish")
			}
			done, err := ts.Get(t.Context(), q.ID)
			if err != nil {
				t.Fatal(err)
			}
			wantYAML := historyV2
			wantEnv, _ := driver.RenderComposeEnvFile(nil)
			if tc.trigger != "" {
				if done.Status != task.StatusFailed || !strings.Contains(done.ErrorMessage, "fixture receipt rejected") {
					t.Fatalf("failure: %s %s", done.Status, done.ErrorMessage)
				}
				if tc.restoreFault != "" {
					if tc.restoreFault == "replacement" {
						wantEnv = "newer publication"
					}
					if !strings.Contains(done.ErrorMessage, "restore previous compose control files") || strings.Contains(done.ErrorMessage, "private-restore-diagnostic") {
						t.Errorf("unreported/unsafe restoration failure: %s", done.ErrorMessage)
					}
				} else {
					wantYAML = historyV1
					wantEnv = "OLD_ENV=private-v1\n"
				}
				f.checkRevisions(t, 2, 1)
			} else if done.Status != task.StatusSucceeded {
				t.Fatal(done.ErrorMessage)
			}
			if h.finishes != 1 {
				t.Fatalf("external finalizer calls=%d; want one", h.finishes)
			}
			backups, err := filepath.Glob(filepath.Join(h.root, "web", ".stackpier.tmp.*"))
			if err != nil || (len(backups) > 0) != (tc.restoreFault != "") {
				t.Errorf("unexpected retained backups: %v, err=%v", backups, err)
			}
			for file, want := range map[string]string{"compose.yaml": wantYAML, ".env": wantEnv} {
				b, err := os.ReadFile(filepath.Join(h.root, "web", file))
				if err != nil || string(b) != want {
					t.Errorf("wrong published %s after %s (read error %v)", file, done.Status, err)
				}
			}
			if n := strings.Count(strings.Join(f.remote.commandsFor(f.w.ServerID), "\n"), " up -d "); n != 1 {
				t.Fatalf("up executed %d times", n)
			}
		})
	}
}
