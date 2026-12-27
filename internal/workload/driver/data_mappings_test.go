package driver_test

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/kongshan4219/stackpier/internal/apperr"
	"github.com/kongshan4219/stackpier/internal/remote"
	remotessh "github.com/kongshan4219/stackpier/internal/remote/ssh"
	"github.com/kongshan4219/stackpier/internal/workload/driver"
	"github.com/pkg/sftp"
	gossh "golang.org/x/crypto/ssh"
)

type mappingFakeRemote struct {
	mu           sync.Mutex
	uid          int
	sudoAllowed  bool
	uploads      map[string][]byte
	commands     []string
	stage1Err    string // if non-empty, returned as STACKPIER_STAGE1_ERR|<reason>|<path> with exit 1
	failOnTarget string // target path that fails or disconnects on apply
	disconnectOn string // target path that returns remote.ConnectError on apply
	omitOKOn     string // target path that exits 0 without STACKPIER_TARGET_OK
	emptyDirResp string // response for CheckWorkloadDirEmpty
	intercept    func(string) (remote.CommandResult, error, bool)
}

func newMappingFakeRemote() *mappingFakeRemote {
	return &mappingFakeRemote{
		uid:          0,
		sudoAllowed:  true,
		uploads:      make(map[string][]byte),
		emptyDirResp: "STACKPIER_DIR_EMPTY\n",
	}
}

func (f *mappingFakeRemote) Upload(_ context.Context, _ remote.Target, remotePath string, src io.Reader) error {
	b, err := io.ReadAll(src)
	if err != nil {
		return err
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.uploads[remotePath] = b
	return nil
}

func (f *mappingFakeRemote) FetchHostKey(context.Context, remote.Target) (string, error) {
	return "SHA256:fake", nil
}

func (f *mappingFakeRemote) Exec(_ context.Context, _ remote.Target, cmd string) (remote.CommandResult, error) {
	f.mu.Lock()
	f.commands = append(f.commands, cmd)
	uid := f.uid
	sudoAllowed := f.sudoAllowed
	stage1Err := f.stage1Err
	failOnTarget := f.failOnTarget
	disconnectOn := f.disconnectOn
	omitOKOn := f.omitOKOn
	emptyDirResp := f.emptyDirResp
	f.mu.Unlock()
	if f.intercept != nil {
		if result, err, handled := f.intercept(cmd); handled {
			return result, err
		}
	}

	switch {
	case strings.Contains(cmd, "STACKPIER_SYNC_PROBE"):
		if uid != 0 && !sudoAllowed && strings.Contains(cmd, "sudo -n") {
			return remote.CommandResult{Stderr: "sudo: a password is required", ExitCode: 1}, nil
		}
		return remote.CommandResult{
			Stdout:   fmt.Sprintf("UID=%d\nSUDO_OK=%v\n", uid, sudoAllowed),
			ExitCode: 0,
		}, nil

	case strings.Contains(cmd, "STACKPIER_STAGE_CREATE") || strings.Contains(cmd, "mkdir -m 0700"):
		// Extract token if createStageDirUsing emits a marker echo.
		if idx := strings.Index(cmd, "printf '%s\\n' '"); idx >= 0 {
			rest := cmd[idx+len("printf '%s\\n' '"):]
			if end := strings.IndexByte(rest, '\''); end >= 0 {
				return remote.CommandResult{Stdout: rest[:end] + "\n", ExitCode: 0}, nil
			}
		}
		return remote.CommandResult{ExitCode: 0}, nil

	case strings.Contains(cmd, "STACKPIER_STAGE1_CHECK"):
		if stage1Err != "" {
			return remote.CommandResult{Stdout: stage1Err + "\n", ExitCode: 1}, nil
		}
		return remote.CommandResult{Stdout: "STACKPIER_STAGE1_OK\n", ExitCode: 0}, nil

	case strings.Contains(cmd, "STACKPIER_APPLY_TARGET"):
		if disconnectOn != "" && strings.Contains(cmd, disconnectOn) {
			return remote.CommandResult{}, &remote.ConnectError{Message: "connection reset by peer"}
		}
		if failOnTarget != "" && strings.Contains(cmd, failOnTarget) {
			return remote.CommandResult{Stderr: "disk full", ExitCode: 1}, nil
		}
		if omitOKOn != "" && strings.Contains(cmd, omitOKOn) {
			return remote.CommandResult{Stdout: "", ExitCode: 0}, nil
		}
		return remote.CommandResult{Stdout: "STACKPIER_TARGET_OK\n", ExitCode: 0}, nil

	case strings.Contains(cmd, "STACKPIER_CHECK_DIR_EMPTY"):
		return remote.CommandResult{Stdout: emptyDirResp, ExitCode: 0}, nil

	case strings.Contains(cmd, "rm -rf"):
		return remote.CommandResult{ExitCode: 0}, nil
	}

	return remote.CommandResult{ExitCode: 0}, nil
}

func (f *mappingFakeRemote) stageCleanupCalled() bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, cmd := range f.commands {
		if strings.Contains(cmd, "/tmp/stackpier-stage-") && strings.Contains(cmd, "rm -rf") {
			return true
		}
	}
	return false
}

func TestSyncDataMappings_TwoPhaseSuccessAndSecretRedaction(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	srcRoot := t.TempDir()
	secretPayload := "SUPER_SECRET_MAPPING_CONTENT_998877"
	if err := os.MkdirAll(filepath.Join(srcRoot, "seed", "tpl", "empty-sub"), 0o755); err != nil {
		t.Fatalf("mkdir seed: %v", err)
	}
	filePath := filepath.Join(srcRoot, "seed", "app.yaml")
	if err := os.WriteFile(filePath, []byte(secretPayload), 0o600); err != nil {
		t.Fatalf("write app.yaml: %v", err)
	}
	tplFile := filepath.Join(srcRoot, "seed", "tpl", "nested.txt")
	if err := os.WriteFile(tplFile, []byte("nested-data"), 0o640); err != nil {
		t.Fatalf("write nested.txt: %v", err)
	}

	fake := newMappingFakeRemote()
	fake.uid = 0
	fake.sudoAllowed = true
	sd := driver.NewSystemdDriver(fake, fake)

	var out bytes.Buffer
	enteredApply := false
	var stateEvents []string

	res, err := sd.SyncDataMappings(ctx, driver.SyncDataMappingsRequest{
		Target: remote.Target{
			ServerID: "srv-1",
			Host:     "10.0.0.1",
			Username: "root",
			UseSudo:  false,
		},
		ManagedRoot: "/opt/stackpier",
		Slug:        "demo",
		WorkloadDir: "/opt/stackpier/workloads/demo",
		TaskID:      "task-sync-1",
		RunUser:     "appuser",
		SourceRoot:  srcRoot,
		Mappings: []driver.DataMappingItem{
			{
				Kind:          "file",
				RawMapping:    "seed/app.yaml:config/app.yaml",
				LocalSource:   "seed/app.yaml",
				RemoteRelPath: "config/app.yaml",
				RemoteAbsPath: "/opt/stackpier/workloads/demo/config/app.yaml",
			},
			{
				Kind:          "directory",
				RawMapping:    "seed/tpl:templates",
				LocalSource:   "seed/tpl",
				RemoteRelPath: "templates",
				RemoteAbsPath: "/opt/stackpier/workloads/demo/templates",
			},
		},
		Output: &out,
		OnEnteringApply: func(context.Context) error {
			enteredApply = true
			return nil
		},
		OnTargetState: func(_ context.Context, targetPath, state string) error {
			stateEvents = append(stateEvents, targetPath+"="+state)
			return nil
		},
	})
	if err != nil {
		t.Fatalf("SyncDataMappings failed: %v", err)
	}
	if !enteredApply {
		t.Fatal("OnEnteringApply was not called")
	}
	if !fake.stageCleanupCalled() {
		t.Fatal("remote staging directory was not cleaned up")
	}
	if res.Stage != "" {
		t.Fatalf("res.Stage = %q, want empty on success", res.Stage)
	}
	wantEvents := []string{
		"/opt/stackpier/workloads/demo/config/app.yaml=unknown",
		"/opt/stackpier/workloads/demo/config/app.yaml=confirmed",
		"/opt/stackpier/workloads/demo/templates=unknown",
		"/opt/stackpier/workloads/demo/templates=confirmed",
	}
	if !slices.Equal(stateEvents, wantEvents) {
		t.Fatalf("stateEvents = %v, want %v", stateEvents, wantEvents)
	}

	// Verify empty-sub was included in directory manifest upload.
	foundEmptySub := false
	for p, b := range fake.uploads {
		if strings.Contains(p, "keep-dirs-") && strings.Contains(string(b), "empty-sub") {
			foundEmptySub = true
		}
	}
	if !foundEmptySub {
		t.Fatal("expected empty-sub in uploaded directory manifest")
	}

	// Verify sudo -n and chown for RunUser were emitted, and secret content never leaked into logs or commands.
	sawSudoChown := false
	for _, cmd := range fake.commands {
		if strings.Contains(cmd, secretPayload) {
			t.Fatalf("secret file content leaked into remote command: %s", cmd)
		}
		if !strings.Contains(cmd, "sudo -n") && strings.Contains(cmd, "chown") && strings.Contains(cmd, "appuser") {
			sawSudoChown = true
		}
	}
	if !sawSudoChown {
		t.Fatal("expected direct chown for run_user=appuser")
	}
	if strings.Contains(out.String(), secretPayload) {
		t.Fatalf("secret file content leaked into task output: %s", out.String())
	}
}

