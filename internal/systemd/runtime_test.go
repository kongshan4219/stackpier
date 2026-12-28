package systemd

import (
	"context"
	"encoding/json"
	"io"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/kongshan4219/stackpier/internal/clock"
	"github.com/kongshan4219/stackpier/internal/config"
	"github.com/kongshan4219/stackpier/internal/remote"
	"github.com/kongshan4219/stackpier/internal/server"
	"github.com/kongshan4219/stackpier/internal/store"
	"github.com/kongshan4219/stackpier/internal/task"
	"github.com/kongshan4219/stackpier/internal/workload"
)

func TestRefreshInterval(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		var count atomic.Int32
		go runRefresh(ctx, nil, func(context.Context) { count.Add(1) })
		synctest.Wait()
		time.Sleep(59 * time.Second)
		synctest.Wait()
		if n := count.Load(); n != 0 {
			t.Fatalf("early refresh: %d", n)
		}
		time.Sleep(time.Second)
		synctest.Wait()
		if n := count.Load(); n != 1 {
			t.Fatalf("refreshes at 60 seconds: %d", n)
		}
		cancel()
		synctest.Wait()
		time.Sleep(time.Minute)
		if count.Load() != 1 {
			t.Fatal("refresh after shutdown")
		}
	})
}

type runtimeFakeRemote struct {
	mu       sync.Mutex
	commands []string
	uploads  map[string]string
}

func (f *runtimeFakeRemote) FetchHostKey(_ context.Context, _ remote.Target) (string, error) {
	return "SHA256:rt-fixture", nil
}

