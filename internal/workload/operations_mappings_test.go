package workload_test

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/kongshan4219/stackpier/internal/apperr"
	"github.com/kongshan4219/stackpier/internal/clock"
	"github.com/kongshan4219/stackpier/internal/config"
	"github.com/kongshan4219/stackpier/internal/remote"
	"github.com/kongshan4219/stackpier/internal/server"
	"github.com/kongshan4219/stackpier/internal/task"
	"github.com/kongshan4219/stackpier/internal/workload"
	"github.com/kongshan4219/stackpier/internal/workload/driver"
)

type mappingOpsRemote struct {
	*m4FakeRemote

	mapMu              sync.Mutex
	dirResiduals       []string
	failApplySubstr    string
	failApplyExitCode  int
	failApplyStderr    string
	failApplyTransport bool
	diffDeletePaths    []string

	syncProbeCount  int
	stage1Count     int
	applyCommands   []string
	diffEnumCmds    []string
	diffDeleteCmds  []string
	beforeCheckHook func(cmd string)
}

func newMappingOpsRemote() *mappingOpsRemote {
	return &mappingOpsRemote{
		m4FakeRemote: newM4FakeRemote(),
	}
}

func (r *mappingOpsRemote) Exec(ctx context.Context, target remote.Target, cmd string) (remote.CommandResult, error) {
	if strings.Contains(cmd, "STACKPIER_CHECK_DIR_EMPTY") {
		r.mapMu.Lock()
		hook := r.beforeCheckHook
		residuals := append([]string(nil), r.dirResiduals...)
		r.mapMu.Unlock()
		if hook != nil {
			hook(cmd)
		}
		if len(residuals) > 0 {
			var b strings.Builder
			for _, p := range residuals {
				fmt.Fprintf(&b, "STACKPIER_DIR_RESIDUAL|%s\n", p)
			}
			return remote.CommandResult{Stdout: b.String()}, nil
		}
		return remote.CommandResult{Stdout: "STACKPIER_DIR_EMPTY\n"}, nil
	}

	if strings.Contains(cmd, "STACKPIER_SYNC_PROBE") {
		r.mapMu.Lock()
		r.syncProbeCount++
		r.mapMu.Unlock()
		return remote.CommandResult{Stdout: "UID=0\nCAP_SUDO=true\n"}, nil
	}

	if strings.Contains(cmd, "STACKPIER_STAGE1_CHECK") {
		r.mapMu.Lock()
		r.stage1Count++
		r.mapMu.Unlock()
		return remote.CommandResult{Stdout: "STACKPIER_STAGE1_OK\n"}, nil
	}

	if strings.Contains(cmd, "STACKPIER_APPLY_TARGET") {
		r.mapMu.Lock()
		r.applyCommands = append(r.applyCommands, cmd)
		failSub := r.failApplySubstr
		failCode := r.failApplyExitCode
		failStderr := r.failApplyStderr
		failTransport := r.failApplyTransport
		r.mapMu.Unlock()
		if failSub != "" && strings.Contains(cmd, failSub) {
			if failTransport {
				return remote.CommandResult{}, &remote.ConnectError{Message: "ssh connection dropped during apply"}
			}
			if failCode == 0 {
				failCode = 1
			}
			if failStderr == "" {
				failStderr = "simulated apply target failure"
			}
			return remote.CommandResult{ExitCode: failCode, Stderr: failStderr}, nil
		}
		return remote.CommandResult{Stdout: "STACKPIER_TARGET_OK\n"}, nil
	}

	if strings.Contains(cmd, "STACKPIER_ENUMERATE_DIFF_DELETE") {
		r.mapMu.Lock()
		r.diffEnumCmds = append(r.diffEnumCmds, cmd)
		paths := append([]string(nil), r.diffDeletePaths...)
		r.mapMu.Unlock()
		var b strings.Builder
		for _, p := range paths {
			b.WriteString(p)
			b.WriteByte(0)
		}
		b.WriteString("STACKPIER_DIFF_OK")
		b.WriteByte(0)
		return remote.CommandResult{Stdout: b.String()}, nil
	}

	if strings.Contains(cmd, "STACKPIER_CHECK_PATHS_MOUNTS") {
		return remote.CommandResult{Stdout: "STACKPIER_MOUNTS_OK\n"}, nil
	}

	if strings.Contains(cmd, "STACKPIER_DIFF_DELETE") {
		r.mapMu.Lock()
		r.diffDeleteCmds = append(r.diffDeleteCmds, cmd)
		r.mapMu.Unlock()
		return remote.CommandResult{Stdout: "STACKPIER_DIFF_DELETED\n"}, nil
	}

	return r.m4FakeRemote.Exec(ctx, target, cmd)
}

func (r *mappingOpsRemote) Upload(ctx context.Context, target remote.Target, remotePath string, content io.Reader) error {
	return r.m4FakeRemote.Upload(ctx, target, remotePath, content)
}

type mappingOpsHarness struct {
	db         *sql.DB
	dataDir    string
	sourceRoot string
	servers    *server.Repository
	svc        *workload.Service
	tasks      *task.Service
	ops        *workload.Operations
	remote     *mappingOpsRemote
}