func TestSyncDataMappings_LocalSourceErrorsAbortBeforeApply(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	t.Run("second item missing aborts whole batch in prepare stage", func(t *testing.T) {
		srcRoot := t.TempDir()
		if err := os.WriteFile(filepath.Join(srcRoot, "ok.txt"), []byte("ok"), 0o644); err != nil {
			t.Fatalf("write ok.txt: %v", err)
		}
		fake := newMappingFakeRemote()
		sd := driver.NewSystemdDriver(fake, fake)
		entered := false

		res, err := sd.SyncDataMappings(ctx, driver.SyncDataMappingsRequest{
			Target:      remote.Target{Host: "10.0.0.1", Username: "root"},
			ManagedRoot: "/opt/stackpier",
			Slug:        "demo",
			WorkloadDir: "/opt/stackpier/workloads/demo",
			TaskID:      "task-missing",
			SourceRoot:  srcRoot,
			Mappings: []driver.DataMappingItem{
				{Kind: "file", RawMapping: "ok.txt:a.txt", LocalSource: "ok.txt", RemoteRelPath: "a.txt", RemoteAbsPath: "/opt/stackpier/workloads/demo/a.txt"},
				{Kind: "directory", RawMapping: "missing-dir:sub", LocalSource: "missing-dir", RemoteRelPath: "sub", RemoteAbsPath: "/opt/stackpier/workloads/demo/sub"},
			},
			OnEnteringApply: func(context.Context) error {
				entered = true
				return nil
			},
		})
		if err == nil {
			t.Fatal("expected error for missing source directory")
		}
		if entered {
			t.Fatal("OnEnteringApply must not be called when Stage 1 fails")
		}
		if res.Stage != "prepare" {
			t.Fatalf("res.Stage = %q, want prepare", res.Stage)
		}
		if len(fake.commands) != 0 {
			t.Fatalf("expected 0 remote commands when local scan fails, got %d", len(fake.commands))
		}
	})

	t.Run("type mismatch file vs directory rejected", func(t *testing.T) {
		srcRoot := t.TempDir()
		if err := os.MkdirAll(filepath.Join(srcRoot, "adir"), 0o755); err != nil {
			t.Fatalf("mkdir: %v", err)
		}
		fake := newMappingFakeRemote()
		sd := driver.NewSystemdDriver(fake, fake)
		res, err := sd.SyncDataMappings(ctx, driver.SyncDataMappingsRequest{
			Target:      remote.Target{Host: "10.0.0.1", Username: "root"},
			ManagedRoot: "/opt/stackpier",
			Slug:        "demo",
			WorkloadDir: "/opt/stackpier/workloads/demo",
			TaskID:      "task-mismatch",
			SourceRoot:  srcRoot,
			Mappings: []driver.DataMappingItem{
				{Kind: "file", RawMapping: "adir:a", LocalSource: "adir", RemoteRelPath: "a", RemoteAbsPath: "/opt/stackpier/workloads/demo/a"},
			},
		})
		if err == nil || res.Stage != "prepare" {
			t.Fatalf("want prepare error for dir mapped as file, got res=%+v err=%v", res, err)
		}
	})

	t.Run("follows valid symlinks and rejects dangling or cyclic symlinks", func(t *testing.T) {
		srcRoot := t.TempDir()
		realFile := filepath.Join(srcRoot, "real.conf")
		if err := os.WriteFile(realFile, []byte("from-symlink"), 0o644); err != nil {
			t.Fatalf("write real.conf: %v", err)
		}
		linkFile := filepath.Join(srcRoot, "link.conf")
		if err := os.Symlink(realFile, linkFile); err != nil {
			if runtime.GOOS == "windows" {
				t.Skipf("symlink creation unavailable on Windows without privilege: %v", err)
			}
			t.Fatalf("os.Symlink: %v", err)
		}

		// Valid symlink file must be followed and uploaded.
		fake := newMappingFakeRemote()
		sd := driver.NewSystemdDriver(fake, fake)
		_, err := sd.SyncDataMappings(ctx, driver.SyncDataMappingsRequest{
			Target:      remote.Target{Host: "10.0.0.1", Username: "root"},
			ManagedRoot: "/opt/stackpier",
			Slug:        "demo",
			WorkloadDir: "/opt/stackpier/workloads/demo",
			TaskID:      "task-symlink-ok",
			SourceRoot:  srcRoot,
			Mappings: []driver.DataMappingItem{
				{Kind: "file", RawMapping: "link.conf:config/app.conf", LocalSource: "link.conf", RemoteRelPath: "config/app.conf", RemoteAbsPath: "/opt/stackpier/workloads/demo/config/app.conf"},
			},
		})
		if err != nil {
			t.Fatalf("valid symlink file sync failed: %v", err)
		}

		// Dangling symlink must fail in prepare stage.
		dangling := filepath.Join(srcRoot, "dangling.conf")
		if err := os.Symlink(filepath.Join(srcRoot, "nonexistent"), dangling); err != nil {
			t.Fatalf("os.Symlink dangling: %v", err)
		}
		res, err := sd.SyncDataMappings(ctx, driver.SyncDataMappingsRequest{
			Target:      remote.Target{Host: "10.0.0.1", Username: "root"},
			ManagedRoot: "/opt/stackpier",
			Slug:        "demo",
			WorkloadDir: "/opt/stackpier/workloads/demo",
			TaskID:      "task-dangling",
			SourceRoot:  srcRoot,
			Mappings: []driver.DataMappingItem{
				{Kind: "file", RawMapping: "dangling.conf:config/app.conf", LocalSource: "dangling.conf", RemoteRelPath: "config/app.conf", RemoteAbsPath: "/opt/stackpier/workloads/demo/config/app.conf"},
			},
		})
		if err == nil || res.Stage != "prepare" {
			t.Fatalf("want prepare error for dangling symlink, got res=%+v err=%v", res, err)
		}

		// Cyclic directory symlink must fail in prepare stage without infinite recursion.
		cycDir := filepath.Join(srcRoot, "cyc")
		if err := os.MkdirAll(filepath.Join(cycDir, "sub"), 0o755); err != nil {
			t.Fatalf("mkdir cyc: %v", err)
		}
		if err := os.Symlink(cycDir, filepath.Join(cycDir, "sub", "loop")); err != nil {
			t.Fatalf("os.Symlink loop: %v", err)
		}
		res, err = sd.SyncDataMappings(ctx, driver.SyncDataMappingsRequest{
			Target:      remote.Target{Host: "10.0.0.1", Username: "root"},
			ManagedRoot: "/opt/stackpier",
			Slug:        "demo",
			WorkloadDir: "/opt/stackpier/workloads/demo",
			TaskID:      "task-cycle",
			SourceRoot:  srcRoot,
			Mappings: []driver.DataMappingItem{
				{Kind: "directory", RawMapping: "cyc:data", LocalSource: "cyc", RemoteRelPath: "data", RemoteAbsPath: "/opt/stackpier/workloads/demo/data"},
			},
		})
		if err == nil || res.Stage != "prepare" {
			t.Fatalf("want prepare error for cyclic symlink, got res=%+v err=%v", res, err)
		}
	})
}