func (f *runtimeFakeRemote) Upload(_ context.Context, _ remote.Target, remotePath string, content io.Reader) error {
	b, err := io.ReadAll(content)
	if err != nil {
		return err
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.uploads == nil {
		f.uploads = map[string]string{}
	}
	f.uploads[remotePath] = string(b)
	return nil
}

func (f *runtimeFakeRemote) Exec(_ context.Context, _ remote.Target, cmd string) (remote.CommandResult, error) {
	f.mu.Lock()
	f.commands = append(f.commands, cmd)
	f.mu.Unlock()

	switch {
	case strings.Contains(cmd, "STACKPIER_CHECK_DIR_ABSENT"):
		return remote.CommandResult{Stdout: "STACKPIER_DIR_ABSENT\n"}, nil
	case strings.Contains(cmd, "STACKPIER_CHECK_DIR_EMPTY"):
		return remote.CommandResult{Stdout: "STACKPIER_DIR_EMPTY\n"}, nil
	case strings.Contains(cmd, "probe_client DIRECT"):
		return remote.CommandResult{Stdout: "UID=0\nCAP_SUDO=true\nDOCKER_BIN=true\nDIRECT_ENDPOINT=unix:///run/engine.sock\nDIRECT_COMPOSE=true\nDIRECT_INFO=ok\nDIRECT_ENGINE=fixture\n"}, nil
	case strings.Contains(cmd, "COMPOSE_FILE_EXISTS="):
		return remote.CommandResult{Stdout: "COMPOSE_FILE_EXISTS=false\nENV_FILE_EXISTS=false\n"}, nil
	case strings.Contains(cmd, "config --format json"):
		return remote.CommandResult{Stdout: `{"services":{"web":{"image":"example"}}}`}, nil
	case strings.Contains(cmd, "ps -a --format json"):
		return remote.CommandResult{Stdout: `[{"ID":"c1","Name":"app-1","Labels":"com.docker.compose.oneoff=False","Service":"web","State":"running","Status":"Up","ExitCode":0}]`}, nil
	case strings.Contains(cmd, "systemctl show") && strings.Contains(cmd, "stackpier-rt-timer.timer"):
		return remote.CommandResult{Stdout: "Id=stackpier-rt-timer.timer\nFragmentPath=/etc/systemd/system/stackpier-rt-timer.timer\nLoadState=loaded\nActiveState=active\nSubState=waiting\n"}, nil
	default:
		return remote.CommandResult{}, nil
	}
}

func TestRuntimeAssemblesSystemdAndComposeDrivers(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	db, err := store.OpenM5Fixture(ctx, filepath.Join(dir, "runtime.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })

	now := clock.FormatRFC3339(clock.Now())
	if _, err := db.ExecContext(ctx, `
		INSERT INTO servers (
			id, name, host, port, username, auth_type, ssh_secret, status, created_at, updated_at
		) VALUES ('srv-rt', 'rt', '127.0.0.1', 22, 'root', 'password', 'secret', 'online', ?, ?)
	`, now, now); err != nil {
		t.Fatalf("seed server: %v", err)
	}

	fake := &runtimeFakeRemote{}
	cfg := config.Config{
		DataDir:              dir,
		MasterKey:            "runtime-master-key",
		MaxArtifactSizeBytes: 1024,
		ProbeTimeoutSec:      5,
		TaskMaxConcurrency:   2,
	}
	rt := NewM5Fixture(db, cfg, server.NewRepository(db), fake, nil)
	if err := rt.StartM5Fixture(ctx); err != nil {
		t.Fatalf("Runtime.Start: %v", err)
	}
	t.Cleanup(func() { _ = rt.Tasks.Stop(context.Background()) })

	composeW, err := rt.Workloads.Create(ctx, workload.CreateInput{
		ServerID: "srv-rt",
		Slug:     "rt-compose",
		Name:     "Runtime Compose",
		Type:     workload.TypeDockerCompose,
		Spec:     json.RawMessage(`{"compose_yaml":"services:\n  web:\n    image: nginx:alpine\n"}`),
	})
	if err != nil {
		t.Fatalf("Create compose workload: %v", err)
	}
	timerW, err := rt.Workloads.Create(ctx, workload.CreateInput{
		ServerID: "srv-rt",
		Slug:     "rt-timer",
		Name:     "Runtime Timer",
		Type:     workload.TypeSystemdTimer,
		Spec:     json.RawMessage(`{"exec_start":"/bin/true","schedule_type":"on_calendar","schedule":"daily"}`),
	})
	if err != nil {
		t.Fatalf("Create timer workload: %v", err)
	}

	// Verify Sync dispatches to DockerComposeDriver and SystemdDriver (timer) via Runtime assembly.
	syncedCompose, err := rt.Operations.Sync(ctx, composeW.ID)
	if err != nil {
		t.Fatalf("Sync compose via Runtime: %v", err)
	}
	if syncedCompose.ObservedState != workload.ObservedStateStopped {
		t.Fatalf("empty draft observed_state = %q, want stopped", syncedCompose.ObservedState)
	}

	syncedTimer, err := rt.Operations.Sync(ctx, timerW.ID)
	if err != nil {
		t.Fatalf("Sync timer via Runtime: %v", err)
	}
	if syncedTimer.ObservedState != workload.ObservedStateEnabled {
		t.Fatalf("timer observed_state = %q, want enabled", syncedTimer.ObservedState)
	}

	// Verify async docker_compose deploy works end-to-end through Runtime.
	enq, err := rt.Operations.Enqueue(ctx, composeW.ID, task.ActionDeploy, nil)
	if err != nil {
		t.Fatalf("Enqueue compose deploy via Runtime: %v", err)
	}
	deadline := time.Now().Add(5 * time.Second)
	for {
		got, err := rt.Tasks.Get(ctx, enq.ID)
		if err != nil {
			t.Fatalf("Tasks.Get: %v", err)
		}
		if got.Status == task.StatusSucceeded {
			break
		}
		if got.Status == task.StatusFailed {
			t.Fatalf("compose deploy task failed: %s %s", got.ErrorCode, got.ErrorMessage)
		}
		if time.Now().After(deadline) {
			t.Fatal("timed out waiting for compose deploy via Runtime")
		}
		time.Sleep(5 * time.Millisecond)
	}
}