func newMappingOpsHarness(t *testing.T, startWorker bool) *mappingOpsHarness {
	t.Helper()
	db := openTestDB(t)
	dataDir := t.TempDir()
	sourceRoot := t.TempDir()
	servers := server.NewRepository(db)
	svc := workload.NewService(db, nil)
	tasks := task.NewService(db, nil, task.WithMaxConcurrency(2))
	svc.SetActiveTaskCheck(tasks.ActiveTaskIDTx)
	fake := newMappingOpsRemote()
	cfg := config.Config{
		DataDir:            dataDir,
		MasterKey:          m4MasterKey,
		ProbeTimeoutSec:    5,
		TaskMaxConcurrency: 2,
	}
	ops := workload.NewOperations(
		svc,
		tasks,
		servers,
		driver.NewSystemdDriver(fake, nil),
		driver.NewDockerComposeDriver(fake, nil),
		cfg,
	)
	ops.SetSourceRoot(sourceRoot)
	if err := ops.InitializeHistory(context.Background()); err != nil {
		t.Fatalf("InitializeHistory failed: %v", err)
	}
	tasks.SetRunner(ops)
	if startWorker {
		if err := tasks.Start(context.Background()); err != nil {
			t.Fatalf("tasks.Start failed: %v", err)
		}
		t.Cleanup(func() {
			_ = tasks.Stop(context.Background())
		})
	}
	return &mappingOpsHarness{
		db:         db,
		dataDir:    dataDir,
		sourceRoot: sourceRoot,
		servers:    servers,
		svc:        svc,
		tasks:      tasks,
		ops:        ops,
		remote:     fake,
	}
}

func writeMappingSource(t *testing.T, root, rel, content string) {
	t.Helper()
	full := filepath.Join(root, filepath.FromSlash(rel))
	if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
		t.Fatalf("mkdir %s: %v", full, err)
	}
	if err := os.WriteFile(full, []byte(content), 0o640); err != nil {
		t.Fatalf("write %s: %v", full, err)
	}
}

func queryTargetSyncState(t *testing.T, db *sql.DB, serverID, targetPath string) (syncState string, lastSyncedAt sql.NullString) {
	t.Helper()
	if err := db.QueryRow(`SELECT sync_state, last_synced_at FROM workload_mapping_targets WHERE server_id = ? AND target_path = ?`, serverID, targetPath).Scan(&syncState, &lastSyncedAt); err != nil {
		t.Fatalf("query workload_mapping_targets (%s): %v", targetPath, err)
	}
	return syncState, lastSyncedAt
}

func queryWorkloadRemoteTouched(t *testing.T, db *sql.DB, workloadID string) bool {
	t.Helper()
	var touched bool
	if err := db.QueryRow(`SELECT remote_touched != 0 FROM workloads WHERE id = ?`, workloadID).Scan(&touched); err != nil {
		t.Fatalf("query remote_touched: %v", err)
	}
	return touched
}

func TestOperationsM5_RepeatDeploySameRevisionAndNonDeploySkipSync(t *testing.T) {
	t.Parallel()
	h := newMappingOpsHarness(t, true)
	ctx := context.Background()
	seedM4Server(t, h.db, "srv-1", server.StatusOnline)

	const secretV1 = "TOP_SECRET_CONFIG_CONTENT_V1_DO_NOT_LEAK"
	const secretV2 = "TOP_SECRET_CONFIG_CONTENT_V2_DO_NOT_LEAK"
	writeMappingSource(t, h.sourceRoot, "cfg/app.toml", secretV1)

	w, err := h.svc.Create(ctx, workload.CreateInput{
		ServerID:     "srv-1",
		Slug:         "svc-map",
		Name:         "Mapped Service",
		Type:         workload.TypeSystemdService,
		Spec:         json.RawMessage(`{"exec_start":"/usr/bin/app"}`),
		DesiredState: strPtr(workload.DesiredStateRunning),
		DataMappings: &workload.DataMappings{
			File: []string{"cfg/app.toml:config/app.toml"},
		},
	})
	if err != nil {
		t.Fatalf("Create workload failed: %v", err)
	}

	// 1. First deploy succeeds and syncs v1 content.
	t1, err := h.ops.Enqueue(ctx, w.ID, task.ActionDeploy, nil)
	if err != nil {
		t.Fatalf("Enqueue deploy 1 failed: %v", err)
	}
	done1 := waitM4Task(t, h.tasks, t1.ID)
	if done1.Status != task.StatusSucceeded {
		t.Fatalf("deploy 1 status=%q err=%s (%s)", done1.Status, done1.ErrorCode, done1.ErrorMessage)
	}
	if done1.SyncFailureStage != "" {
		t.Fatalf("succeeded task SyncFailureStage = %q, want empty", done1.SyncFailureStage)
	}
	if len(done1.MappingResults) != 1 || done1.MappingResults[0].Result != task.MappingResultConfirmed {
		t.Fatalf("deploy 1 MappingResults = %+v, want 1 confirmed", done1.MappingResults)
	}
	if strings.Contains(done1.Output, secretV1) || strings.Contains(done1.ErrorMessage, secretV1) {
		t.Fatalf("deploy 1 leaked file content in task output/error")
	}
	st, syncedAt := queryTargetSyncState(t, h.db, "srv-1", "/opt/stackpier/workloads/svc-map/config/app.toml")
	if st != workload.MappingSyncStateSynced || !syncedAt.Valid || syncedAt.String == "" {
		t.Fatalf("target state=(%q, %v), want synced with timestamp", st, syncedAt)
	}
	uploadedV1, ok := h.remote.uploadedFileBySuffix("srv-1", "/f0")
	if !ok || uploadedV1 != secretV1 {
		t.Fatalf("uploaded v1 = (%q, %v), want %q", uploadedV1, ok, secretV1)
	}

	// 2. Non-deploy actions (stop/start/restart) MUST NOT trigger mapping sync.
	h.remote.clearUploads()
	probesBefore := h.remote.syncProbeCount
	for _, action := range []string{task.ActionStop, task.ActionStart, task.ActionRestart} {
		tsk, err := h.ops.Enqueue(ctx, w.ID, action, nil)
		if err != nil {
			t.Fatalf("Enqueue %s failed: %v", action, err)
		}
		done := waitM4Task(t, h.tasks, tsk.ID)
		if done.Status != task.StatusSucceeded {
			t.Fatalf("%s status=%q err=%s (%s)", action, done.Status, done.ErrorCode, done.ErrorMessage)
		}
		if len(done.MappingResults) != 0 || done.SyncFailureStage != "" {
			t.Fatalf("%s unexpectedly reported mapping fields: stage=%q results=%+v", action, done.SyncFailureStage, done.MappingResults)
		}
	}
	if h.remote.syncProbeCount != probesBefore {
		t.Fatalf("non-deploy actions invoked mapping sync: probeCount=%d, want %d", h.remote.syncProbeCount, probesBefore)
	}

	// 3. Modify backend local source without changing config_revision; repeat deploy re-syncs v2.
	writeMappingSource(t, h.sourceRoot, "cfg/app.toml", secretV2)
	t2, err := h.ops.Enqueue(ctx, w.ID, task.ActionDeploy, nil)
	if err != nil {
		t.Fatalf("Enqueue deploy 2 failed: %v", err)
	}
	done2 := waitM4Task(t, h.tasks, t2.ID)
	if done2.Status != task.StatusSucceeded {
		t.Fatalf("deploy 2 status=%q err=%s (%s)", done2.Status, done2.ErrorCode, done2.ErrorMessage)
	}
	uploadedV2, ok := h.remote.uploadedFileBySuffix("srv-1", "/f0")
	if !ok || uploadedV2 != secretV2 {
		t.Fatalf("uploaded v2 = (%q, %v), want %q", uploadedV2, ok, secretV2)
	}
	if strings.Contains(done2.Output, secretV2) {
		t.Fatalf("deploy 2 leaked file content in task output")
	}
	gotW, err := h.svc.Get(ctx, w.ID)
	if err != nil {
		t.Fatalf("Get workload failed: %v", err)
	}
	if gotW.ConfigRevision != 1 || gotW.DeployedRevision != 1 {
		t.Fatalf("revisions=(%d,%d), want (1,1)", gotW.ConfigRevision, gotW.DeployedRevision)
	}
}