func TestSyncDataMappings_RemoteStage1FailureAndStage2PartialDisconnect(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	srcRoot := t.TempDir()
	for _, f := range []string{"a.txt", "b.txt", "c.txt"} {
		if err := os.WriteFile(filepath.Join(srcRoot, f), []byte("data-"+f), 0o644); err != nil {
			t.Fatalf("write %s: %v", f, err)
		}
	}
	if err := os.MkdirAll(filepath.Join(srcRoot, "empty-dir"), 0o755); err != nil {
		t.Fatalf("mkdir empty-dir: %v", err)
	}

	t.Run("remote stage1 check rejects mountpoint and cleans staging without applying", func(t *testing.T) {
		fake := newMappingFakeRemote()
		fake.stage1Err = "STACKPIER_STAGE1_ERR|unsafe_mount|/opt/stackpier/workloads/demo/empty"
		sd := driver.NewSystemdDriver(fake, fake)
		entered := false

		res, err := sd.SyncDataMappings(ctx, driver.SyncDataMappingsRequest{
			Target:      remote.Target{Host: "10.0.0.1", Username: "root"},
			ManagedRoot: "/opt/stackpier",
			Slug:        "demo",
			WorkloadDir: "/opt/stackpier/workloads/demo",
			TaskID:      "task-s1-mount",
			SourceRoot:  srcRoot,
			Mappings: []driver.DataMappingItem{
				{Kind: "directory", RawMapping: "empty-dir:empty", LocalSource: "empty-dir", RemoteRelPath: "empty", RemoteAbsPath: "/opt/stackpier/workloads/demo/empty"},
			},
			OnEnteringApply: func(context.Context) error {
				entered = true
				return nil
			},
		})
		if err == nil {
			t.Fatal("expected Stage 1 error")
		}
		if entered {
			t.Fatal("OnEnteringApply must not be called on Stage 1 remote failure")
		}
		if res.Stage != "prepare" {
			t.Fatalf("res.Stage = %q, want prepare", res.Stage)
		}
		if !fake.stageCleanupCalled() {
			t.Fatal("staging directory must be cleaned up on Stage 1 failure")
		}
		var appErr *apperr.AppError
		if !errors.As(err, &appErr) {
			t.Fatalf("expected AppError, got %T: %v", err, err)
		}
		details, _ := appErr.Details.(map[string]any)
		if details["reason"] != "unsafe_mount" {
			t.Fatalf("details.reason = %v, want unsafe_mount", details["reason"])
		}
	})

	t.Run("stage2 disconnect after first target leaves confirmed, unknown, not_started", func(t *testing.T) {
		fake := newMappingFakeRemote()
		fake.disconnectOn = "/opt/stackpier/workloads/demo/b.txt"
		sd := driver.NewSystemdDriver(fake, fake)

		res, err := sd.SyncDataMappings(ctx, driver.SyncDataMappingsRequest{
			Target:      remote.Target{Host: "10.0.0.1", Username: "root"},
			ManagedRoot: "/opt/stackpier",
			Slug:        "demo",
			WorkloadDir: "/opt/stackpier/workloads/demo",
			TaskID:      "task-s2-disc",
			SourceRoot:  srcRoot,
			Mappings: []driver.DataMappingItem{
				{Kind: "file", RawMapping: "a.txt:a.txt", LocalSource: "a.txt", RemoteRelPath: "a.txt", RemoteAbsPath: "/opt/stackpier/workloads/demo/a.txt"},
				{Kind: "file", RawMapping: "b.txt:b.txt", LocalSource: "b.txt", RemoteRelPath: "b.txt", RemoteAbsPath: "/opt/stackpier/workloads/demo/b.txt"},
				{Kind: "file", RawMapping: "c.txt:c.txt", LocalSource: "c.txt", RemoteRelPath: "c.txt", RemoteAbsPath: "/opt/stackpier/workloads/demo/c.txt"},
			},
		})
		if err == nil {
			t.Fatal("expected Stage 2 disconnect error")
		}
		if res.Stage != "sync" {
			t.Fatalf("res.Stage = %q, want sync", res.Stage)
		}
		if res.Results["/opt/stackpier/workloads/demo/a.txt"] != "confirmed" ||
			res.Results["/opt/stackpier/workloads/demo/b.txt"] != "unknown" ||
			res.Results["/opt/stackpier/workloads/demo/c.txt"] != "not_started" {
			t.Fatalf("unexpected target results: %+v", res.Results)
		}
		if !fake.stageCleanupCalled() {
			t.Fatal("staging directory must be cleaned up on Stage 2 failure")
		}
	})

	t.Run("missing confirmation marker treats target as unknown and aborts", func(t *testing.T) {
		fake := newMappingFakeRemote()
		fake.omitOKOn = "/opt/stackpier/workloads/demo/a.txt"
		sd := driver.NewSystemdDriver(fake, fake)

		res, err := sd.SyncDataMappings(ctx, driver.SyncDataMappingsRequest{
			Target:      remote.Target{Host: "10.0.0.1", Username: "root"},
			ManagedRoot: "/opt/stackpier",
			Slug:        "demo",
			WorkloadDir: "/opt/stackpier/workloads/demo",
			TaskID:      "task-s2-nook",
			SourceRoot:  srcRoot,
			Mappings: []driver.DataMappingItem{
				{Kind: "file", RawMapping: "a.txt:a.txt", LocalSource: "a.txt", RemoteRelPath: "a.txt", RemoteAbsPath: "/opt/stackpier/workloads/demo/a.txt"},
			},
		})
		if err == nil || res.Stage != "sync" || res.Results["/opt/stackpier/workloads/demo/a.txt"] != "unknown" {
			t.Fatalf("want sync failure with unknown result, got res=%+v err=%v", res, err)
		}
	})
}

func TestCheckWorkloadDirEmpty(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	t.Run("empty dir passes", func(t *testing.T) {
		fake := newMappingFakeRemote()
		sd := driver.NewSystemdDriver(fake, fake)
		if err := sd.CheckWorkloadDirEmpty(ctx, remote.Target{Host: "10.0.0.1", Username: "root"}, "/opt/stackpier", "demo", "/opt/stackpier/workloads/demo"); err != nil {
			t.Fatalf("CheckWorkloadDirEmpty on empty dir failed: %v", err)
		}
	})

	t.Run("non-empty dir returns 409 namespace_residuals_exist with paths", func(t *testing.T) {
		fake := newMappingFakeRemote()
		fake.emptyDirResp = "STACKPIER_DIR_RESIDUAL|/opt/stackpier/workloads/demo/config\nSTACKPIER_DIR_RESIDUAL|/opt/stackpier/workloads/demo/data\n"
		sd := driver.NewSystemdDriver(fake, fake)
		err := sd.CheckWorkloadDirEmpty(ctx, remote.Target{Host: "10.0.0.1", Username: "root"}, "/opt/stackpier", "demo", "/opt/stackpier/workloads/demo")
		var appErr *apperr.AppError
		if !errors.As(err, &appErr) || appErr.Status != http.StatusConflict || appErr.Code != apperr.CodeConflict {
			t.Fatalf("CheckWorkloadDirEmpty non-empty err = %v, want 409 CONFLICT", err)
		}
		details, _ := appErr.Details.(map[string]any)
		if details["reason"] != "namespace_residuals_exist" {
			t.Fatalf("details.reason = %v, want namespace_residuals_exist", details["reason"])
		}
		paths, _ := details["paths"].([]string)
		want := []string{"/opt/stackpier/workloads/demo/config", "/opt/stackpier/workloads/demo/data"}
		if !slices.Equal(paths, want) {
			t.Fatalf("details.paths = %v, want %v", paths, want)
		}
	})
}

