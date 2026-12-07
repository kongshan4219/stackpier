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
	fake.uid = 1000
	fake.sudoAllowed = true
	sd := driver.NewSystemdDriver(fake, fake)

	var out bytes.Buffer
	enteredApply := false
	var stateEvents []string

	res, err := sd.SyncDataMappings(ctx, driver.SyncDataMappingsRequest{
		Target: remote.Target{
			ServerID: "srv-1",
			Host:     "10.0.0.1",
			Username: "ops",
			UseSudo:  true,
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
		if strings.Contains(cmd, "sudo -n") && strings.Contains(cmd, "chown") && strings.Contains(cmd, "appuser") {
			sawSudoChown = true
		}
	}
	if !sawSudoChown {
		t.Fatal("expected sudo -n chown for run_user=appuser")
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