func TestOperationsM5_NoMappingsSkipsSyncAndOmitsTaskFields(t *testing.T) {
	t.Parallel()
	h := newMappingOpsHarness(t, true)
	ctx := context.Background()
	seedM4Server(t, h.db, "srv-1", server.StatusOnline)

	w, err := h.svc.Create(ctx, workload.CreateInput{
		ServerID:     "srv-1",
		Slug:         "plain-svc",
		Name:         "Plain Service",
		Type:         workload.TypeSystemdService,
		Spec:         json.RawMessage(`{"exec_start":"/usr/bin/plain"}`),
		DesiredState: strPtr(workload.DesiredStateRunning),
	})
	if err != nil {
		t.Fatalf("Create failed: %v", err)
	}
	tsk, err := h.ops.Enqueue(ctx, w.ID, task.ActionDeploy, nil)
	if err != nil {
		t.Fatalf("Enqueue failed: %v", err)
	}
	done := waitM4Task(t, h.tasks, tsk.ID)
	if done.Status != task.StatusSucceeded {
		t.Fatalf("deploy failed: %s %s", done.ErrorCode, done.ErrorMessage)
	}
	if h.remote.syncProbeCount != 0 || h.remote.stage1Count != 0 || len(h.remote.applyCommands) != 0 {
		t.Fatalf("plain workload invoked mapping sync unexpectedly")
	}
	raw, err := json.Marshal(done)
	if err != nil {
		t.Fatalf("marshal task: %v", err)
	}
	if strings.Contains(string(raw), "sync_failure_stage") || strings.Contains(string(raw), "mapping_results") {
		t.Fatalf("plain task JSON should omit mapping fields: %s", string(raw))
	}
}