func TestSyncDataMappings_DefenseAssertionsZeroRemoteCommands(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	srcRoot := t.TempDir()
	if err := os.WriteFile(filepath.Join(srcRoot, "a.txt"), []byte("hi"), 0o644); err != nil {
		t.Fatalf("write a.txt: %v", err)
	}
	fake := newMappingFakeRemote()
	sd := driver.NewSystemdDriver(fake, fake)

	cases := []driver.SyncDataMappingsRequest{
		{
			Target:      remote.Target{Host: "10.0.0.1", Username: "root"},
			ManagedRoot: "/opt/stackpier",
			Slug:        "demo",
			WorkloadDir: "/opt/stackpier/workloads/demo",
			TaskID:      "task-sec-1",
			SourceRoot:  srcRoot,
			Mappings: []driver.DataMappingItem{
				{Kind: "file", RawMapping: "a.txt:../escape", LocalSource: "a.txt", RemoteRelPath: "../escape", RemoteAbsPath: "/opt/stackpier/workloads/escape"},
			},
		},
		{
			Target:      remote.Target{Host: "10.0.0.1", Username: "root"},
			ManagedRoot: "/opt/stackpier",
			Slug:        "demo",
			WorkloadDir: "/opt/stackpier/workloads/demo",
			TaskID:      "task-sec-2",
			RunUser:     "root;rm -rf /",
			SourceRoot:  srcRoot,
			Mappings: []driver.DataMappingItem{
				{Kind: "file", RawMapping: "a.txt:a.txt", LocalSource: "a.txt", RemoteRelPath: "a.txt", RemoteAbsPath: "/opt/stackpier/workloads/demo/a.txt"},
			},
		},
	}

	for i, req := range cases {
		res, err := sd.SyncDataMappings(ctx, req)
		if err == nil || res.Stage != "prepare" {
			t.Fatalf("case %d: want prepare validation error, got res=%+v err=%v", i, res, err)
		}
	}
	if len(fake.commands) != 0 || len(fake.uploads) != 0 {
		t.Fatalf("defense assertion failed: remote received %d commands and %d uploads", len(fake.commands), len(fake.uploads))
	}
}

func TestSyncDataMappings_InProcessRealSSHAndSFTP(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	srcRoot := t.TempDir()
	wantContent := []byte("real-sftp-streamed-payload\nline-2\n")
	if err := os.WriteFile(filepath.Join(srcRoot, "seed.conf"), wantContent, 0o600); err != nil {
		t.Fatalf("write seed.conf: %v", err)
	}
	if err := os.MkdirAll(filepath.Join(srcRoot, "empty-src"), 0o755); err != nil {
		t.Fatalf("mkdir empty-src: %v", err)
	}

	// Start an in-process real SSH + SFTP server storing uploads into sftpRoot.
	sftpRoot := t.TempDir()
	_, privKey, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatalf("ed25519.GenerateKey: %v", err)
	}
	signer, err := gossh.NewSignerFromKey(privKey)
	if err != nil {
		t.Fatalf("NewSignerFromKey: %v", err)
	}
	hostFP := gossh.FingerprintSHA256(signer.PublicKey())

	srvCfg := &gossh.ServerConfig{
		PasswordCallback: func(_ gossh.ConnMetadata, pass []byte) (*gossh.Permissions, error) {
			if string(pass) == "secret" {
				return nil, nil
			}
			return nil, errors.New("bad password")
		},
	}
	srvCfg.AddHostKey(signer)

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("net.Listen: %v", err)
	}
	t.Cleanup(func() { _ = ln.Close() })

	var (
		mu         sync.Mutex
		uploadedF0 []byte
		sawCleanup bool
	)

	go func() {
		for {
			rawConn, err := ln.Accept()
			if err != nil {
				return
			}
			go func(c net.Conn) {
				defer c.Close()
				sshConn, chans, reqs, err := gossh.NewServerConn(c, srvCfg)
				if err != nil {
					return
				}
				defer sshConn.Close()
				go gossh.DiscardRequests(reqs)
				for newChan := range chans {
					if newChan.ChannelType() != "session" {
						_ = newChan.Reject(gossh.UnknownChannelType, "unsupported")
						continue
					}
					ch, chReqs, err := newChan.Accept()
					if err != nil {
						continue
					}
					go func(ch gossh.Channel, in <-chan *gossh.Request) {
						defer ch.Close()
						for req := range in {
							switch req.Type {
							case "subsystem":
								var sub struct{ Name string }
								if err := gossh.Unmarshal(req.Payload, &sub); err == nil && sub.Name == "sftp" {
									_ = req.Reply(true, nil)
									handlers := sftp.Handlers{
										FileGet:  sftpMemHandler(sftpRoot),
										FilePut:  sftpMemHandler(sftpRoot),
										FileCmd:  sftpMemHandler(sftpRoot),
										FileList: sftpMemHandler(sftpRoot),
									}
									srv := sftp.NewRequestServer(ch, handlers)
									_ = srv.Serve()
									_ = srv.Close()
									return
								}
								_ = req.Reply(false, nil)
							case "exec":
								var execReq struct{ Cmd string }
								_ = gossh.Unmarshal(req.Payload, &execReq)
								_ = req.Reply(true, nil)
								stdout := ""
								switch {
								case execReq.Cmd == "LC_ALL=C id -u":
									stdout = "0\n"
								case strings.Contains(execReq.Cmd, "STACKPIER_SYNC_PROBE"):
									stdout = "UID=0\nUSER=root\nSUDO_OK=true\n"
								case strings.Contains(execReq.Cmd, "mkdir -m 0700"):
									if idx := strings.Index(execReq.Cmd, "printf '%s\\n' '"); idx >= 0 {
										rest := execReq.Cmd[idx+len("printf '%s\\n' '"):]
										if end := strings.IndexByte(rest, '\''); end >= 0 {
											stdout = rest[:end] + "\n"
										}
									}
								case strings.Contains(execReq.Cmd, "STACKPIER_STAGE1_CHECK"):
									// Read uploaded f0 from sftpRoot to prove real SFTP transfer succeeded.
									_ = filepath.WalkDir(sftpRoot, func(p string, d os.DirEntry, walkErr error) error {
										if walkErr == nil && !d.IsDir() && filepath.Base(p) == "f0" {
											if b, readErr := os.ReadFile(p); readErr == nil {
												mu.Lock()
												uploadedF0 = b
												mu.Unlock()
											}
										}
										return nil
									})
									stdout = "STACKPIER_STAGE1_OK\n"
								case strings.Contains(execReq.Cmd, "STACKPIER_APPLY_TARGET"):
									stdout = "STACKPIER_TARGET_OK\n"
								case strings.Contains(execReq.Cmd, "rm -rf"):
									mu.Lock()
									sawCleanup = true
									mu.Unlock()
								}
								_, _ = io.WriteString(ch, stdout)
								exitStatus := make([]byte, 4)
								binary.BigEndian.PutUint32(exitStatus, 0)
								_, _ = ch.SendRequest("exit-status", false, exitStatus)
								return
							default:
								_ = req.Reply(false, nil)
							}
						}
					}(ch, chReqs)
				}
			}(rawConn)
		}
	}()

	tcpAddr := ln.Addr().(*net.TCPAddr)
	client := remotessh.NewClient()
	t.Cleanup(func() { client.Close() })
	sd := driver.NewSystemdDriver(client, client)

	res, err := sd.SyncDataMappings(ctx, driver.SyncDataMappingsRequest{
		Target: remote.Target{
			ServerID:           "srv-ssh",
			Host:               "127.0.0.1",
			Port:               tcpAddr.Port,
			Username:           "root",
			AuthType:           remote.AuthTypePassword,
			Secret:             "secret",
			HostKeyFingerprint: hostFP,
		},
		ManagedRoot: "/opt/stackpier",
		Slug:        "demo",
		WorkloadDir: "/opt/stackpier/workloads/demo",
		TaskID:      "task-real-ssh",
		SourceRoot:  srcRoot,
		Mappings: []driver.DataMappingItem{
			{Kind: "file", RawMapping: "seed.conf:config/seed.conf", LocalSource: "seed.conf", RemoteRelPath: "config/seed.conf", RemoteAbsPath: "/opt/stackpier/workloads/demo/config/seed.conf"},
			{Kind: "directory", RawMapping: "empty-src:empty-dst", LocalSource: "empty-src", RemoteRelPath: "empty-dst", RemoteAbsPath: "/opt/stackpier/workloads/demo/empty-dst"},
		},
	})
	if err != nil {
		t.Fatalf("SyncDataMappings over real SSH/SFTP failed: %v", err)
	}
	if res.Results["/opt/stackpier/workloads/demo/config/seed.conf"] != "confirmed" ||
		res.Results["/opt/stackpier/workloads/demo/empty-dst"] != "confirmed" {
		t.Fatalf("unexpected results: %+v", res.Results)
	}

	mu.Lock()
	gotF0 := append([]byte(nil), uploadedF0...)
	cleaned := sawCleanup
	mu.Unlock()
	if !bytes.Equal(gotF0, wantContent) {
		t.Fatalf("SFTP uploaded content = %q, want %q", string(gotF0), string(wantContent))
	}
	if !cleaned {
		t.Fatal("expected remote staging cleanup command after real SSH sync")
	}
}