func TestOperationsM5_SnapshotIsolationWhenPatchedAfterEnqueue(t *testing.T) {
	t.Parallel()
	h := newMappingOpsHarness(t, true)
	ctx := context.Background()
	seedM4Server(t, h.db, "srv-1", server.StatusOnline)

	writeMappingSource(t, h.sourceRoot, "a.conf", "content-a")
	writeMappingSource(t, h.sourceRoot, "b.conf", "content-b")

	w, err := h.svc.Create(ctx, workload.CreateInput{
		ServerID:     "srv-1",
		Slug:         "snap-svc",
		Name:         "Snapshot Service",
		Type:         workload.TypeSystemdService,
		Spec:         json.RawMessage(`{"exec_start":"/usr/bin/app"}`),
		DesiredState: strPtr(workload.DesiredStateRunning),
		DataMappings: &workload.DataMappings{
			File: []string{"a.conf:config/a.conf"},
		},
	})
	if err != nil {
		t.Fatalf("Create failed: %v", err)
	}

	entered := make(chan struct{})
	release := make(chan struct{})
	var once sync.Once
	h.remote.mapMu.Lock()
	h.remote.beforeCheckHook = func(string) {
		once.Do(func() {
			close(entered)
			<-release
		})
	}
	h.remote.mapMu.Unlock()

	tsk, err := h.ops.Enqueue(ctx, w.ID, task.ActionDeploy, nil)
	if err != nil {
		t.Fatalf("Enqueue failed: %v", err)
	}
	<-entered

	// Edit data_mappings while task is already running: switch from a.conf to b.conf.
	_, err = h.svc.Patch(ctx, w.ID, workload.PatchInput{
		DataMappings: &workload.DataMappings{
			File: []string{"b.conf:config/b.conf"},
		},
	})
	if err != nil {
		t.Fatalf("Patch while running failed: %v", err)
	}
	close(release)

	done := waitM4Task(t, h.tasks, tsk.ID)
	if done.Status != task.StatusSucceeded {
		t.Fatalf("deploy failed: %s %s", done.ErrorCode, done.ErrorMessage)
	}
	if len(done.MappingResults) != 1 || done.MappingResults[0].TargetPath != "/opt/stackpier/workloads/snap-svc/config/a.conf" || done.MappingResults[0].Result != task.MappingResultConfirmed {
		t.Fatalf("expected snapshot target config/a.conf confirmed, got %+v", done.MappingResults)
	}

	// Target a.conf must be synced, while its ref remains active=0 (superseded by PATCH).
	stA, _ := queryTargetSyncState(t, h.db, "srv-1", "/opt/stackpier/workloads/snap-svc/config/a.conf")
	if stA != workload.MappingSyncStateSynced {
		t.Fatalf("a.conf sync_state = %q, want synced", stA)
	}
	var activeA int
	if err := h.db.QueryRow(`
		SELECT r.active FROM workload_mapping_refs r
		JOIN workload_mapping_targets t ON t.id = r.target_id
		WHERE t.target_path = '/opt/stackpier/workloads/snap-svc/config/a.conf' AND r.workload_id = ?`, w.ID).Scan(&activeA); err != nil {
		t.Fatalf("query activeA: %v", err)
	}
	if activeA != 0 {
		t.Fatalf("a.conf ref active = %d, want 0", activeA)
	}

	// Target b.conf was never touched by the old snapshot deploy.
	stB, _ := queryTargetSyncState(t, h.db, "srv-1", "/opt/stackpier/workloads/snap-svc/config/b.conf")
	if stB != workload.MappingSyncStateConfiguredOnly {
		t.Fatalf("b.conf sync_state = %q, want configured_only", stB)
	}
	gotW, err := h.svc.Get(ctx, w.ID)
	if err != nil {
		t.Fatalf("Get workload: %v", err)
	}
	if gotW.ConfigRevision != 2 || gotW.DeployedRevision != 1 || !gotW.HasPendingChanges {
		t.Fatalf("expected config=2 deployed=1 pending=true, got %+v", gotW)
	}
}

func TestOperationsM5_Stage1PrepareFailureLeavesRemoteUntouched(t *testing.T) {
	t.Parallel()
	t.Run("missing local source", func(t *testing.T) {
		t.Parallel()
		h := newMappingOpsHarness(t, true)
		ctx := context.Background()
		seedM4Server(t, h.db, "srv-1", server.StatusOnline)

		w, err := h.svc.Create(ctx, workload.CreateInput{
			ServerID:     "srv-1",
			Slug:         "prep-fail",
			Name:         "Prep Fail",
			Type:         workload.TypeSystemdService,
			Spec:         json.RawMessage(`{"exec_start":"/usr/bin/app"}`),
			DesiredState: strPtr(workload.DesiredStateRunning),
			DataMappings: &workload.DataMappings{
				File: []string{"does-not-exist.conf:config/app.conf"},
			},
		})
		if err != nil {
			t.Fatalf("Create failed: %v", err)
		}

		tsk, err := h.ops.Enqueue(ctx, w.ID, task.ActionDeploy, nil)
		if err != nil {
			t.Fatalf("Enqueue failed: %v", err)
		}
		done := waitM4Task(t, h.tasks, tsk.ID)
		if done.Status != task.StatusFailed {
			t.Fatalf("status=%q, want failed", done.Status)
		}
		if done.SyncFailureStage != task.SyncFailureStagePrepare {
			t.Fatalf("SyncFailureStage=%q, want prepare", done.SyncFailureStage)
		}
		if len(done.MappingResults) != 1 || done.MappingResults[0].Result != task.MappingResultNotStarted {
			t.Fatalf("MappingResults=%+v, want 1 not_started", done.MappingResults)
		}
		if queryWorkloadRemoteTouched(t, h.db, w.ID) {
			t.Fatalf("remote_touched must stay false after Stage 1 failure")
		}
		st, _ := queryTargetSyncState(t, h.db, "srv-1", "/opt/stackpier/workloads/prep-fail/config/app.conf")
		if st != workload.MappingSyncStateConfiguredOnly {
			t.Fatalf("sync_state=%q, want configured_only", st)
		}
		// Draft with remote_touched=0 can still be deleted directly without force_local=true.
		if err := h.svc.Delete(ctx, w.ID, false); err != nil {
			t.Fatalf("Delete untouched draft after Stage 1 failure failed: %v", err)
		}
	})

	t.Run("first deploy remote directory residuals rejected", func(t *testing.T) {
		t.Parallel()
		h := newMappingOpsHarness(t, true)
		ctx := context.Background()
		seedM4Server(t, h.db, "srv-1", server.StatusOnline)
		writeMappingSource(t, h.sourceRoot, "ok.conf", "ok")
		h.remote.dirResiduals = []string{"/opt/stackpier/workloads/res-fail/leftover.dat"}

		w, err := h.svc.Create(ctx, workload.CreateInput{
			ServerID:     "srv-1",
			Slug:         "res-fail",
			Name:         "Residual Fail",
			Type:         workload.TypeSystemdService,
			Spec:         json.RawMessage(`{"exec_start":"/usr/bin/app"}`),
			DesiredState: strPtr(workload.DesiredStateRunning),
			DataMappings: &workload.DataMappings{
				File: []string{"ok.conf:config/ok.conf"},
			},
		})
		if err != nil {
			t.Fatalf("Create failed: %v", err)
		}

		tsk, err := h.ops.Enqueue(ctx, w.ID, task.ActionDeploy, nil)
		if err != nil {
			t.Fatalf("Enqueue failed: %v", err)
		}
		done := waitM4Task(t, h.tasks, tsk.ID)
		if done.Status != task.StatusFailed || done.ErrorCode != apperr.CodeConflict {
			t.Fatalf("status=%q code=%q msg=%q, want failed CONFLICT", done.Status, done.ErrorCode, done.ErrorMessage)
		}
		if done.SyncFailureStage != task.SyncFailureStagePrepare {
			t.Fatalf("SyncFailureStage=%q, want prepare", done.SyncFailureStage)
		}
		if len(done.MappingResults) != 1 || done.MappingResults[0].Result != task.MappingResultNotStarted {
			t.Fatalf("MappingResults=%+v, want 1 not_started", done.MappingResults)
		}
		if queryWorkloadRemoteTouched(t, h.db, w.ID) {
			t.Fatalf("remote_touched must stay false when dir-empty check rejects")
		}
	})
}

func TestOperationsM5_Stage2SyncFailurePerTargetStatesAndRemoteTouched(t *testing.T) {
	t.Parallel()
	h := newMappingOpsHarness(t, true)
	ctx := context.Background()
	seedM4Server(t, h.db, "srv-1", server.StatusOnline)

	writeMappingSource(t, h.sourceRoot, "f1.conf", "one")
	writeMappingSource(t, h.sourceRoot, "f2.conf", "two")
	writeMappingSource(t, h.sourceRoot, "f3.conf", "three")
	h.remote.failApplySubstr = "/config/f2.conf"
	h.remote.failApplyTransport = true

	w, err := h.svc.Create(ctx, workload.CreateInput{
		ServerID:     "srv-1",
		Slug:         "sync-fail",
		Name:         "Sync Fail",
		Type:         workload.TypeSystemdService,
		Spec:         json.RawMessage(`{"exec_start":"/usr/bin/app"}`),
		DesiredState: strPtr(workload.DesiredStateRunning),
		DataMappings: &workload.DataMappings{
			File: []string{
				"f1.conf:config/f1.conf",
				"f2.conf:config/f2.conf",
				"f3.conf:config/f3.conf",
			},
		},
	})
	if err != nil {
		t.Fatalf("Create failed: %v", err)
	}

	tsk, err := h.ops.Enqueue(ctx, w.ID, task.ActionDeploy, nil)
	if err != nil {
		t.Fatalf("Enqueue failed: %v", err)
	}
	done := waitM4Task(t, h.tasks, tsk.ID)
	if done.Status != task.StatusFailed {
		t.Fatalf("status=%q, want failed", done.Status)
	}
	if done.SyncFailureStage != task.SyncFailureStageSync {
		t.Fatalf("SyncFailureStage=%q, want sync", done.SyncFailureStage)
	}
	if len(done.MappingResults) != 3 {
		t.Fatalf("len(MappingResults)=%d, want 3: %+v", len(done.MappingResults), done.MappingResults)
	}
	wantResults := []string{task.MappingResultConfirmed, task.MappingResultUnknown, task.MappingResultNotStarted}
	for i, want := range wantResults {
		if done.MappingResults[i].Result != want {
			t.Fatalf("MappingResults[%d] (%s) = %q, want %q", i, done.MappingResults[i].TargetPath, done.MappingResults[i].Result, want)
		}
	}

	// Verify workload_mapping_targets persistence.
	st1, syncedAt1 := queryTargetSyncState(t, h.db, "srv-1", "/opt/stackpier/workloads/sync-fail/config/f1.conf")
	st2, _ := queryTargetSyncState(t, h.db, "srv-1", "/opt/stackpier/workloads/sync-fail/config/f2.conf")
	st3, _ := queryTargetSyncState(t, h.db, "srv-1", "/opt/stackpier/workloads/sync-fail/config/f3.conf")
	if st1 != workload.MappingSyncStateSynced || !syncedAt1.Valid {
		t.Fatalf("f1 target = (%q, %v), want synced", st1, syncedAt1)
	}
	if st2 != workload.MappingSyncStateUnknown {
		t.Fatalf("f2 target = %q, want unknown", st2)
	}
	if st3 != workload.MappingSyncStateConfiguredOnly {
		t.Fatalf("f3 target = %q, want configured_only", st3)
	}
	if !queryWorkloadRemoteTouched(t, h.db, w.ID) {
		t.Fatalf("remote_touched must be true after entering Stage 2")
	}

	// Direct delete without force_local must be rejected now that remote_touched=1.
	delErr := h.svc.Delete(ctx, w.ID, false)
	var appErr *apperr.AppError
	if !errors.As(delErr, &appErr) || appErr.Status != http.StatusConflict {
		t.Fatalf("Delete(force_local=false) err = %v, want 409 CONFLICT", delErr)
	}
}