func directorySyncRequest(t *testing.T) driver.SyncDataMappingsRequest {
	t.Helper()
	const wd = "/opt/stackpier/workloads/demo"
	root := t.TempDir()
	if err := os.Mkdir(filepath.Join(root, "src"), 0755); err != nil {
		t.Fatal(err)
	}
	return driver.SyncDataMappingsRequest{Target: remote.Target{Username: "root"}, ManagedRoot: "/opt/stackpier", Slug: "demo", WorkloadDir: wd, TaskID: "task-dir", SourceRoot: root,
		Mappings: []driver.DataMappingItem{{Kind: "directory", LocalSource: "src", RemoteRelPath: "data", RemoteAbsPath: wd + "/data"}}}
}

func TestDirectorySyncReceiptsAndDiagnostics(t *testing.T) {
	const private = "private-diagnostic-sample"
	for _, tc := range []struct {
		name, command, stage, state string
		reply                       remote.CommandResult
		err                         error
		code                        string
	}{
		{"prepare receipt", "STACKPIER_STAGE1_CHECK", "prepare", "not_started", remote.CommandResult{Stdout: "incomplete STACKPIER_STAGE1_OK"}, nil, apperr.CodeInternalError},
		{"apply receipt", "STACKPIER_APPLY_TARGET", "sync", "unknown", remote.CommandResult{Stdout: "STACKPIER_TARGET_OK extra"}, nil, apperr.CodeInternalError},
		{"unexpected preflight detail", "STACKPIER_STAGE1_CHECK", "prepare", "not_started", remote.CommandResult{Stdout: "STACKPIER_STAGE1_ERR|unsafe_mount|" + private, ExitCode: 1}, nil, ""},
		{"permission diagnostic", "STACKPIER_STAGE1_CHECK", "prepare", "not_started", remote.CommandResult{Stdout: "STACKPIER_STAGE1_ERR|stat_failed|/opt/stackpier", Stderr: "permission denied: " + private, ExitCode: 1}, nil, apperr.CodeRemotePermissionDenied},
		{"stage create output", "mkdir -m 0700", "prepare", "not_started", remote.CommandResult{Stderr: private, ExitCode: 1}, nil, apperr.CodeInternalError},
		{"transport diagnostic", "STACKPIER_APPLY_TARGET", "sync", "unknown", remote.CommandResult{}, &remote.ConnectError{Message: private}, apperr.CodeSSHConnectFailed},
		{"missing unprivileged identity", "STACKPIER_SYNC_PROBE", "prepare", "not_started", remote.CommandResult{Stdout: "UID=1000\nSUDO_OK=false\n"}, nil, apperr.CodeRemotePermissionDenied},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req := directorySyncRequest(t)
			req.RunUser = "worker"
			var output bytes.Buffer
			req.Output = &output
			f := newMappingFakeRemote()
			f.intercept = func(cmd string) (remote.CommandResult, error, bool) {
				return tc.reply, tc.err, strings.Contains(cmd, tc.command)
			}
			res, err := driver.NewSystemdDriver(f, f).SyncDataMappings(context.Background(), req)
			var ae *apperr.AppError
			if !errors.As(err, &ae) || res.Stage != tc.stage || res.Results[req.Mappings[0].RemoteAbsPath] != tc.state {
				t.Fatalf("unexpected result %+v, %v", res, err)
			}
			if tc.code != "" && ae.Code != tc.code {
				t.Errorf("code %s, want %s", ae.Code, tc.code)
			}
			if strings.Contains(fmt.Sprint(ae.Message, ae.Details, output.String()), private) {
				t.Error("private diagnostic surfaced")
			}
		})
	}
}

func TestDirectorySyncApplyCommandBounded(t *testing.T) {
	req := directorySyncRequest(t)
	applySize := func() int {
		t.Helper()
		f := newMappingFakeRemote()
		_, err := driver.NewSystemdDriver(f, f).SyncDataMappings(context.Background(), req)
		if err != nil {
			t.Fatal(err)
		}
		for _, cmd := range f.commands {
			if strings.Contains(cmd, "STACKPIER_APPLY_TARGET") {
				return len(cmd)
			}
		}
		t.Fatal("no apply")
		return 0
	}
	empty := applySize()
	for i := range 100 {
		dirPath := filepath.Join(req.SourceRoot, "src", fmt.Sprintf("directory-%03d", i))
		if err := os.Mkdir(dirPath, 0755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dirPath, fmt.Sprintf("item-%03d.txt", i)), []byte("payload"), 0640); err != nil {
			t.Fatal(err)
		}
	}
	if size := applySize(); size > empty+128 {
		t.Fatalf("apply grew from %d to %d bytes", empty, size)
	}
}