func TestOperationsM5_Stage3DeployWorkloadFailurePreservesSyncedAndLastRevision(t *testing.T) {
	t.Parallel()
	h := newMappingOpsHarness(t, true)
	ctx := context.Background()
	seedM4Server(t, h.db, "srv-1", server.StatusOnline)

	writeMappingSource(t, h.sourceRoot, "cfg.conf", "v1")
	w, err := h.svc.Create(ctx, workload.CreateInput{
		ServerID:     "srv-1",
		Slug:         "stage3-fail",
		Name:         "Stage 3 Fail",
		Type:         workload.TypeSystemdService,
		Spec:         json.RawMessage(`{"exec_start":"/usr/bin/app"}`),
		DesiredState: strPtr(workload.DesiredStateRunning),
		DataMappings: &workload.DataMappings{
			File: []string{"cfg.conf:config/cfg.conf"},
		},
	})
	if err != nil {
		t.Fatalf("Create failed: %v", err)
	}

	// First deploy succeeds -> deployed_revision = 1.
	t1, err := h.ops.Enqueue(ctx, w.ID, task.ActionDeploy, nil)
	if err != nil {
		t.Fatalf("Enqueue deploy 1: %v", err)
	}
	if done := waitM4Task(t, h.tasks, t1.ID); done.Status != task.StatusSucceeded {
		t.Fatalf("deploy 1 failed: %s %s", done.ErrorCode, done.ErrorMessage)
	}

	// Patch config -> config_revision = 2, and fail systemctl restart in Stage 3.
	if _, err := h.svc.Patch(ctx, w.ID, workload.PatchInput{
		Spec: rawJSONPtr(`{"exec_start":"/usr/bin/app --v2"}`),
	}); err != nil {
		t.Fatalf("Patch failed: %v", err)
	}
	writeMappingSource(t, h.sourceRoot, "cfg.conf", "v2")
	h.remote.mu.Lock()
	h.remote.failCmdSubstr = "systemctl restart"
	h.remote.failCmdErrText = "service failed to start"
	h.remote.mu.Unlock()

	t2, err := h.ops.Enqueue(ctx, w.ID, task.ActionDeploy, nil)
	if err != nil {
		t.Fatalf("Enqueue deploy 2: %v", err)
	}
	done2 := waitM4Task(t, h.tasks, t2.ID)
	if done2.Status != task.StatusFailed {
		t.Fatalf("deploy 2 status=%q, want failed", done2.Status)
	}
	if done2.SyncFailureStage != task.SyncFailureStageDeployWorkload {
		t.Fatalf("SyncFailureStage=%q, want deploy_workload", done2.SyncFailureStage)
	}
	if len(done2.MappingResults) != 1 || done2.MappingResults[0].Result != task.MappingResultConfirmed {
		t.Fatalf("MappingResults=%+v, want 1 confirmed", done2.MappingResults)
	}
	gotW, err := h.svc.Get(ctx, w.ID)
	if err != nil {
		t.Fatalf("Get workload: %v", err)
	}
	if gotW.DeployedRevision != 1 || gotW.ConfigRevision != 2 || !gotW.HasPendingChanges {
		t.Fatalf("expected deployed=1 config=2 pending=true, got %+v", gotW)
	}
	st, _ := queryTargetSyncState(t, h.db, "srv-1", "/opt/stackpier/workloads/stage3-fail/config/cfg.conf")
	if st != workload.MappingSyncStateSynced {
		t.Fatalf("sync_state=%q, want synced", st)
	}
}

func TestOperationsM5_ComposeFirstDeployHalfBuiltRetryAndProtectedDiffRemove(t *testing.T) {
	t.Parallel()
	h := newMappingOpsHarness(t, true)
	ctx := context.Background()
	seedM4Server(t, h.db, "srv-1", server.StatusOnline)

	writeMappingSource(t, h.sourceRoot, "app.yml", "mode: prod\n")
	w, err := h.svc.Create(ctx, workload.CreateInput{
		ServerID:     "srv-1",
		Slug:         "compose-map",
		Name:         "Compose Mapped",
		Type:         workload.TypeDockerCompose,
		Spec:         json.RawMessage(`{"compose_yaml":"services:\n  web:\n    image: nginx:alpine\n"}`),
		DesiredState: strPtr(workload.DesiredStateRunning),
		DataMappings: &workload.DataMappings{
			File: []string{"app.yml:config/app.yml"},
		},
	})
	if err != nil {
		t.Fatalf("Create failed: %v", err)
	}

	// 1. Simulate Stage 2 failure on first deploy (remote_touched=1, engine unbound).
	h.remote.failApplySubstr = "/config/app.yml"
	tFail, err := h.ops.Enqueue(ctx, w.ID, task.ActionDeploy, nil)
	if err != nil {
		t.Fatalf("Enqueue failing deploy: %v", err)
	}
	doneFail := waitM4Task(t, h.tasks, tFail.ID)
	if doneFail.Status != task.StatusFailed || doneFail.SyncFailureStage != task.SyncFailureStageSync {
		t.Fatalf("expected sync failure, got status=%q stage=%q err=%s", doneFail.Status, doneFail.SyncFailureStage, doneFail.ErrorMessage)
	}

	// 2. Retry deploy succeeds and binds the Compose Engine via BindAfterMappingSync.
	h.remote.failApplySubstr = ""
	tOk, err := h.ops.Enqueue(ctx, w.ID, task.ActionDeploy, nil)
	if err != nil {
		t.Fatalf("Enqueue retry deploy: %v", err)
	}
	doneOk := waitM4Task(t, h.tasks, tOk.ID)
	if doneOk.Status != task.StatusSucceeded {
		t.Fatalf("retry deploy failed: %s %s", doneOk.ErrorCode, doneOk.ErrorMessage)
	}
	gotW, err := h.svc.Get(ctx, w.ID)
	if err != nil {
		t.Fatalf("Get workload: %v", err)
	}
	if gotW.DeployedRevision != 1 {
		t.Fatalf("DeployedRevision = %d, want 1", gotW.DeployedRevision)
	}

	// 3. Remove executes diff delete protecting config/app.yml and preserves mapping target history with active=0.
	h.remote.diffDeletePaths = []string{
		"/opt/stackpier/workloads/compose-map/compose.yaml",
		"/opt/stackpier/workloads/compose-map/.env",
		"/opt/stackpier/workloads/compose-map/config",
		"/opt/stackpier/workloads/compose-map/config/app.yml",
		"/opt/stackpier/workloads/compose-map/config/runtime-cache.tmp",
	}
	tRm, err := h.ops.Enqueue(ctx, w.ID, task.ActionRemove, nil)
	if err != nil {
		t.Fatalf("Enqueue remove: %v", err)
	}
	doneRm := waitM4Task(t, h.tasks, tRm.ID)
	if doneRm.Status != task.StatusSucceeded {
		t.Fatalf("remove failed: %s %s", doneRm.ErrorCode, doneRm.ErrorMessage)
	}
	if len(h.remote.diffEnumCmds) == 0 || len(h.remote.diffDeleteCmds) == 0 {
		t.Fatalf("expected diff uninstall commands, got enum=%d delete=%d", len(h.remote.diffEnumCmds), len(h.remote.diffDeleteCmds))
	}
	// Ensure preserved ancestor directory was enumerated and protected target was excluded from deletion.
	if !strings.Contains(h.remote.diffEnumCmds[0], "/opt/stackpier/workloads/compose-map/config") {
		t.Fatalf("diff enum command did not enumerate preserved ancestor: %s", h.remote.diffEnumCmds[0])
	}
	delCmd := h.remote.diffDeleteCmds[0]
	for _, wantDel := range []string{"/compose.yaml", "/.env", "/config/runtime-cache.tmp"} {
		if !strings.Contains(delCmd, wantDel) {
			t.Fatalf("diff delete command missing expected path %q: %s", wantDel, delCmd)
		}
	}
	if strings.Contains(delCmd, "config/app.yml") {
		t.Fatalf("diff delete command touched protected target: %s", delCmd)
	}

	// Workload deleted, mapping target preserved as synced, ref deactivated (active=0, detached=0).
	if _, err := h.svc.Get(ctx, w.ID); err == nil {
		t.Fatalf("expected workload to be deleted after remove")
	}
	st, _ := queryTargetSyncState(t, h.db, "srv-1", "/opt/stackpier/workloads/compose-map/config/app.yml")
	if st != workload.MappingSyncStateSynced {
		t.Fatalf("preserved target sync_state=%q, want synced", st)
	}
	var active, detached int
	if err := h.db.QueryRow(`SELECT active, detached FROM workload_mapping_refs WHERE workload_id = ?`, w.ID).Scan(&active, &detached); err != nil {
		t.Fatalf("query workload_mapping_refs: %v", err)
	}
	if active != 0 || detached != 0 {
		t.Fatalf("ref (active,detached)=(%d,%d), want (0,0)", active, detached)
	}
}