// Execute the generated scripts only inside the fixture. Model trusted Linux host
// metadata and mountinfo while using real shell, find, sha256sum, and file I/O.
func TestDirectorySyncIsolatedScripts(t *testing.T) {
	sh, err := exec.LookPath("sh")
	if err != nil {
		t.Skip("requires POSIX shell and GNU utilities")
	}
	for _, scenario := range []string{"empty mirror", "ordinary names", "ancestor", "intermediate ancestor", "missing sums", "truncated sums", "changed directory list"} {
		t.Run(scenario, func(t *testing.T) {
			req := directorySyncRequest(t)
			root := t.TempDir()
			pwd := exec.Command(sh, "-c", "pwd -P")
			pwd.Dir = root
			b, err := pwd.Output()
			if err != nil {
				t.Fatal(err)
			}
			sandbox := strings.TrimSpace(string(b))
			// Use simple relative operands for fixture setup on Windows and Unix alike.
			for _, p := range []string{"stage", "parent/wd/data/obsolete", "parent/wd/sibling"} {
				if err := os.MkdirAll(filepath.Join(root, p), 0755); err != nil {
					t.Fatal(err)
				}
			}
			if err := os.Mkdir(filepath.Join(req.SourceRoot, "src", "empty child"), 0755); err != nil {
				t.Fatal(err)
			}
			if scenario == "ordinary names" {
				if err := os.WriteFile(filepath.Join(req.SourceRoot, "src", " - report '1' "), []byte("sample"), 0640); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(filepath.Join(req.SourceRoot, "src", "-dash-file"), []byte("dash-sample"), 0640); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(filepath.Join(root, "parent", "wd", "data", "-old-dash"), []byte("obsolete"), 0640); err != nil {
					t.Fatal(err)
				}
			}
			f := newMappingFakeRemote()
			f.intercept = func(cmd string) (remote.CommandResult, error, bool) {
				verify := strings.Contains(cmd, "STACKPIER_STAGE1_CHECK")
				if !verify && !strings.Contains(cmd, "STACKPIER_APPLY_TARGET") {
					return remote.CommandResult{}, nil, false
				}
				var stage string
				for p, data := range f.uploads {
					stage = path.Dir(p)
					if !verify {
						break
					}
					name := path.Base(p)
					if scenario == "missing sums" && name == "sha256sums" {
						continue
					}
					if scenario == "truncated sums" && name == "sha256sums" {
						_, tail, _ := strings.Cut(string(data), "\n")
						data = []byte(tail)
					}
					if scenario == "changed directory list" && strings.HasPrefix(name, "keep-dirs-") {
						data = nil
					}
					if err := os.WriteFile(filepath.Join(root, "stage", name), data, 0600); err != nil {
						t.Fatal(err)
					}
				}
				if stage == "" {
					t.Fatal("missing staged metadata")
				}
				cmd = strings.NewReplacer(stage, sandbox+"/stage", req.WorkloadDir, sandbox+"/parent/wd", "/proc/self/mountinfo", "mountinfo").Replace(cmd)
				if err := os.WriteFile(filepath.Join(root, "mountinfo"), []byte("1 2 0:1 / / rw - ext4 /dev/root rw\n"), 0600); err != nil {
					t.Fatal(err)
				}
				prefix := `stat() { case "$1,$2" in '-c,%u') echo 0;; '-c,%u:%a') case "$4" in */stage) echo 0:700;; */parent) echo 0:$PARENT_MODE;; */wd) echo 0:$WD_MODE;; *) echo 0:755;; esac;; *) command stat "$@";; esac; }
sh() { shift; eval "$1"; }
`
				wdMode := "755"
				parentMode := "755"
				if scenario == "ancestor" {
					wdMode = "777"
				}
				if scenario == "intermediate ancestor" {
					parentMode = "777"
				}
				cmd = "WD_MODE=" + wdMode + "\nPARENT_MODE=" + parentMode + "\n" + prefix + strings.ReplaceAll(cmd, "[ -k /tmp ]", "true")
				run := exec.Command(sh, "-c", cmd)
				run.Dir = root
				var out, diag bytes.Buffer
				run.Stdout = &out
				run.Stderr = &diag
				err := run.Run()
				code := 0
				if err != nil {
					if run.ProcessState == nil {
						t.Fatal(err)
					}
					code = run.ProcessState.ExitCode()
				}
				return remote.CommandResult{Stdout: out.String(), Stderr: diag.String(), ExitCode: code}, nil, true
			}
			res, err := driver.NewSystemdDriver(f, f).SyncDataMappings(context.Background(), req)
			if scenario != "empty mirror" && scenario != "ordinary names" {
				if err == nil || res.Stage != "prepare" {
					t.Fatalf("wanted prepare failure, got %+v %v", res, err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			for _, p := range []string{"parent/wd/data/empty child", "parent/wd/sibling"} {
				if _, err := os.Stat(filepath.Join(root, p)); err != nil {
					t.Fatal(err)
				}
			}
			if _, err := os.Stat(filepath.Join(root, "parent/wd/data/obsolete")); !os.IsNotExist(err) {
				t.Fatal("obsolete directory survived")
			}
			if scenario == "ordinary names" {
				b, err := os.ReadFile(filepath.Join(root, "parent/wd/data", " - report '1' "))
				if err != nil || string(b) != "sample" {
					t.Fatalf("file copy: %q %v", b, err)
				}
				b2, err := os.ReadFile(filepath.Join(root, "parent/wd/data", "-dash-file"))
				if err != nil || string(b2) != "dash-sample" {
					t.Fatalf("dash file copy: %q %v", b2, err)
				}
				if _, err := os.Stat(filepath.Join(root, "parent/wd/data", "-old-dash")); !os.IsNotExist(err) {
					t.Fatal("obsolete dash file survived")
				}
			}
		})
	}
}

func TestCheckWorkloadDirEmpty_IsolatedScriptAndErrors(t *testing.T) {
	sh, err := exec.LookPath("sh")
	if err != nil {
		t.Skip("requires POSIX shell and GNU utilities")
	}
	const wd = "/opt/stackpier/workloads/demo"
	const private = "private-check-empty-secret"

	sandboxPath := func(t *testing.T, dir string) string {
		t.Helper()
		pwd := exec.Command(sh, "-c", "pwd -P")
		pwd.Dir = dir
		b, err := pwd.Output()
		if err != nil {
			t.Fatal(err)
		}
		return strings.TrimSpace(string(b))
	}

	t.Run("find permission failure not misclassified as empty", func(t *testing.T) {
		root := t.TempDir()
		sandbox := sandboxPath(t, root)
		if err := os.MkdirAll(filepath.Join(root, "wd"), 0o755); err != nil {
			t.Fatal(err)
		}
		fakeBin := filepath.Join(root, "fakebin")
		if err := os.MkdirAll(fakeBin, 0o755); err != nil {
			t.Fatal(err)
		}
		findStub := "#!/bin/sh\nprintf 'find: permission denied: " + private + "\\n' >&2\nexit 1\n"
		if err := os.WriteFile(filepath.Join(fakeBin, "find"), []byte(findStub), 0o755); err != nil {
			t.Fatal(err)
		}

		f := newMappingFakeRemote()
		f.intercept = func(cmd string) (remote.CommandResult, error, bool) {
			if !strings.Contains(cmd, "STACKPIER_CHECK_DIR_EMPTY") {
				return remote.CommandResult{}, nil, false
			}
			cmd = strings.ReplaceAll(cmd, wd, sandbox+"/wd")
			run := exec.Command(sh, "-c", "PATH="+driver.ShellQuote(sandbox+"/fakebin")+":\"$PATH\"\n"+cmd)
			run.Dir = root
			var out, diag bytes.Buffer
			run.Stdout = &out
			run.Stderr = &diag
			runErr := run.Run()
			code := 0
			if runErr != nil {
				if run.ProcessState == nil {
					t.Fatal(runErr)
				}
				code = run.ProcessState.ExitCode()
			}
			return remote.CommandResult{Stdout: out.String(), Stderr: diag.String(), ExitCode: code}, nil, true
		}

		err := driver.NewSystemdDriver(f, f).CheckWorkloadDirEmpty(context.Background(), remote.Target{Host: "10.0.0.1", Username: "ops"}, "/opt/stackpier", "demo", wd)
		var ae *apperr.AppError
		if !errors.As(err, &ae) || ae.Code != apperr.CodeRemotePermissionDenied {
			t.Fatalf("err = %v, want REMOTE_PERMISSION_DENIED (find failure must not be treated as empty)", err)
		}
		if strings.Contains(fmt.Sprint(ae.Message, ae.Details), private) {
			t.Fatalf("private diagnostic leaked in CheckWorkloadDirEmpty error: %v", ae)
		}
	})

	t.Run("isolated empty, absent, and residual entries", func(t *testing.T) {
		for _, tc := range []struct {
			name         string
			setup        func(root string)
			wantConflict bool
			wantPaths    []string
		}{
			{
				name:  "absent dir passes",
				setup: func(string) {},
			},
			{
				name: "empty dir passes",
				setup: func(root string) {
					if err := os.MkdirAll(filepath.Join(root, "wd"), 0o755); err != nil {
						t.Fatal(err)
					}
				},
			},
			{
				name: "residuals reported sorted",
				setup: func(root string) {
					if err := os.MkdirAll(filepath.Join(root, "wd"), 0o755); err != nil {
						t.Fatal(err)
					}
					for _, name := range []string{"zeta.txt", "alpha.txt"} {
						if err := os.WriteFile(filepath.Join(root, "wd", name), []byte("x"), 0o644); err != nil {
							t.Fatal(err)
						}
					}
				},
				wantConflict: true,
				wantPaths:    []string{wd + "/alpha.txt", wd + "/zeta.txt"},
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				root := t.TempDir()
				sandbox := sandboxPath(t, root)
				tc.setup(root)

				f := newMappingFakeRemote()
				f.intercept = func(cmd string) (remote.CommandResult, error, bool) {
					if !strings.Contains(cmd, "STACKPIER_CHECK_DIR_EMPTY") {
						return remote.CommandResult{}, nil, false
					}
					mapped := strings.ReplaceAll(cmd, wd, sandbox+"/wd")
					run := exec.Command(sh, "-c", mapped)
					run.Dir = root
					var out, diag bytes.Buffer
					run.Stdout = &out
					run.Stderr = &diag
					runErr := run.Run()
					code := 0
					if runErr != nil {
						if run.ProcessState == nil {
							t.Fatal(runErr)
						}
						code = run.ProcessState.ExitCode()
					}
					stdout := strings.ReplaceAll(out.String(), sandbox+"/wd", wd)
					return remote.CommandResult{Stdout: stdout, Stderr: diag.String(), ExitCode: code}, nil, true
				}

				err := driver.NewSystemdDriver(f, f).CheckWorkloadDirEmpty(context.Background(), remote.Target{Host: "10.0.0.1", Username: "root"}, "/opt/stackpier", "demo", wd)
				if !tc.wantConflict {
					if err != nil {
						t.Fatalf("unexpected error: %v", err)
					}
					return
				}
				var ae *apperr.AppError
				if !errors.As(err, &ae) || ae.Code != apperr.CodeConflict {
					t.Fatalf("err = %v, want 409 CONFLICT", err)
				}
				details, _ := ae.Details.(map[string]any)
				paths, _ := details["paths"].([]string)
				if !slices.Equal(paths, tc.wantPaths) {
					t.Fatalf("paths = %v, want %v", paths, tc.wantPaths)
				}
			})
		}
	})

	t.Run("unconfirmed receipt, residual redaction, and transport error redaction", func(t *testing.T) {
		for _, badResp := range []string{"STACKPIER_DIR_EMPTY extra\n", "noise\nSTACKPIER_DIR_EMPTY\n"} {
			f := newMappingFakeRemote()
			f.emptyDirResp = badResp
			if err := driver.NewSystemdDriver(f, f).CheckWorkloadDirEmpty(context.Background(), remote.Target{Host: "10.0.0.1", Username: "root"}, "/opt/stackpier", "demo", wd); err == nil {
				t.Fatalf("expected error for non-exact STACKPIER_DIR_EMPTY receipt %q", badResp)
			}
		}

		fOut := newMappingFakeRemote()
		fOut.emptyDirResp = "STACKPIER_DIR_RESIDUAL|/outside/" + private + "\n"
		err := driver.NewSystemdDriver(fOut, fOut).CheckWorkloadDirEmpty(context.Background(), remote.Target{Host: "10.0.0.1", Username: "root"}, "/opt/stackpier", "demo", wd)
		var aeOut *apperr.AppError
		if !errors.As(err, &aeOut) || aeOut.Code != apperr.CodeConflict {
			t.Fatalf("err = %v, want 409 CONFLICT", err)
		}
		if strings.Contains(fmt.Sprint(aeOut.Message, aeOut.Details), private) {
			t.Fatalf("untrusted residual path leaked: %v", aeOut)
		}

		f2 := newMappingFakeRemote()
		f2.intercept = func(cmd string) (remote.CommandResult, error, bool) {
			return remote.CommandResult{}, &remote.ConnectError{Message: private}, strings.Contains(cmd, "STACKPIER_CHECK_DIR_EMPTY")
		}
		err = driver.NewSystemdDriver(f2, f2).CheckWorkloadDirEmpty(context.Background(), remote.Target{Host: "10.0.0.1", Username: "root"}, "/opt/stackpier", "demo", wd)
		var ae *apperr.AppError
		if !errors.As(err, &ae) || ae.Code != apperr.CodeSSHConnectFailed {
			t.Fatalf("err = %v, want SSH_CONNECT_FAILED", err)
		}
		if strings.Contains(fmt.Sprint(ae.Message, ae.Details), private) {
			t.Fatalf("private transport detail surfaced: %v", ae)
		}
	})
}

func TestSyncDataMappings_TmpTrustCheckedBeforeStagingAndUpload(t *testing.T) {
	sh, err := exec.LookPath("sh")
	if err != nil {
		t.Skip("requires POSIX shell and GNU utilities")
	}
	req := directorySyncRequest(t)
	if err := os.WriteFile(filepath.Join(req.SourceRoot, "src", "secret.conf"), []byte("top-secret-data"), 0o600); err != nil {
		t.Fatal(err)
	}

	root := t.TempDir()
	f := newMappingFakeRemote()
	stageCreated := false
	f.intercept = func(cmd string) (remote.CommandResult, error, bool) {
		if strings.Contains(cmd, "mkdir -m 0700") {
			stageCreated = true
			return remote.CommandResult{ExitCode: 0}, nil, true
		}
		if !strings.Contains(cmd, "STACKPIER_SYNC_PROBE") {
			return remote.CommandResult{}, nil, false
		}
		// Model an untrusted /tmp owned by non-root uid 1000.
		prefix := `stat() { case "$1,$2" in '-c,%u') echo 1000;; *) command stat "$@";; esac; }
id() { case "$1" in -u) echo 0;; -un) echo root;; *) command id "$@";; esac; }
sh() { shift; eval "$1"; }
`
		run := exec.Command(sh, "-c", prefix+strings.ReplaceAll(cmd, "[ -k /tmp ]", "true"))
		run.Dir = root
		var out, diag bytes.Buffer
		run.Stdout = &out
		run.Stderr = &diag
		runErr := run.Run()
		code := 0
		if runErr != nil {
			if run.ProcessState == nil {
				t.Fatal(runErr)
			}
			code = run.ProcessState.ExitCode()
		}
		return remote.CommandResult{Stdout: out.String(), Stderr: diag.String(), ExitCode: code}, nil, true
	}

	res, err := driver.NewSystemdDriver(f, f).SyncDataMappings(context.Background(), req)
	var ae *apperr.AppError
	if !errors.As(err, &ae) || res.Stage != "prepare" {
		t.Fatalf("expected prepare failure on untrusted /tmp, got res=%+v err=%v", res, err)
	}
	details, _ := ae.Details.(map[string]any)
	if details["reason"] != "unsafe_tmp" {
		t.Fatalf("details.reason = %v, want unsafe_tmp", details["reason"])
	}
	if stageCreated {
		t.Fatal("staging directory must not be created before /tmp trust check passes")
	}
	if len(f.uploads) != 0 {
		t.Fatalf("sensitive data must not be uploaded before /tmp trust check passes; got %d uploads", len(f.uploads))
	}
}

func TestDirectorySyncMirrorPruneManifestErrorsDoNotDelete(t *testing.T) {
	sh, err := exec.LookPath("sh")
	if err != nil {
		t.Skip("requires POSIX shell and GNU utilities")
	}
	for _, tc := range []struct {
		name           string
		removeKeepList bool
		breakGrep      bool
	}{
		{name: "missing manifest before apply", removeKeepList: true},
		{name: "grep read error exit 2 during apply", breakGrep: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req := directorySyncRequest(t)
			if err := os.WriteFile(filepath.Join(req.SourceRoot, "src", "keep.txt"), []byte("keep-content"), 0o644); err != nil {
				t.Fatal(err)
			}
			root := t.TempDir()
			pwd := exec.Command(sh, "-c", "pwd -P")
			pwd.Dir = root
			b, err := pwd.Output()
			if err != nil {
				t.Fatal(err)
			}
			sandbox := strings.TrimSpace(string(b))

			for _, p := range []string{"stage", "wd/data/existing-dir"} {
				if err := os.MkdirAll(filepath.Join(root, p), 0o755); err != nil {
					t.Fatal(err)
				}
			}
			preservedFile := filepath.Join(root, "wd", "data", "keep.txt")
			if err := os.WriteFile(preservedFile, []byte("existing-data"), 0o644); err != nil {
				t.Fatal(err)
			}
			existingSubFile := filepath.Join(root, "wd", "data", "existing-dir", "inside.txt")
			if err := os.WriteFile(existingSubFile, []byte("nested-existing"), 0o644); err != nil {
				t.Fatal(err)
			}

			fakeBin := filepath.Join(root, "fakebin")
			if tc.breakGrep {
				if err := os.MkdirAll(fakeBin, 0o755); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(filepath.Join(fakeBin, "grep"), []byte("#!/bin/sh\nexit 2\n"), 0o755); err != nil {
					t.Fatal(err)
				}
			}

			f := newMappingFakeRemote()
			f.intercept = func(cmd string) (remote.CommandResult, error, bool) {
				if !strings.Contains(cmd, "STACKPIER_APPLY_TARGET") {
					return remote.CommandResult{}, nil, false
				}
				var stage string
				for p, data := range f.uploads {
					stage = path.Dir(p)
					name := path.Base(p)
					if tc.removeKeepList && strings.HasPrefix(name, "keep-files-") {
						continue
					}
					if err := os.WriteFile(filepath.Join(root, "stage", name), data, 0o600); err != nil {
						t.Fatal(err)
					}
				}
				if stage == "" {
					t.Fatal("missing staged metadata")
				}
				mapped := strings.NewReplacer(stage, sandbox+"/stage", req.WorkloadDir, sandbox+"/wd").Replace(cmd)
				prefix := ""
				if tc.breakGrep {
					prefix = "PATH=" + driver.ShellQuote(sandbox+"/fakebin") + ":\"$PATH\"\n"
				}
				run := exec.Command(sh, "-c", prefix+mapped)
				run.Dir = root
				var out, diag bytes.Buffer
				run.Stdout = &out
				run.Stderr = &diag
				runErr := run.Run()
				code := 0
				if runErr != nil {
					if run.ProcessState == nil {
						t.Fatal(runErr)
					}
					code = run.ProcessState.ExitCode()
				}
				return remote.CommandResult{Stdout: out.String(), Stderr: diag.String(), ExitCode: code}, nil, true
			}

			res, err := driver.NewSystemdDriver(f, f).SyncDataMappings(context.Background(), req)
			if err == nil || res.Stage != "sync" || res.Results[req.Mappings[0].RemoteAbsPath] != "unknown" {
				t.Fatalf("expected sync failure with unknown target result, got res=%+v err=%v", res, err)
			}
			if _, statErr := os.Stat(preservedFile); statErr != nil {
				t.Fatalf("keep.txt must not be deleted on manifest/grep read error: %v", statErr)
			}
			if _, statErr := os.Stat(existingSubFile); statErr != nil {
				t.Fatalf("existing-dir/inside.txt must not be deleted on manifest/grep read error: %v", statErr)
			}
		})
	}
}

func TestSyncDataMappings_RestrictiveUmaskMultilevelFileForRunUser(t *testing.T) {
	sh, err := exec.LookPath("sh")
	if err != nil {
		t.Skip("requires POSIX shell and GNU utilities")
	}
	const wd = "/opt/stackpier/workloads/demo"
	srcRoot := t.TempDir()
	if err := os.WriteFile(filepath.Join(srcRoot, "app.conf"), []byte("k=v\n"), 0o640); err != nil {
		t.Fatal(err)
	}

	root := t.TempDir()
	pwd := exec.Command(sh, "-c", "pwd -P")
	pwd.Dir = root
	b, err := pwd.Output()
	if err != nil {
		t.Fatal(err)
	}
	sandbox := strings.TrimSpace(string(b))
	if err := os.MkdirAll(filepath.Join(root, "stage"), 0o755); err != nil {
		t.Fatal(err)
	}

	chmodLog := filepath.Join(root, "chmod.log")
	f := newMappingFakeRemote()
	f.intercept = func(cmd string) (remote.CommandResult, error, bool) {
		if !strings.Contains(cmd, "STACKPIER_APPLY_TARGET") {
			return remote.CommandResult{}, nil, false
		}
		var stage string
		for p, data := range f.uploads {
			stage = path.Dir(p)
			if err := os.WriteFile(filepath.Join(root, "stage", path.Base(p)), data, 0o600); err != nil {
				t.Fatal(err)
			}
		}
		if stage == "" {
			t.Fatal("missing staged files")
		}
		mapped := strings.NewReplacer(stage, sandbox+"/stage", wd, sandbox+"/wd").Replace(cmd)
		// Run under restrictive umask 077, stub id/chown for unprivileged test runner,
		// and record every chmod/mkdir mode applied to newly created intermediate dirs.
		prefix := `umask 077
id() { case "$1" in -g) echo 1000;; *) command id "$@";; esac; }
chown() { return 0; }
chmod() { printf '%s\n' "$*" >> ` + driver.ShellQuote(sandbox+"/chmod.log") + `; command chmod "$@"; }
sh() { shift; eval "$1"; }
`
		run := exec.Command(sh, "-c", prefix+mapped)
		run.Dir = root
		var out, diag bytes.Buffer
		run.Stdout = &out
		run.Stderr = &diag
		runErr := run.Run()
		code := 0
		if runErr != nil {
			if run.ProcessState == nil {
				t.Fatal(runErr)
			}
			code = run.ProcessState.ExitCode()
		}
		return remote.CommandResult{Stdout: out.String(), Stderr: diag.String(), ExitCode: code}, nil, true
	}

	res, err := driver.NewSystemdDriver(f, f).SyncDataMappings(context.Background(), driver.SyncDataMappingsRequest{
		Target:      remote.Target{Host: "10.0.0.1", Username: "root"},
		ManagedRoot: "/opt/stackpier",
		Slug:        "demo",
		WorkloadDir: wd,
		TaskID:      "task-umask",
		RunUser:     "appuser",
		SourceRoot:  srcRoot,
		Mappings: []driver.DataMappingItem{
			{
				Kind:          "file",
				RawMapping:    "app.conf:config/nested/deep/app.conf",
				LocalSource:   "app.conf",
				RemoteRelPath: "config/nested/deep/app.conf",
				RemoteAbsPath: wd + "/config/nested/deep/app.conf",
			},
		},
	})
	if err != nil {
		t.Fatalf("SyncDataMappings failed under umask 077: res=%+v err=%v", res, err)
	}
	gotContent, err := os.ReadFile(filepath.Join(root, "wd", "config", "nested", "deep", "app.conf"))
	if err != nil || string(gotContent) != "k=v\n" {
		t.Fatalf("installed file content = %q, err = %v", string(gotContent), err)
	}

	// Verify every newly created intermediate directory received traversable 0755 permissions
	// (not left as 0700 under umask 077).
	logBytes, err := os.ReadFile(chmodLog)
	if err != nil {
		t.Fatalf("read chmod log: %v", err)
	}
	logText := string(logBytes)
	for _, relDir := range []string{"wd", "wd/config", "wd/config/nested", "wd/config/nested/deep"} {
		wantDir := sandbox + "/" + relDir
		if !strings.Contains(logText, "0755 -- "+wantDir) {
			t.Errorf("newly created intermediate directory %q was not set to traversable 0755 under umask 077; chmod log:\n%s", wantDir, logText)
		}
		if runtime.GOOS != "windows" {
			info, statErr := os.Stat(filepath.Join(root, filepath.FromSlash(relDir)))
			if statErr != nil {
				t.Fatalf("stat %s: %v", relDir, statErr)
			}
			if perm := info.Mode().Perm(); perm&0o111 != 0o111 {
				t.Errorf("%s mode = %04o, want traversable bits set under umask 077", relDir, perm)
			}
		}
	}
}

type localSFTPFS struct{ root string }

func sftpMemHandler(root string) localSFTPFS { return localSFTPFS{root: root} }

func (fs localSFTPFS) resolve(p string) string {
	clean := strings.TrimPrefix(filepath.Clean(filepath.FromSlash(p)), string(filepath.Separator))
	return filepath.Join(fs.root, clean)
}

func (fs localSFTPFS) Fileread(r *sftp.Request) (io.ReaderAt, error) {
	return os.Open(fs.resolve(r.Filepath))
}

func (fs localSFTPFS) Filewrite(r *sftp.Request) (io.WriterAt, error) {
	dst := fs.resolve(r.Filepath)
	if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
		return nil, err
	}
	return os.OpenFile(dst, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
}

func (fs localSFTPFS) Filecmd(r *sftp.Request) error {
	dst := fs.resolve(r.Filepath)
	switch r.Method {
	case "Mkdir":
		return os.MkdirAll(dst, 0o755)
	case "Remove":
		return os.Remove(dst)
	case "Rmdir":
		return os.Remove(dst)
	case "Rename":
		return os.Rename(dst, fs.resolve(r.Target))
	case "Setstat":
		return nil
	default:
		return nil
	}
}

func (fs localSFTPFS) Filelist(r *sftp.Request) (sftp.ListerAt, error) {
	info, err := os.Stat(fs.resolve(r.Filepath))
	if err != nil {
		return nil, err
	}
	return sftpListerAt([]os.FileInfo{info}), nil
}

type sftpListerAt []os.FileInfo

func (l sftpListerAt) ListAt(f []os.FileInfo, offset int64) (int, error) {
	if offset >= int64(len(l)) {
		return 0, io.EOF
	}
	n := copy(f, l[offset:])
	if n < len(f) {
		return n, io.EOF
	}
	return n, nil
}