func TestOperationsM5_RecoverInterruptedMappingTasks(t *testing.T) {
	t.Parallel()
	h := newMappingOpsHarness(t, false) // Do not start worker; test Recover directly.
	ctx := context.Background()
	seedM4Server(t, h.db, "srv-1", server.StatusOnline)

	now := clock.FormatRFC3339(clock.Now())

	// Seed 3 workloads corresponding to Stage 1, Stage 2, and Stage 3 crash points.
	w1, err := h.svc.Create(ctx, workload.CreateInput{
		ServerID: "srv-1", Slug: "rec-s1", Name: "Rec S1", Type: workload.TypeSystemdService,
		Spec: json.RawMessage(`{"exec_start":"/usr/bin/a"}`), DesiredState: strPtr(workload.DesiredStateRunning),
		DataMappings: &workload.DataMappings{File: []string{"a.conf:config/a.conf"}},
	})
	if err != nil {
		t.Fatalf("create w1: %v", err)
	}
	w2, err := h.svc.Create(ctx, workload.CreateInput{
		ServerID: "srv-1", Slug: "rec-s2", Name: "Rec S2", Type: workload.TypeSystemdService,
		Spec: json.RawMessage(`{"exec_start":"/usr/bin/b"}`), DesiredState: strPtr(workload.DesiredStateRunning),
		DataMappings: &workload.DataMappings{File: []string{"b1.conf:config/b1.conf", "b2.conf:config/b2.conf", "b3.conf:config/b3.conf"}},
	})
	if err != nil {
		t.Fatalf("create w2: %v", err)
	}
	w3, err := h.svc.Create(ctx, workload.CreateInput{
		ServerID: "srv-1", Slug: "rec-s3", Name: "Rec S3", Type: workload.TypeSystemdService,
		Spec: json.RawMessage(`{"exec_start":"/usr/bin/c"}`), DesiredState: strPtr(workload.DesiredStateRunning),
		DataMappings: &workload.DataMappings{File: []string{"c.conf:config/c.conf"}},
	})
	if err != nil {
		t.Fatalf("create w3: %v", err)
	}

	// Mark all three deploying with running tasks.
	for _, pair := range []struct {
		tid string
		wid string
	}{
		{"tsk-rec-s1", w1.ID},
		{"tsk-rec-s2", w2.ID},
		{"tsk-rec-s3", w3.ID},
	} {
		if _, err := h.db.Exec(`UPDATE workloads SET observed_state='deploying' WHERE id=?`, pair.wid); err != nil {
			t.Fatal(err)
		}
		if _, err := h.db.Exec(`INSERT INTO tasks(id, server_id, workload_id, action, status, payload_json, created_at) VALUES (?, 'srv-1', ?, 'deploy', 'running', '{}', ?)`, pair.tid, pair.wid, now); err != nil {
			t.Fatal(err)
		}
		if _, err := h.db.Exec(`INSERT INTO task_executions(task_id, workload_id, input_json, created_at) VALUES (?, ?, '{}', ?)`, pair.tid, pair.wid, now); err != nil {
			t.Fatal(err)
		}
	}

	// Stage 2 crash: b1 confirmed (synced), b2 in-flight unknown (pretend target row was still synced before crash), b3 not_started (configured_only).
	if _, err := h.db.Exec(`UPDATE workload_mapping_targets SET sync_state='synced', last_synced_at=? WHERE target_path IN ('/opt/stackpier/workloads/rec-s2/config/b1.conf', '/opt/stackpier/workloads/rec-s2/config/b2.conf', '/opt/stackpier/workloads/rec-s3/config/c.conf')`, now); err != nil {
		t.Fatal(err)
	}
	if _, err := h.db.Exec(`
		INSERT INTO task_mapping_results(task_id, seq, target_path, kind, raw_mapping, result, updated_at) VALUES
			('tsk-rec-s2', 0, '/opt/stackpier/workloads/rec-s2/config/b1.conf', 'file', 'b1.conf:config/b1.conf', 'confirmed', ?),
			('tsk-rec-s2', 1, '/opt/stackpier/workloads/rec-s2/config/b2.conf', 'file', 'b2.conf:config/b2.conf', 'unknown', ?),
			('tsk-rec-s2', 2, '/opt/stackpier/workloads/rec-s2/config/b3.conf', 'file', 'b3.conf:config/b3.conf', 'not_started', ?),
			('tsk-rec-s3', 0, '/opt/stackpier/workloads/rec-s3/config/c.conf', 'file', 'c.conf:config/c.conf', 'confirmed', ?)`,
		now, now, now, now,
	); err != nil {
		t.Fatal(err)
	}

	if err := h.ops.Recover(ctx); err != nil {
		t.Fatalf("Recover failed: %v", err)
	}

	// Case 1 (Stage 1 interrupted): target remains configured_only, no mapping_results rows.
	got1, err := h.tasks.Get(ctx, "tsk-rec-s1")
	if err != nil {
		t.Fatal(err)
	}
	if got1.Status != task.StatusFailed || got1.ErrorCode != apperr.CodeTaskInterrupted {
		t.Fatalf("tsk-rec-s1 = (%q, %q), want failed TASK_INTERRUPTED", got1.Status, got1.ErrorCode)
	}
	stA, _ := queryTargetSyncState(t, h.db, "srv-1", "/opt/stackpier/workloads/rec-s1/config/a.conf")
	if stA != workload.MappingSyncStateConfiguredOnly {
		t.Fatalf("Stage 1 interrupted target sync_state=%q, want configured_only", stA)
	}

	// Case 2 (Stage 2 interrupted): sync_failure_stage=sync; b1 confirmed/synced, b2 unknown/unknown, b3 not_started/configured_only.
	got2, err := h.tasks.Get(ctx, "tsk-rec-s2")
	if err != nil {
		t.Fatal(err)
	}
	if got2.Status != task.StatusFailed || got2.ErrorCode != apperr.CodeTaskInterrupted || got2.SyncFailureStage != task.SyncFailureStageSync {
		t.Fatalf("tsk-rec-s2 = (status=%q code=%q stage=%q), want failed TASK_INTERRUPTED sync", got2.Status, got2.ErrorCode, got2.SyncFailureStage)
	}
	if len(got2.MappingResults) != 3 ||
		got2.MappingResults[0].Result != task.MappingResultConfirmed ||
		got2.MappingResults[1].Result != task.MappingResultUnknown ||
		got2.MappingResults[2].Result != task.MappingResultNotStarted {
		t.Fatalf("tsk-rec-s2 MappingResults = %+v", got2.MappingResults)
	}
	stB1, _ := queryTargetSyncState(t, h.db, "srv-1", "/opt/stackpier/workloads/rec-s2/config/b1.conf")
	stB2, _ := queryTargetSyncState(t, h.db, "srv-1", "/opt/stackpier/workloads/rec-s2/config/b2.conf")
	stB3, _ := queryTargetSyncState(t, h.db, "srv-1", "/opt/stackpier/workloads/rec-s2/config/b3.conf")
	if stB1 != workload.MappingSyncStateSynced || stB2 != workload.MappingSyncStateUnknown || stB3 != workload.MappingSyncStateConfiguredOnly {
		t.Fatalf("Stage 2 recovered target states = (%q, %q, %q), want (synced, unknown, configured_only)", stB1, stB2, stB3)
	}

	// Case 3 (Stage 3 interrupted): sync_failure_stage=deploy_workload; c remains confirmed/synced.
	got3, err := h.tasks.Get(ctx, "tsk-rec-s3")
	if err != nil {
		t.Fatal(err)
	}
	if got3.Status != task.StatusFailed || got3.ErrorCode != apperr.CodeTaskInterrupted || got3.SyncFailureStage != task.SyncFailureStageDeployWorkload {
		t.Fatalf("tsk-rec-s3 = (status=%q code=%q stage=%q), want failed TASK_INTERRUPTED deploy_workload", got3.Status, got3.ErrorCode, got3.SyncFailureStage)
	}
	stC, _ := queryTargetSyncState(t, h.db, "srv-1", "/opt/stackpier/workloads/rec-s3/config/c.conf")
	if stC != workload.MappingSyncStateSynced {
		t.Fatalf("Stage 3 recovered target sync_state=%q, want synced", stC)
	}
}

func rawJSONPtr(s string) *json.RawMessage {
	raw := json.RawMessage(s)
	return &raw
}

func strPtr(s string) *string { return &s }
