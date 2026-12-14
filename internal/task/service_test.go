package task_test

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/kongshan4219/stackpier/internal/apperr"
	"github.com/kongshan4219/stackpier/internal/artifact"
	"github.com/kongshan4219/stackpier/internal/clock"
	"github.com/kongshan4219/stackpier/internal/remote"
	"github.com/kongshan4219/stackpier/internal/server"
	"github.com/kongshan4219/stackpier/internal/store"
	"github.com/kongshan4219/stackpier/internal/task"
	"github.com/kongshan4219/stackpier/internal/workload"
	"github.com/kongshan4219/stackpier/internal/workload/driver"
)

type noopRemote struct{}

func (noopRemote) Exec(context.Context, remote.Target, string) (remote.CommandResult, error) {
	return remote.CommandResult{}, nil
}

func (noopRemote) FetchHostKey(context.Context, remote.Target) (string, error) {
	return "SHA256:test", nil
}

type taskSyncBuf struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *taskSyncBuf) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *taskSyncBuf) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

type integrationEnv struct {
	db          *sql.DB
	dir         string
	logs        *taskSyncBuf
	logger      *slog.Logger
	serverSvc   *server.Service
	artifactSvc *artifact.Service
	workloadSvc *workload.Service
	taskSvc     *task.Service
}

func combinedArtifactRefCheck(wklSvc *workload.Service, tskSvc *task.Service) artifact.ReferenceCheck {
	return func(ctx context.Context, tx *sql.Tx, artifactID string) error {
		seen := make(map[string]struct{})
		if wklSvc != nil {
			ids, err := wklSvc.ReferencedWorkloadIDsTx(ctx, tx, artifactID)
			if err != nil {
				return err
			}
			for _, id := range ids {
				seen[id] = struct{}{}
			}
		}
		if tskSvc != nil {
			ids, err := tskSvc.ReferencedWorkloadIDsTx(ctx, tx, artifactID)
			if err != nil {
				return err
			}
			for _, id := range ids {
				seen[id] = struct{}{}
			}
		}
		if len(seen) == 0 {
			return nil
		}
		allIDs := make([]string, 0, len(seen))
		for id := range seen {
			allIDs = append(allIDs, id)
		}
		sort.Strings(allIDs)
		return apperr.New(
			http.StatusConflict,
			apperr.CodeArtifactInUse,
			"artifact is referenced by one or more workloads or active tasks",
			map[string]any{
				"artifact_id":  artifactID,
				"workload_ids": allIDs,
			},
		)
	}
}

func setupIntegrationEnv(t *testing.T, runner task.Runner, opts ...task.Option) *integrationEnv {
	t.Helper()

	dir := t.TempDir()
	db, err := store.OpenM5Fixture(context.Background(), filepath.Join(dir, "stackpier.db"))
	if err != nil {
		t.Fatalf("store.Open failed: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })

	logBuf := &taskSyncBuf{}
	logger := slog.New(slog.NewTextHandler(logBuf, nil))

	serverRepo := server.NewRepository(db)
	serverSvc := server.NewService(serverRepo, noopRemote{}, 30, 10, logger)

	taskOpts := append([]task.Option{
		task.WithLogger(logger),
		task.WithPollInterval(10 * time.Millisecond),
		task.WithFlushInterval(20 * time.Millisecond),
	}, opts...)
	taskSvc := task.NewService(db, runner, taskOpts...)

	workloadSvc := workload.NewService(db, logger, func(context.Context, string, driver.WorkloadRef) error { return nil })
	workloadSvc.SetActiveTaskCheck(taskSvc.ActiveTaskIDTx)

	artifactSvc := artifact.NewService(db, dir, 1024*1024, combinedArtifactRefCheck(workloadSvc, taskSvc))

	return &integrationEnv{
		db:          db,
		dir:         dir,
		logs:        logBuf,
		logger:      logger,
		serverSvc:   serverSvc,
		artifactSvc: artifactSvc,
		workloadSvc: workloadSvc,
		taskSvc:     taskSvc,
	}
}

func (e *integrationEnv) createServer(t *testing.T, name string) server.Server {
	t.Helper()
	srv, err := e.serverSvc.Create(context.Background(), server.CreateInput{
		Name:      name,
		Host:      "10.0.0.1",
		Username:  "root",
		AuthType:  remote.AuthTypePassword,
		SSHSecret: "ssh-top-secret-value",
	})
	if err != nil {
		t.Fatalf("create server failed: %v", err)
	}
	return srv
}

func (e *integrationEnv) uploadArtifact(t *testing.T, name, version, filename, content string) artifact.Artifact {
	t.Helper()
	pending, err := e.artifactSvc.Stage(strings.NewReader(content))
	if err != nil {
		t.Fatalf("stage artifact failed: %v", err)
	}
	defer pending.Discard()
	art, err := pending.Save(context.Background(), name, version, filename)
	if err != nil {
		t.Fatalf("save artifact failed: %v", err)
	}
	return art
}

func (e *integrationEnv) createBinaryWorkload(
	t *testing.T,
	serverID, slug, name, artifactID string,
	args []string,
	env map[string]string,
) workload.Workload {
	t.Helper()
	specBytes, err := json.Marshal(workload.BinarySpec{
		ArtifactID:    artifactID,
		Args:          args,
		RestartPolicy: workload.DefaultRestartPolicy,
	})
	if err != nil {
		t.Fatalf("marshal binary spec failed: %v", err)
	}
	w, err := e.workloadSvc.Create(context.Background(), workload.CreateInput{
		ServerID: serverID,
		Slug:     slug,
		Name:     name,
		Type:     workload.TypeBinary,
		Spec:     specBytes,
		Env:      env,
	})
	if err != nil {
		t.Fatalf("create workload failed: %v", err)
	}
	return w
}

func assertAppErr(t *testing.T, err error, wantStatus int, wantCode string) *apperr.AppError {
	t.Helper()
	if err == nil {
		t.Fatalf("err = nil, want %d %s", wantStatus, wantCode)
	}
	var appErr *apperr.AppError
	if !errors.As(err, &appErr) {
		t.Fatalf("err = %T (%v), want *apperr.AppError", err, err)
	}
	if appErr.Status != wantStatus || appErr.Code != wantCode {
		t.Fatalf("appErr = %d %s (%s), want %d %s", appErr.Status, appErr.Code, appErr.Message, wantStatus, wantCode)
	}
	return appErr
}

func waitForTaskTerminal(t *testing.T, svc *task.Service, taskID string) task.Task {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		got, err := svc.Get(context.Background(), taskID)
		if err != nil {
			t.Fatalf("Get(%s) failed: %v", taskID, err)
		}
		if got.Status == task.StatusSucceeded || got.Status == task.StatusFailed {
			return got
		}
		time.Sleep(5 * time.Millisecond)
	}
	got, _ := svc.Get(context.Background(), taskID)
	t.Fatalf("timed out waiting for task %s to finish; last status=%q", taskID, got.Status)
	return task.Task{}
}

func TestService_WorkloadBusyAndParallelExecution(t *testing.T) {
	t.Parallel()

	startedCh := make(chan string, 10)
	releaseMap := map[string]chan struct{}{
		"w1": make(chan struct{}),
		"w2": make(chan struct{}),
		"w3": make(chan struct{}),
	}
	var currentRunning atomic.Int32
	var maxObservedRunning atomic.Int32

	var mu sync.Mutex
	workloadTagByID := make(map[string]string)

	runner := task.RunnerFunc(func(ctx context.Context, exec *task.Execution) (task.ExecutionResult, error) {
		cur := currentRunning.Add(1)
		for {
			prev := maxObservedRunning.Load()
			if cur <= prev || maxObservedRunning.CompareAndSwap(prev, cur) {
				break
			}
		}
		defer currentRunning.Add(-1)

		mu.Lock()
		tag := workloadTagByID[exec.WorkloadID]
		mu.Unlock()

		startedCh <- tag
		select {
		case <-releaseMap[tag]:
			return task.ExecutionResult{}, nil
		case <-ctx.Done():
			return task.ExecutionResult{}, ctx.Err()
		}
	})

	env := setupIntegrationEnv(t, runner, task.WithMaxConcurrency(2))
	srv := env.createServer(t, "node-1")
	art := env.uploadArtifact(t, "svc", "v1", "svc", "binary-bytes")
	w1 := env.createBinaryWorkload(t, srv.ID, "app-1", "App 1", art.ID, nil, nil)
	w2 := env.createBinaryWorkload(t, srv.ID, "app-2", "App 2", art.ID, nil, nil)
	w3 := env.createBinaryWorkload(t, srv.ID, "app-3", "App 3", art.ID, nil, nil)

	mu.Lock()
	workloadTagByID[w1.ID] = "w1"
	workloadTagByID[w2.ID] = "w2"
	workloadTagByID[w3.ID] = "w3"
	mu.Unlock()

	ctx := context.Background()
	// Freeze worker before enqueueing to hold task in pending state deterministically.
	env.taskSvc.Pause()
	if err := env.taskSvc.Start(ctx); err != nil {
		t.Fatalf("Start failed: %v", err)
	}
	t.Cleanup(func() {
		stopCtx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		_ = env.taskSvc.Stop(stopCtx)
	})

	t1, err := env.taskSvc.Enqueue(ctx, task.EnqueueRequest{
		ServerID:   srv.ID,
		WorkloadID: w1.ID,
		Action:     task.ActionDeploy,
		Payload:    json.RawMessage(`{"workload_slug":"app-1","workload_name":"App 1"}`),
	})
	if err != nil {
		t.Fatalf("Enqueue t1 failed: %v", err)
	}
	if t1.Status != task.StatusPending {
		t.Fatalf("t1.Status = %q, want pending", t1.Status)
	}

	// While t1 is pending, second enqueue on w1 returns 409 WORKLOAD_BUSY with active_task_id.
	_, err = env.taskSvc.Enqueue(ctx, task.EnqueueRequest{
		ServerID:   srv.ID,
		WorkloadID: w1.ID,
		Action:     task.ActionRestart,
	})
	busyPending := assertAppErr(t, err, http.StatusConflict, apperr.CodeWorkloadBusy)
	detailsPending, ok := busyPending.Details.(map[string]any)
	if !ok || detailsPending["workload_id"] != w1.ID || detailsPending["active_task_id"] != t1.ID {
		t.Fatalf("pending WORKLOAD_BUSY details = %#v, want workload_id=%s active_task_id=%s", busyPending.Details, w1.ID, t1.ID)
	}

	// Workload sync Delete must also be rejected with 409 WORKLOAD_BUSY via ActiveTaskIDTx.
	err = env.workloadSvc.Delete(ctx, w1.ID, false)
	busyDel := assertAppErr(t, err, http.StatusConflict, apperr.CodeWorkloadBusy)
	detailsDel, _ := busyDel.Details.(map[string]any)
	if detailsDel["active_task_id"] != t1.ID {
		t.Fatalf("delete WORKLOAD_BUSY details = %#v, want active_task_id=%s", busyDel.Details, t1.ID)
	}

	// Resume workers so t1 transitions to running and blocks on releaseMap["w1"].
	env.taskSvc.Resume()
	select {
	case gotTag := <-startedCh:
		if gotTag != "w1" {
			t.Fatalf("first started tag = %q, want w1", gotTag)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for t1 to start running")
	}

	// Verify DB shows running + started_at set.
	runningT1, err := env.taskSvc.Get(ctx, t1.ID)
	if err != nil {
		t.Fatalf("Get(t1) failed: %v", err)
	}
	if runningT1.Status != task.StatusRunning || runningT1.StartedAt == nil || runningT1.FinishedAt != nil {
		t.Fatalf("running t1 = %+v, want status=running started_at!=nil finished_at==nil", runningT1)
	}

	// While t1 is running, second enqueue on w1 STILL returns 409 WORKLOAD_BUSY.
	_, err = env.taskSvc.Enqueue(ctx, task.EnqueueRequest{
		ServerID:   srv.ID,
		WorkloadID: w1.ID,
		Action:     task.ActionStop,
	})
	busyRunning := assertAppErr(t, err, http.StatusConflict, apperr.CodeWorkloadBusy)
	detailsRunning, _ := busyRunning.Details.(map[string]any)
	if detailsRunning["workload_id"] != w1.ID || detailsRunning["active_task_id"] != t1.ID {
		t.Fatalf("running WORKLOAD_BUSY details = %#v, want workload_id=%s active_task_id=%s", busyRunning.Details, w1.ID, t1.ID)
	}

	// Different workload w2 MUST run truly in parallel with w1 (MaxConcurrency == 2).
	t2, err := env.taskSvc.Enqueue(ctx, task.EnqueueRequest{
		ServerID:   srv.ID,
		WorkloadID: w2.ID,
		Action:     task.ActionDeploy,
	})
	if err != nil {
		t.Fatalf("Enqueue t2 failed: %v", err)
	}
	select {
	case gotTag := <-startedCh:
		if gotTag != "w2" {
			t.Fatalf("second started tag = %q, want w2", gotTag)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for w2 to execute in parallel with w1")
	}

	// Both w1 and w2 are simultaneously running! Now enqueue w3 and ensure MaxConcurrency(2) holds.
	t3, err := env.taskSvc.Enqueue(ctx, task.EnqueueRequest{
		ServerID:   srv.ID,
		WorkloadID: w3.ID,
		Action:     task.ActionDeploy,
	})
	if err != nil {
		t.Fatalf("Enqueue t3 failed: %v", err)
	}
	select {
	case unexpected := <-startedCh:
		t.Fatalf("w3 (%q) started while MaxConcurrency(2) slots were full", unexpected)
	case <-time.After(60 * time.Millisecond):
		// Expected: w3 waits until one slot frees up.
	}

	// Release w1 -> w3 should immediately take its slot.
	close(releaseMap["w1"])
	select {
	case gotTag := <-startedCh:
		if gotTag != "w3" {
			t.Fatalf("third started tag = %q, want w3", gotTag)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for w3 to start after w1 finished")
	}

	close(releaseMap["w2"])
	close(releaseMap["w3"])

	for _, id := range []string{t1.ID, t2.ID, t3.ID} {
		done := waitForTaskTerminal(t, env.taskSvc, id)
		if done.Status != task.StatusSucceeded {
			t.Fatalf("task %s status = %q, want succeeded (err=%s: %s)", id, done.Status, done.ErrorCode, done.ErrorMessage)
		}
	}
	if maxObservedRunning.Load() != 2 {
		t.Fatalf("maxObservedRunning = %d, want 2", maxObservedRunning.Load())
	}

	// Once w1 task finished, another task on w1 can be enqueued cleanly.
	t1Next, err := env.taskSvc.Enqueue(ctx, task.EnqueueRequest{
		ServerID:   srv.ID,
		WorkloadID: w1.ID,
		Action:     task.ActionRestart,
	})
	if err != nil {
		t.Fatalf("Enqueue t1Next after completion failed: %v", err)
	}
	doneNext := waitForTaskTerminal(t, env.taskSvc, t1Next.ID)
	if doneNext.Status != task.StatusSucceeded {
		t.Fatalf("t1Next status = %q, want succeeded", doneNext.Status)
	}
}

type deploySnapshot struct {
	WorkloadID     string              `json:"workload_id"`
	Slug           string              `json:"slug"`
	Name           string              `json:"name"`
	ConfigRevision int                 `json:"config_revision"`
	Spec           workload.BinarySpec `json:"spec"`
	Env            map[string]string   `json:"env"`
	ArtifactID     string              `json:"artifact_id"`
	ArtifactSHA256 string              `json:"artifact_sha256"`
	StoragePath    string              `json:"storage_path"`
}

func TestService_AT09_ConcurrentDeploySnapshotAndArtifactProtection(t *testing.T) {
	t.Parallel()

	const (
		secretV3 = "v3-db-password-super-secret"
		secretV4 = "v4-db-password-super-secret"
	)

	var (
		mu       sync.Mutex
		executed []deploySnapshot
		doneCh   = make(chan string, 4)
		env      *integrationEnv
	)

	runner := task.RunnerFunc(func(ctx context.Context, exec *task.Execution) (task.ExecutionResult, error) {
		var snap deploySnapshot
		if err := json.Unmarshal(exec.InputJSON, &snap); err != nil {
			return task.ExecutionResult{}, fmt.Errorf("decode snapshot: %w", err)
		}
		var secrets []string
		for _, v := range snap.Env {
			secrets = append(secrets, v)
		}
		if err := exec.AddSecrets(secrets...); err != nil {
			return task.ExecutionResult{}, err
		}
		_, _ = fmt.Fprintf(exec.Output, "deploying rev=%d artifact=%s env_secret=%s\n", snap.ConfigRevision, snap.ArtifactID, snap.Env["DB_PASSWORD"])

		mu.Lock()
		executed = append(executed, snap)
		mu.Unlock()

		syncedAt := clock.FormatRFC3339(clock.Now())
		return task.ExecutionResult{
			OnCompleteTx: func(ctx context.Context, tx *sql.Tx) error {
				defer func() { doneCh <- exec.Task.ID }()
				return env.workloadSvc.ApplyDeploySuccessTx(
					ctx, tx, snap.WorkloadID, snap.ConfigRevision, workload.ObservedStateRunning, syncedAt,
				)
			},
		}, nil
	})

	env = setupIntegrationEnv(t, runner, task.WithMaxConcurrency(2))
	ctx := context.Background()

	srv := env.createServer(t, "prod-1")
	artA := env.uploadArtifact(t, "api-bin", "v3", "api", "artifact-A-binary-content")
	artB := env.uploadArtifact(t, "api-bin", "v4", "api", "artifact-B-binary-content")

	// Create binary workload (rev 1) and PATCH twice to reach rev 3 referencing Artifact A.
	w := env.createBinaryWorkload(t, srv.ID, "api-svc", "API Service", artA.ID, []string{"--mode=v1"}, map[string]string{"DB_PASSWORD": "v1-secret"})
	v2Spec, _ := json.Marshal(workload.BinarySpec{ArtifactID: artA.ID, Args: []string{"--mode=v2"}, RestartPolicy: workload.DefaultRestartPolicy})
	v2Raw := json.RawMessage(v2Spec)
	if _, err := env.workloadSvc.Patch(ctx, w.ID, workload.PatchInput{Spec: &v2Raw}); err != nil {
		t.Fatalf("patch to rev 2 failed: %v", err)
	}
	v3Spec, _ := json.Marshal(workload.BinarySpec{ArtifactID: artA.ID, Args: []string{"--mode=v3", "--port=8083"}, RestartPolicy: workload.DefaultRestartPolicy})
	v3Raw := json.RawMessage(v3Spec)
	v3Env := map[string]string{"DB_PASSWORD": secretV3, "LOG_LEVEL": "debug"}
	wRev3, err := env.workloadSvc.Patch(ctx, w.ID, workload.PatchInput{Spec: &v3Raw, Env: &v3Env})
	if err != nil {
		t.Fatalf("patch to rev 3 failed: %v", err)
	}
	if wRev3.ConfigRevision != 3 || wRev3.DeployedRevision != 0 {
		t.Fatalf("wRev3 revisions = %d/%d, want 3/0", wRev3.ConfigRevision, wRev3.DeployedRevision)
	}

	enqueueDeploy := func() task.Task {
		t.Helper()
		tsk, err := env.taskSvc.Enqueue(ctx, task.EnqueueRequest{
			WorkloadID: w.ID,
			Action:     task.ActionDeploy,
			PrepareTx: func(ctx context.Context, tx *sql.Tx) (task.PreparedExecution, error) {
				cur, _, err := env.workloadSvc.GetByIDTx(ctx, tx, w.ID)
				if err != nil {
					return task.PreparedExecution{}, err
				}
				var spec workload.BinarySpec
				if err := json.Unmarshal(cur.Spec, &spec); err != nil {
					return task.PreparedExecution{}, err
				}
				var art artifact.Artifact
				if err := tx.QueryRowContext(
					ctx,
					`SELECT id, name, version, filename, sha256, size_bytes, storage_path, created_at FROM artifacts WHERE id = ?`,
					spec.ArtifactID,
				).Scan(&art.ID, &art.Name, &art.Version, &art.Filename, &art.SHA256, &art.SizeBytes, &art.StoragePath, &art.CreatedAt); err != nil {
					return task.PreparedExecution{}, err
				}
				snap := deploySnapshot{
					WorkloadID:     cur.ID,
					Slug:           cur.Slug,
					Name:           cur.Name,
					ConfigRevision: cur.ConfigRevision,
					Spec:           spec,
					Env:            cur.Env,
					ArtifactID:     art.ID,
					ArtifactSHA256: art.SHA256,
					StoragePath:    art.StoragePath,
				}
				inputBytes, err := json.Marshal(snap)
				if err != nil {
					return task.PreparedExecution{}, err
				}
				payloadBytes, err := json.Marshal(map[string]any{
					"workload_slug":   cur.Slug,
					"workload_name":   cur.Name,
					"config_revision": cur.ConfigRevision,
					"artifact_id":     art.ID,
				})
				if err != nil {
					return task.PreparedExecution{}, err
				}
				if err := env.workloadSvc.UpdateObservedStateTx(ctx, tx, cur.ID, workload.ObservedStateDeploying, nil); err != nil {
					return task.PreparedExecution{}, err
				}
				return task.PreparedExecution{
					ServerID:   cur.ServerID,
					WorkloadID: cur.ID,
					Payload:    payloadBytes,
					InputJSON:  inputBytes,
					ArtifactID: art.ID,
				}, nil
			},
		})
		if err != nil {
			t.Fatalf("enqueue deploy failed: %v", err)
		}
		return tsk
	}

	// Block worker so rev 3 deploy stays deterministically in pending state.
	env.taskSvc.Pause()
	if err := env.taskSvc.Start(ctx); err != nil {
		t.Fatalf("Start failed: %v", err)
	}
	t.Cleanup(func() {
		stopCtx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		_ = env.taskSvc.Stop(stopCtx)
	})

	deployRev3Task := enqueueDeploy()
	if deployRev3Task.Status != task.StatusPending {
		t.Fatalf("deployRev3Task.Status = %q, want pending", deployRev3Task.Status)
	}

	// Public task payload MUST NOT contain sensitive env plaintext.
	if strings.Contains(string(deployRev3Task.Payload), secretV3) {
		t.Fatalf("task payload leaked secret env: %s", string(deployRev3Task.Payload))
	}
	var rawPayload string
	if err := env.db.QueryRowContext(ctx, `SELECT payload_json FROM tasks WHERE id = ?`, deployRev3Task.ID).Scan(&rawPayload); err != nil {
		t.Fatalf("query payload_json failed: %v", err)
	}
	if strings.Contains(rawPayload, secretV3) {
		t.Fatalf("tasks.payload_json leaked secret env: %s", rawPayload)
	}

	// While rev 3 deploy is pending, PATCH workload to rev 4 (Artifact B, v4 args and v4 env).
	v4Spec, _ := json.Marshal(workload.BinarySpec{ArtifactID: artB.ID, Args: []string{"--mode=v4", "--port=8084"}, RestartPolicy: workload.DefaultRestartPolicy})
	v4Raw := json.RawMessage(v4Spec)
	v4Env := map[string]string{"DB_PASSWORD": secretV4, "LOG_LEVEL": "info"}
	wRev4, err := env.workloadSvc.Patch(ctx, w.ID, workload.PatchInput{Spec: &v4Raw, Env: &v4Env})
	if err != nil {
		t.Fatalf("patch to rev 4 failed: %v", err)
	}
	if wRev4.ConfigRevision != 4 {
		t.Fatalf("wRev4.ConfigRevision = %d, want 4", wRev4.ConfigRevision)
	}

	// Artifact A is no longer in workload_artifact_refs, ONLY in task_executions -> MUST return 409 ARTIFACT_IN_USE!
	err = env.artifactSvc.Delete(ctx, artA.ID)
	inUseErr := assertAppErr(t, err, http.StatusConflict, apperr.CodeArtifactInUse)
	details, _ := inUseErr.Details.(map[string]any)
	if details["artifact_id"] != artA.ID {
		t.Fatalf("ARTIFACT_IN_USE details.artifact_id = %v, want %s", details["artifact_id"], artA.ID)
	}
	wIDs, _ := details["workload_ids"].([]string)
	if !slices.Equal(wIDs, []string{w.ID}) {
		t.Fatalf("ARTIFACT_IN_USE details.workload_ids = %#v, want [%s]", details["workload_ids"], w.ID)
	}

	// Also verify taskSvc.ArtifactReferenceCheck() independently returns 409 ARTIFACT_IN_USE for artA.
	checkTx, err := env.db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatalf("begin check tx failed: %v", err)
	}
	directCheckErr := env.taskSvc.ArtifactReferenceCheck()(ctx, checkTx, artA.ID)
	_ = checkTx.Rollback()
	assertAppErr(t, directCheckErr, http.StatusConflict, apperr.CodeArtifactInUse)

	// Release worker -> rev 3 task executes with fixed rev 3 snapshot (Artifact A + v3 args + v3 env).
	env.taskSvc.Resume()
	doneRev3 := waitForTaskTerminal(t, env.taskSvc, deployRev3Task.ID)
	if doneRev3.Status != task.StatusSucceeded {
		t.Fatalf("deployRev3Task status = %q, want succeeded (err=%s: %s)", doneRev3.Status, doneRev3.ErrorCode, doneRev3.ErrorMessage)
	}
	if strings.Contains(doneRev3.Output, secretV3) || !strings.Contains(doneRev3.Output, task.RedactedPlaceholder) {
		t.Fatalf("deployRev3Task.Output did not redact secret properly: %q", doneRev3.Output)
	}

	mu.Lock()
	if len(executed) != 1 {
		mu.Unlock()
		t.Fatalf("executed snapshots count = %d, want 1", len(executed))
	}
	firstExec := executed[0]
	mu.Unlock()

	if firstExec.ConfigRevision != 3 ||
		firstExec.ArtifactID != artA.ID ||
		firstExec.ArtifactSHA256 != artA.SHA256 ||
		!slices.Equal(firstExec.Spec.Args, []string{"--mode=v3", "--port=8083"}) ||
		firstExec.Env["DB_PASSWORD"] != secretV3 ||
		firstExec.Env["LOG_LEVEL"] != "debug" {
		t.Fatalf("first executed snapshot = %+v, want rev 3 / artifact A / v3 args & env", firstExec)
	}

	// Check workload detail: config_revision == 4, deployed_revision == 3, has_pending_changes == true!
	gotAfterRev3, err := env.workloadSvc.Get(ctx, w.ID)
	if err != nil {
		t.Fatalf("Get workload after rev 3 deploy failed: %v", err)
	}
	if gotAfterRev3.ConfigRevision != 4 || gotAfterRev3.DeployedRevision != 3 || !gotAfterRev3.HasPendingChanges {
		t.Fatalf("workload after rev 3 deploy: config=%d deployed=%d pending=%v, want 4/3/true",
			gotAfterRev3.ConfigRevision, gotAfterRev3.DeployedRevision, gotAfterRev3.HasPendingChanges)
	}

	// Verify task_executions row was cleaned up atomically, releasing Artifact A!
	var remainingExec int
	if err := env.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM task_executions WHERE task_id = ?`, deployRev3Task.ID).Scan(&remainingExec); err != nil {
		t.Fatalf("count task_executions failed: %v", err)
	}
	if remainingExec != 0 {
		t.Fatalf("remaining task_executions = %d, want 0", remainingExec)
	}

	// Artifact A can now be deleted, while Artifact B is still protected by workload rev 4!
	if err := env.artifactSvc.Delete(ctx, artA.ID); err != nil {
		t.Fatalf("delete Artifact A after rev 3 completion failed: %v", err)
	}
	assertAppErr(t, env.artifactSvc.Delete(ctx, artB.ID), http.StatusConflict, apperr.CodeArtifactInUse)

	// Deploy again -> executes rev 4 (Artifact B) and catches deployed_revision up to 4!
	deployRev4Task := enqueueDeploy()
	doneRev4 := waitForTaskTerminal(t, env.taskSvc, deployRev4Task.ID)
	if doneRev4.Status != task.StatusSucceeded {
		t.Fatalf("deployRev4Task status = %q, want succeeded", doneRev4.Status)
	}

	mu.Lock()
	if len(executed) != 2 {
		mu.Unlock()
		t.Fatalf("executed snapshots count = %d, want 2", len(executed))
	}
	secondExec := executed[1]
	mu.Unlock()

	if secondExec.ConfigRevision != 4 ||
		secondExec.ArtifactID != artB.ID ||
		!slices.Equal(secondExec.Spec.Args, []string{"--mode=v4", "--port=8084"}) ||
		secondExec.Env["DB_PASSWORD"] != secretV4 {
		t.Fatalf("second executed snapshot = %+v, want rev 4 / artifact B / v4 args & env", secondExec)
	}

	gotAfterRev4, err := env.workloadSvc.Get(ctx, w.ID)
	if err != nil {
		t.Fatalf("Get workload after rev 4 deploy failed: %v", err)
	}
	if gotAfterRev4.ConfigRevision != 4 || gotAfterRev4.DeployedRevision != 4 || gotAfterRev4.HasPendingChanges {
		t.Fatalf("workload after rev 4 deploy: config=%d deployed=%d pending=%v, want 4/4/false",
			gotAfterRev4.ConfigRevision, gotAfterRev4.DeployedRevision, gotAfterRev4.HasPendingChanges)
	}
}

func TestService_DeployFailurePreservesDeployedRevisionAndReleasesArtifact(t *testing.T) {
	t.Parallel()

	const deploySecret = "fail-path-secret-token-xyz"
	var env *integrationEnv
	failStarted := make(chan struct{})
	failRelease := make(chan struct{})

	runner := task.RunnerFunc(func(ctx context.Context, exec *task.Execution) (task.ExecutionResult, error) {
		exec.AddSecrets(deploySecret)
		close(failStarted)
		select {
		case <-failRelease:
		case <-ctx.Done():
			return task.ExecutionResult{}, ctx.Err()
		}
		_, _ = fmt.Fprintf(exec.Output, "attempting remote install with %s\n", deploySecret)
		return task.ExecutionResult{
				OnCompleteTx: func(ctx context.Context, tx *sql.Tx) error {
					return env.workloadSvc.UpdateObservedStateTx(ctx, tx, exec.WorkloadID, workload.ObservedStateFailed, nil)
				},
			}, apperr.New(
				http.StatusUnprocessableEntity,
				apperr.CodeRemotePermissionDenied,
				"sudo failed while installing with token "+deploySecret,
				nil,
			)
	})

	env = setupIntegrationEnv(t, runner, task.WithMaxConcurrency(1))
	ctx := context.Background()

	srv := env.createServer(t, "node-fail")
	artA := env.uploadArtifact(t, "svc", "v2", "svc", "artifact-a")
	artB := env.uploadArtifact(t, "svc", "v3", "svc", "artifact-b")

	// Create rev 1 -> PATCH to rev 2 -> mark deployed_revision = 2 -> PATCH to rev 3 (Artifact B).
	w := env.createBinaryWorkload(t, srv.ID, "fail-app", "Fail App", artA.ID, []string{"--v1"}, nil)
	v2Spec, _ := json.Marshal(workload.BinarySpec{ArtifactID: artA.ID, Args: []string{"--v2"}, RestartPolicy: workload.DefaultRestartPolicy})
	v2Raw := json.RawMessage(v2Spec)
	if _, err := env.workloadSvc.Patch(ctx, w.ID, workload.PatchInput{Spec: &v2Raw}); err != nil {
		t.Fatalf("patch rev 2 failed: %v", err)
	}
	tx, err := env.db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatalf("begin tx failed: %v", err)
	}
	if err := env.workloadSvc.ApplyDeploySuccessTx(ctx, tx, w.ID, 2, workload.ObservedStateRunning, clock.FormatRFC3339(clock.Now())); err != nil {
		_ = tx.Rollback()
		t.Fatalf("seed deployed_revision=2 failed: %v", err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatalf("commit seed failed: %v", err)
	}

	v3Spec, _ := json.Marshal(workload.BinarySpec{ArtifactID: artB.ID, Args: []string{"--v3"}, RestartPolicy: workload.DefaultRestartPolicy})
	v3Raw := json.RawMessage(v3Spec)
	if _, err := env.workloadSvc.Patch(ctx, w.ID, workload.PatchInput{Spec: &v3Raw}); err != nil {
		t.Fatalf("patch rev 3 failed: %v", err)
	}

	if err := env.taskSvc.Start(ctx); err != nil {
		t.Fatalf("Start failed: %v", err)
	}
	t.Cleanup(func() {
		stopCtx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		_ = env.taskSvc.Stop(stopCtx)
	})

	tsk, err := env.taskSvc.Enqueue(ctx, task.EnqueueRequest{
		ServerID:   srv.ID,
		WorkloadID: w.ID,
		Action:     task.ActionDeploy,
		ArtifactID: artB.ID,
		Payload:    json.RawMessage(`{"config_revision":3}`),
		InputJSON:  json.RawMessage(`{"config_revision":3}`),
	})
	if err != nil {
		t.Fatalf("Enqueue deploy rev 3 failed: %v", err)
	}

	<-failStarted
	// Switch workload desired config back to Artifact A (rev 4) while deploy rev 3 is still running.
	v4Spec, _ := json.Marshal(workload.BinarySpec{ArtifactID: artA.ID, Args: []string{"--v4"}, RestartPolicy: workload.DefaultRestartPolicy})
	v4Raw := json.RawMessage(v4Spec)
	if _, err := env.workloadSvc.Patch(ctx, w.ID, workload.PatchInput{Spec: &v4Raw}); err != nil {
		t.Fatalf("patch rev 4 failed: %v", err)
	}
	// While running, Artifact B is still protected by active task_executions!
	assertAppErr(t, env.artifactSvc.Delete(ctx, artB.ID), http.StatusConflict, apperr.CodeArtifactInUse)

	// Allow runner to fail.
	close(failRelease)
	failedTask := waitForTaskTerminal(t, env.taskSvc, tsk.ID)
	if failedTask.Status != task.StatusFailed {
		t.Fatalf("task status = %q, want failed", failedTask.Status)
	}
	if failedTask.ErrorCode != apperr.CodeRemotePermissionDenied {
		t.Fatalf("error_code = %q, want %s", failedTask.ErrorCode, apperr.CodeRemotePermissionDenied)
	}
	if strings.Contains(failedTask.ErrorMessage, deploySecret) || !strings.Contains(failedTask.ErrorMessage, task.RedactedPlaceholder) {
		t.Fatalf("error_message did not redact secret: %q", failedTask.ErrorMessage)
	}
	if strings.Contains(failedTask.Output, deploySecret) || !strings.Contains(failedTask.Output, task.RedactedPlaceholder) {
		t.Fatalf("output did not redact secret: %q", failedTask.Output)
	}

	// deployed_revision MUST remain 2 (unchanged on failure), config_revision == 4, has_pending_changes == true!
	gotW, err := env.workloadSvc.Get(ctx, w.ID)
	if err != nil {
		t.Fatalf("Get workload failed: %v", err)
	}
	if gotW.DeployedRevision != 2 || gotW.ConfigRevision != 4 || !gotW.HasPendingChanges || gotW.ObservedState != workload.ObservedStateFailed {
		t.Fatalf("workload after failed deploy = %+v, want deployed=2 config=4 pending=true observed=failed", gotW)
	}

	// Active artifact B reference MUST be released on failure!
	if err := env.artifactSvc.Delete(ctx, artB.ID); err != nil {
		t.Fatalf("delete Artifact B after failed deploy failed: %v", err)
	}
}

func TestService_RecoverInterrupted(t *testing.T) {
	t.Parallel()

	env := setupIntegrationEnv(t, nil)
	ctx := context.Background()

	srv := env.createServer(t, "node-recover")
	artA := env.uploadArtifact(t, "svc", "v1", "svc", "art-a")
	artB := env.uploadArtifact(t, "svc", "v2", "svc", "art-b")
	artC := env.uploadArtifact(t, "svc", "v3", "svc", "art-c")

	// Workloads reference artC in desired config; leftover interrupted tasks hold artA and artB.
	w1 := env.createBinaryWorkload(t, srv.ID, "rec-1", "Rec 1", artC.ID, nil, nil)
	w2 := env.createBinaryWorkload(t, srv.ID, "rec-2", "Rec 2", artC.ID, nil, nil)
	w3 := env.createBinaryWorkload(t, srv.ID, "rec-3", "Rec 3", artC.ID, nil, nil)

	if err := env.workloadSvc.UpdateObservedState(ctx, w1.ID, workload.ObservedStateDeploying, nil); err != nil {
		t.Fatalf("set w1 deploying failed: %v", err)
	}
	if err := env.workloadSvc.UpdateObservedState(ctx, w2.ID, workload.ObservedStateRemoving, nil); err != nil {
		t.Fatalf("set w2 removing failed: %v", err)
	}

	now := clock.FormatRFC3339(clock.Now())
	// Seed 1 pending task, 1 running task, and 1 already succeeded task.
	if _, err := env.db.ExecContext(ctx, `
		INSERT INTO tasks (id, server_id, workload_id, action, status, payload_json, created_at)
		VALUES
			('tsk-rec-pending', ?, ?, 'deploy', 'pending', '{}', ?),
			('tsk-rec-running', ?, ?, 'remove', 'running', '{}', ?),
			('tsk-rec-done', ?, ?, 'deploy', 'succeeded', '{}', ?)
	`, srv.ID, w1.ID, now, srv.ID, w2.ID, now, srv.ID, w3.ID, now); err != nil {
		t.Fatalf("seed tasks failed: %v", err)
	}
	if _, err := env.db.ExecContext(ctx, `
		INSERT INTO task_executions (task_id, workload_id, artifact_id, input_json, created_at)
		VALUES
			('tsk-rec-pending', ?, ?, '{"secret":"do-not-keep"}', ?),
			('tsk-rec-running', ?, ?, '{"secret":"do-not-keep"}', ?)
	`, w1.ID, artA.ID, now, w2.ID, artB.ID, now); err != nil {
		t.Fatalf("seed task_executions failed: %v", err)
	}

	// Before recovery, artA and artB are protected by task_executions.
	assertAppErr(t, env.artifactSvc.Delete(ctx, artA.ID), http.StatusConflict, apperr.CodeArtifactInUse)
	assertAppErr(t, env.artifactSvc.Delete(ctx, artB.ID), http.StatusConflict, apperr.CodeArtifactInUse)

	count, err := env.taskSvc.RecoverInterrupted(ctx, func(ctx context.Context, tx *sql.Tx, interrupted []task.Task) error {
		for _, it := range interrupted {
			if it.WorkloadID == nil || *it.WorkloadID == "" {
				continue
			}
			if err := env.workloadSvc.UpdateObservedStateTx(ctx, tx, *it.WorkloadID, workload.ObservedStateUnknown, nil); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		t.Fatalf("RecoverInterrupted failed: %v", err)
	}
	if count != 2 {
		t.Fatalf("recovered count = %d, want 2", count)
	}

	for _, id := range []string{"tsk-rec-pending", "tsk-rec-running"} {
		got, err := env.taskSvc.Get(ctx, id)
		if err != nil {
			t.Fatalf("Get(%s) failed: %v", id, err)
		}
		if got.Status != task.StatusFailed || got.ErrorCode != apperr.CodeTaskInterrupted {
			t.Fatalf("task %s = status:%q code:%q, want failed/%s", id, got.Status, got.ErrorCode, apperr.CodeTaskInterrupted)
		}
		if got.ErrorMessage == "" || got.FinishedAt == nil || !strings.HasSuffix(*got.FinishedAt, "+08:00") {
			t.Fatalf("task %s error_message=%q finished_at=%v, want non-empty message and +08:00 finished_at", id, got.ErrorMessage, got.FinishedAt)
		}
	}

	doneTask, err := env.taskSvc.Get(ctx, "tsk-rec-done")
	if err != nil {
		t.Fatalf("Get(tsk-rec-done) failed: %v", err)
	}
	if doneTask.Status != task.StatusSucceeded || doneTask.ErrorCode != "" {
		t.Fatalf("already-succeeded task mutated: %+v", doneTask)
	}

	// Verify workloads transitioned out of deploying/removing.
	for _, wid := range []string{w1.ID, w2.ID} {
		gotW, err := env.workloadSvc.Get(ctx, wid)
		if err != nil {
			t.Fatalf("Get(%s) failed: %v", wid, err)
		}
		if gotW.ObservedState != workload.ObservedStateUnknown {
			t.Fatalf("workload %s observed_state = %q, want unknown", wid, gotW.ObservedState)
		}
	}

	// Verify task_executions cleaned up and artA / artB can now be deleted.
	if err := env.artifactSvc.Delete(ctx, artA.ID); err != nil {
		t.Fatalf("delete artA after recovery failed: %v", err)
	}
	if err := env.artifactSvc.Delete(ctx, artB.ID); err != nil {
		t.Fatalf("delete artB after recovery failed: %v", err)
	}

	// Second recovery is a no-op returning 0.
	count2, err := env.taskSvc.RecoverInterrupted(ctx)
	if err != nil || count2 != 0 {
		t.Fatalf("second RecoverInterrupted = (%d, %v), want (0, nil)", count2, err)
	}
}

func TestOutputBuffer_CrossChunkRedactionAndTailTruncation(t *testing.T) {
	t.Parallel()

	secrets := []string{
		"secret",
		"secret123456",
		"abcde",
		"cdef",
		"SSH-KEY-987654321",
	}
	rawInput := "prefix secsecsecret123456 mid secret end abcdef tail SSH-KEY-987654321 done sec"
	want := task.RedactString(rawInput, secrets...)

	for _, sec := range secrets {
		if strings.Contains(want, sec) {
			t.Fatalf("RedactString output %q still contains secret %q", want, sec)
		}
	}
	// Longest-first ensures "secret123456" leaves no "123456" residue!
	if strings.Contains(want, "123456") {
		t.Fatalf("RedactString output %q left suffix fragment from overlapping secret", want)
	}

	// Verify streaming matches offline RedactString for every chunk size from 1 byte to len(rawInput).
	for chunkSize := 1; chunkSize <= len(rawInput); chunkSize++ {
		buf := task.NewOutputBuffer(4096, secrets...)
		for i := 0; i < len(rawInput); i += chunkSize {
			end := i + chunkSize
			if end > len(rawInput) {
				end = len(rawInput)
			}
			if _, err := buf.Write([]byte(rawInput[i:end])); err != nil {
				t.Fatalf("chunkSize=%d Write failed: %v", chunkSize, err)
			}
			// Mid-stream snapshot MUST NEVER expose any secret.
			snap := buf.Snapshot()
			for _, sec := range secrets {
				if strings.Contains(snap, sec) {
					t.Fatalf("chunkSize=%d mid-stream snapshot leaked %q: %q", chunkSize, sec, snap)
				}
			}
		}
		buf.Flush()
		got := buf.String()
		if got != want {
			t.Fatalf("chunkSize=%d got %q, want %q", chunkSize, got, want)
		}
	}

	// Verify mid-stream partial secret prefix is held back from Snapshot() until decided.
	holdBuf := task.NewOutputBuffer(4096, "topsecret-xyz")
	_, _ = holdBuf.Write([]byte("hello topsec"))
	if snap := holdBuf.Snapshot(); snap != "hello " {
		t.Fatalf("Snapshot with pending prefix = %q, want %q", snap, "hello ")
	}
	_, _ = holdBuf.Write([]byte("ret-xyz!"))
	holdBuf.Flush()
	if got := holdBuf.String(); got != "hello [REDACTED]!" {
		t.Fatalf("after completing split secret got %q, want %q", got, "hello [REDACTED]!")
	}

	// Verify bounded tail truncation: pre-redacted tail keeps <= maxBytes and never produces raw secret remnants.
	const maxBytes = 128
	const secretVal = "ULTRA_SECRET_TOKEN_0123456789"
	truncBuf := task.NewOutputBuffer(maxBytes, secretVal)
	for i := 0; i < 40; i++ {
		line := fmt.Sprintf("line-%02d:%s|", i, secretVal)
		// Write each line split across awkward boundaries (3 bytes at a time).
		for j := 0; j < len(line); j += 3 {
			end := j + 3
			if end > len(line) {
				end = len(line)
			}
			_, _ = truncBuf.Write([]byte(line[j:end]))
		}
	}
	_, _ = truncBuf.Write([]byte("FINAL_TAIL_MARKER"))
	truncBuf.Flush()
	gotTrunc := truncBuf.String()
	if len(gotTrunc) > maxBytes {
		t.Fatalf("len(output) = %d, want <= %d", len(gotTrunc), maxBytes)
	}
	if !strings.HasSuffix(gotTrunc, "FINAL_TAIL_MARKER") {
		t.Fatalf("truncated output %q does not preserve tail marker", gotTrunc)
	}
	if strings.Contains(gotTrunc, secretVal) || strings.Contains(gotTrunc, "ULTRA_SECRET") || strings.Contains(gotTrunc, "0123456789") {
		t.Fatalf("truncated output leaked secret fragment: %q", gotTrunc)
	}
	if !strings.Contains(gotTrunc, task.RedactedPlaceholder) {
		t.Fatalf("truncated output %q missing redacted placeholder", gotTrunc)
	}

	// Verify multibyte UTF-8 truncation does not leave leading invalid continuation bytes.
	utf8Buf := task.NewOutputBuffer(10)
	_, _ = utf8Buf.Write([]byte("你好世界测试数据"))
	utf8Buf.Flush()
	gotUTF8 := utf8Buf.String()
	if len(gotUTF8) > 10 || !strings.HasSuffix(gotUTF8, "据") || (len(gotUTF8) > 0 && (gotUTF8[0]&0xC0) == 0x80) {
		t.Fatalf("utf8 truncated output = %q (len=%d), want valid UTF-8 suffix <= 10 bytes", gotUTF8, len(gotUTF8))
	}
}

func TestService_OutputTruncationRedactionAndPanicRecovery(t *testing.T) {
	t.Parallel()

	const (
		maxBytes = 4096
		secA     = "ENV_SECRET_ALPHA_998877"
		secB     = "ENV_SECRET_ALPHA"
		sshPass  = "SSH_PASS_445566"
	)

	var callCount atomic.Int32
	runner := task.RunnerFunc(func(ctx context.Context, exec *task.Execution) (task.ExecutionResult, error) {
		switch callCount.Add(1) {
		case 1:
			exec.AddSecrets(secA, secB, sshPass)
			// Write > maxBytes splitting secrets byte-by-byte.
			for i := 0; i < 120; i++ {
				chunk := fmt.Sprintf("row-%03d %s %s %s\n", i, secA, secB, sshPass)
				if i%10 == 0 {
					for b := 0; b < len(chunk); b++ {
						_, _ = exec.Output.Write([]byte{chunk[b]})
					}
				} else {
					_, _ = exec.Output.Write([]byte(chunk))
				}
			}
			_, _ = exec.Output.Write([]byte("END_OF_STREAM_MARKER\n"))
			return task.ExecutionResult{}, fmt.Errorf("command failed with %s and %s", secA, sshPass)
		case 2:
			exec.AddSecrets(secA)
			panic("boom with " + secA)
		default:
			_, _ = exec.Output.Write([]byte("recovered worker ok"))
			return task.ExecutionResult{}, nil
		}
	})

	env := setupIntegrationEnv(t, runner, task.WithMaxConcurrency(1), task.WithOutputMaxBytes(maxBytes))
	ctx := context.Background()
	srv := env.createServer(t, "node-redact")
	art := env.uploadArtifact(t, "svc", "v1", "svc", "bin")
	w := env.createBinaryWorkload(t, srv.ID, "redact-app", "Redact App", art.ID, nil, map[string]string{"A": secA})

	if err := env.taskSvc.Start(ctx); err != nil {
		t.Fatalf("Start failed: %v", err)
	}
	t.Cleanup(func() {
		stopCtx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		_ = env.taskSvc.Stop(stopCtx)
	})

	// Task 1: oversized redacted output + redacted error_message.
	t1, err := env.taskSvc.Enqueue(ctx, task.EnqueueRequest{
		ServerID:   srv.ID,
		WorkloadID: w.ID,
		Action:     task.ActionDeploy,
		Payload:    json.RawMessage(`{"workload_slug":"redact-app","workload_name":"Redact App"}`),
	})
	if err != nil {
		t.Fatalf("Enqueue t1 failed: %v", err)
	}
	got1 := waitForTaskTerminal(t, env.taskSvc, t1.ID)
	if got1.Status != task.StatusFailed {
		t.Fatalf("t1 status = %q, want failed", got1.Status)
	}
	if len(got1.Output) > maxBytes {
		t.Fatalf("len(t1.Output) = %d, want <= %d", len(got1.Output), maxBytes)
	}
	if !strings.HasSuffix(got1.Output, "END_OF_STREAM_MARKER\n") {
		t.Fatalf("t1.Output did not keep tail: %q", got1.Output[max(0, len(got1.Output)-64):])
	}
	for _, secret := range []string{secA, secB, sshPass, "998877"} {
		if strings.Contains(got1.Output, secret) {
			t.Fatalf("t1.Output leaked %q", secret)
		}
		if strings.Contains(got1.ErrorMessage, secret) {
			t.Fatalf("t1.ErrorMessage leaked %q: %q", secret, got1.ErrorMessage)
		}
		if strings.Contains(string(got1.Payload), secret) {
			t.Fatalf("t1.Payload leaked %q: %s", secret, string(got1.Payload))
		}
		if strings.Contains(env.logs.String(), secret) {
			t.Fatalf("service logs leaked %q: %s", secret, env.logs.String())
		}
	}
	if !strings.Contains(got1.ErrorMessage, task.RedactedPlaceholder) {
		t.Fatalf("t1.ErrorMessage missing placeholder: %q", got1.ErrorMessage)
	}

	// Task 2: runner panics -> recovered safely as failed INTERNAL_ERROR, task_executions deleted!
	t2, err := env.taskSvc.Enqueue(ctx, task.EnqueueRequest{
		ServerID:   srv.ID,
		WorkloadID: w.ID,
		Action:     task.ActionRestart,
		ArtifactID: art.ID,
	})
	if err != nil {
		t.Fatalf("Enqueue t2 failed: %v", err)
	}
	got2 := waitForTaskTerminal(t, env.taskSvc, t2.ID)
	if got2.Status != task.StatusFailed || got2.ErrorCode != apperr.CodeInternalError {
		t.Fatalf("t2 after panic = status:%q code:%q, want failed/%s", got2.Status, got2.ErrorCode, apperr.CodeInternalError)
	}
	if strings.Contains(got2.ErrorMessage, secA) {
		t.Fatalf("t2 panic error_message leaked secret: %q", got2.ErrorMessage)
	}
	var execRows int
	if err := env.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM task_executions WHERE task_id = ?`, t2.ID).Scan(&execRows); err != nil {
		t.Fatalf("count task_executions after panic failed: %v", err)
	}
	if execRows != 0 {
		t.Fatalf("task_executions remaining after panic = %d, want 0", execRows)
	}

	// Task 3: worker loop survived the panic and processes subsequent tasks.
	t3, err := env.taskSvc.Enqueue(ctx, task.EnqueueRequest{
		ServerID:   srv.ID,
		WorkloadID: w.ID,
		Action:     task.ActionStart,
	})
	if err != nil {
		t.Fatalf("Enqueue t3 failed: %v", err)
	}
	got3 := waitForTaskTerminal(t, env.taskSvc, t3.ID)
	if got3.Status != task.StatusSucceeded || got3.Output != "recovered worker ok" {
		t.Fatalf("t3 after worker recovery = %+v", got3)
	}
}

func TestService_GracefulStop(t *testing.T) {
	t.Parallel()

	t.Run("finishes in-flight task and skips queued pending tasks", func(t *testing.T) {
		t.Parallel()

		started := make(chan string, 2)
		release := make(chan struct{})
		runner := task.RunnerFunc(func(ctx context.Context, exec *task.Execution) (task.ExecutionResult, error) {
			started <- exec.Task.ID
			select {
			case <-release:
				return task.ExecutionResult{}, nil
			case <-ctx.Done():
				return task.ExecutionResult{}, ctx.Err()
			}
		})

		env := setupIntegrationEnv(t, runner, task.WithMaxConcurrency(1))
		ctx := context.Background()
		srv := env.createServer(t, "node-stop-1")
		art := env.uploadArtifact(t, "svc", "v1", "svc", "bin")
		w1 := env.createBinaryWorkload(t, srv.ID, "stop-1", "Stop 1", art.ID, nil, nil)
		w2 := env.createBinaryWorkload(t, srv.ID, "stop-2", "Stop 2", art.ID, nil, nil)
		claimContext := make(chan context.Context, 1)
		env.taskSvc.SetClaimGate(func(ctx context.Context) error {
			select {
			case claimContext <- ctx:
			default:
			}
			return ctx.Err()
		})

		if err := env.taskSvc.Start(ctx); err != nil {
			t.Fatalf("Start failed: %v", err)
		}

		t1, err := env.taskSvc.Enqueue(ctx, task.EnqueueRequest{ServerID: srv.ID, WorkloadID: w1.ID, Action: task.ActionDeploy})
		if err != nil {
			t.Fatalf("Enqueue t1 failed: %v", err)
		}
		select {
		case id := <-started:
			if id != t1.ID {
				t.Fatalf("started = %s, want %s", id, t1.ID)
			}
		case <-time.After(3 * time.Second):
			t.Fatal("timed out waiting for t1 to start")
		}

		// Queue t2 while the single worker is busy on t1.
		t2, err := env.taskSvc.Enqueue(ctx, task.EnqueueRequest{ServerID: srv.ID, WorkloadID: w2.ID, Action: task.ActionDeploy})
		if err != nil {
			t.Fatalf("Enqueue t2 failed: %v", err)
		}

		// Initiate graceful Stop: must stop claiming t2 and wait for t1.
		stopErrCh := make(chan error, 1)
		go func() {
			stopCtx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
			defer cancel()
			stopErrCh <- env.taskSvc.Stop(stopCtx)
		}()

		// The captured claim context is canceled as soon as Stop halts claiming.
		claimCtx := <-claimContext
		select {
		case <-claimCtx.Done():
		case <-time.After(3 * time.Second):
			t.Fatal("Stop did not cancel claiming")
		}
		close(release)

		select {
		case err := <-stopErrCh:
			if err != nil {
				t.Fatalf("Stop returned error: %v", err)
			}
		case <-time.After(3 * time.Second):
			t.Fatal("Stop did not return after in-flight task finished")
		}

		got1, err := env.taskSvc.Get(ctx, t1.ID)
		if err != nil {
			t.Fatalf("Get(t1) failed: %v", err)
		}
		if got1.Status != task.StatusSucceeded {
			t.Fatalf("t1 status = %q, want succeeded", got1.Status)
		}

		got2, err := env.taskSvc.Get(ctx, t2.ID)
		if err != nil {
			t.Fatalf("Get(t2) failed: %v", err)
		}
		if got2.Status != task.StatusPending {
			t.Fatalf("t2 status = %q, want pending (must not be claimed after Stop)", got2.Status)
		}
	})

	t.Run("cancels stuck in-flight task when stop timeout expires", func(t *testing.T) {
		t.Parallel()

		started := make(chan struct{})
		canceled := make(chan struct{})
		runner := task.RunnerFunc(func(ctx context.Context, exec *task.Execution) (task.ExecutionResult, error) {
			close(started)
			<-ctx.Done()
			close(canceled)
			return task.ExecutionResult{}, ctx.Err()
		})

		env := setupIntegrationEnv(t, runner, task.WithMaxConcurrency(1))
		ctx := context.Background()
		srv := env.createServer(t, "node-stop-2")
		art := env.uploadArtifact(t, "svc", "v1", "svc", "bin")
		w := env.createBinaryWorkload(t, srv.ID, "stop-timeout", "Stop Timeout", art.ID, nil, nil)

		if err := env.taskSvc.Start(ctx); err != nil {
			t.Fatalf("Start failed: %v", err)
		}

		tsk, err := env.taskSvc.Enqueue(ctx, task.EnqueueRequest{ServerID: srv.ID, WorkloadID: w.ID, Action: task.ActionDeploy})
		if err != nil {
			t.Fatalf("Enqueue failed: %v", err)
		}
		<-started

		stopCtx, cancel := context.WithTimeout(context.Background(), 40*time.Millisecond)
		defer cancel()
		err = env.taskSvc.Stop(stopCtx)
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("Stop err = %v, want context.DeadlineExceeded", err)
		}

		select {
		case <-canceled:
		default:
			t.Fatal("runner context was not canceled when Stop returned")
		}

		got, err := env.taskSvc.Get(ctx, tsk.ID)
		if err != nil {
			t.Fatalf("Get failed: %v", err)
		}
		if got.Status != task.StatusFailed || got.ErrorCode != apperr.CodeTaskInterrupted {
			t.Fatalf("interrupted task = status:%q code:%q, want failed/%s", got.Status, got.ErrorCode, apperr.CodeTaskInterrupted)
		}
	})
}

func TestService_ListAndGetValidation(t *testing.T) {
	t.Parallel()

	env := setupIntegrationEnv(t, nil)
	ctx := context.Background()
	srv := env.createServer(t, "node-list")
	art := env.uploadArtifact(t, "svc", "v1", "svc", "bin")
	w := env.createBinaryWorkload(t, srv.ID, "list-app", "List App", art.ID, nil, nil)

	// Not found returns 404 NOT_FOUND with resource/id details.
	_, err := env.taskSvc.Get(ctx, "missing-task-id")
	nf := assertAppErr(t, err, http.StatusNotFound, apperr.CodeNotFound)
	details, _ := nf.Details.(map[string]any)
	if details["resource"] != "task" || details["id"] != "missing-task-id" {
		t.Fatalf("not found details = %#v", nf.Details)
	}

	// Invalid status, limit, offset return 400 VALIDATION_ERROR.
	_, _, err = env.taskSvc.List(ctx, task.ListFilter{Status: "unknown"})
	assertAppErr(t, err, http.StatusBadRequest, apperr.CodeValidationError)

	_, _, err = env.taskSvc.List(ctx, task.ListFilter{Limit: -1})
	assertAppErr(t, err, http.StatusBadRequest, apperr.CodeValidationError)

	_, _, err = env.taskSvc.List(ctx, task.ListFilter{Limit: 201})
	assertAppErr(t, err, http.StatusBadRequest, apperr.CodeValidationError)

	_, _, err = env.taskSvc.List(ctx, task.ListFilter{Offset: -1})
	assertAppErr(t, err, http.StatusBadRequest, apperr.CodeValidationError)

	// Invalid action on Enqueue returns 400 VALIDATION_ERROR.
	_, err = env.taskSvc.Enqueue(ctx, task.EnqueueRequest{
		ServerID:   srv.ID,
		WorkloadID: w.ID,
		Action:     "explode",
	})
	assertAppErr(t, err, http.StatusBadRequest, apperr.CodeValidationError)

	// Empty list returns non-nil slice and total 0.
	items, total, err := env.taskSvc.List(ctx, task.ListFilter{})
	if err != nil {
		t.Fatalf("List empty failed: %v", err)
	}
	if items == nil || len(items) != 0 || total != 0 {
		t.Fatalf("empty List = (%#v, %d), want ([], 0)", items, total)
	}
}

func TestService_StreamingFlushClaimGateAndRestart(t *testing.T) {
	t.Parallel()

	const liveSecret = "LIVE_STREAM_SECRET_777"
	writtenCh := make(chan struct{})
	releaseCh := make(chan struct{})
	gateCh := make(chan struct{})

	runner := task.RunnerFunc(func(ctx context.Context, exec *task.Execution) (task.ExecutionResult, error) {
		exec.AddSecrets(liveSecret)
		// Write complete redacted segment plus a partial prefix of liveSecret.
		_, _ = exec.Output.Write([]byte("streaming:" + liveSecret + ":pending_LIVE_STREAM_"))
		close(writtenCh)
		select {
		case <-releaseCh:
		case <-ctx.Done():
			return task.ExecutionResult{}, ctx.Err()
		}
		_, _ = exec.Output.Write([]byte("SECRET_777:done"))
		return task.ExecutionResult{}, nil
	})

	env := setupIntegrationEnv(t, runner, task.WithMaxConcurrency(1), task.WithFlushInterval(15*time.Millisecond))
	ctx := context.Background()
	srv := env.createServer(t, "node-stream")
	art := env.uploadArtifact(t, "svc", "v1", "svc", "bin")
	w := env.createBinaryWorkload(t, srv.ID, "stream-app", "Stream App", art.ID, nil, nil)

	env.taskSvc.SetClaimGate(func(ctx context.Context) error {
		select {
		case <-gateCh:
			return nil
		case <-ctx.Done():
			return ctx.Err()
		}
	})

	if err := env.taskSvc.Start(ctx); err != nil {
		t.Fatalf("Start failed: %v", err)
	}

	tsk, err := env.taskSvc.Enqueue(ctx, task.EnqueueRequest{
		ServerID:   srv.ID,
		WorkloadID: w.ID,
		Action:     task.ActionDeploy,
	})
	if err != nil {
		t.Fatalf("Enqueue failed: %v", err)
	}

	// Claim gate holds task in pending state until gateCh is closed.
	stillPending, err := env.taskSvc.Get(ctx, tsk.ID)
	if err != nil || stillPending.Status != task.StatusPending {
		t.Fatalf("expected pending while claim gate blocked, got status=%q err=%v", stillPending.Status, err)
	}

	close(gateCh)
	<-writtenCh

	// Wait for throttled mid-run output flush while task is still running.
	deadline := time.Now().Add(2 * time.Second)
	var mid task.Task
	for time.Now().Before(deadline) {
		mid, err = env.taskSvc.Get(ctx, tsk.ID)
		if err != nil {
			t.Fatalf("Get mid-run failed: %v", err)
		}
		if mid.Output != "" {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if mid.Status != task.StatusRunning {
		t.Fatalf("mid-run status = %q, want running", mid.Status)
	}
	if mid.Output != "streaming:[REDACTED]:pending_" {
		t.Fatalf("mid-run flushed output = %q, want %q (partial secret prefix must be held back)", mid.Output, "streaming:[REDACTED]:pending_")
	}

	close(releaseCh)
	done := waitForTaskTerminal(t, env.taskSvc, tsk.ID)
	if done.Status != task.StatusSucceeded {
		t.Fatalf("done status = %q, want succeeded", done.Status)
	}
	if done.Output != "streaming:[REDACTED]:pending_[REDACTED]:done" {
		t.Fatalf("final output = %q, want %q", done.Output, "streaming:[REDACTED]:pending_[REDACTED]:done")
	}

	// Verify Stop followed immediately by Start cleanly restarts the worker pool.
	stopCtx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	if err := env.taskSvc.Stop(stopCtx); err != nil {
		t.Fatalf("Stop failed: %v", err)
	}
	env.taskSvc.SetClaimGate(nil)
	env.taskSvc.SetRunner(task.RunnerFunc(func(ctx context.Context, exec *task.Execution) (task.ExecutionResult, error) {
		_, _ = exec.Output.Write([]byte("restarted-ok"))
		return task.ExecutionResult{}, nil
	}))
	if err := env.taskSvc.Start(ctx); err != nil {
		t.Fatalf("second Start failed: %v", err)
	}
	t.Cleanup(func() {
		sCtx, c := context.WithTimeout(context.Background(), 3*time.Second)
		defer c()
		_ = env.taskSvc.Stop(sCtx)
	})

	t2, err := env.taskSvc.Enqueue(ctx, task.EnqueueRequest{
		ServerID:   srv.ID,
		WorkloadID: w.ID,
		Action:     task.ActionRestart,
	})
	if err != nil {
		t.Fatalf("Enqueue after restart failed: %v", err)
	}
	done2 := waitForTaskTerminal(t, env.taskSvc, t2.ID)
	if done2.Status != task.StatusSucceeded || done2.Output != "restarted-ok" {
		t.Fatalf("task after restart = %+v, want succeeded/restarted-ok", done2)
	}
}

func TestService_ClassifyTaskErrorFormatsReasonAndPathsRedacted(t *testing.T) {
	t.Parallel()

	const secretToken = "super-secret-path-segment-9911"
	env := setupIntegrationEnv(t, task.RunnerFunc(func(ctx context.Context, exec *task.Execution) (task.ExecutionResult, error) {
		if err := exec.AddSecrets(secretToken); err != nil {
			return task.ExecutionResult{}, err
		}
		return task.ExecutionResult{}, apperr.New(
			http.StatusConflict,
			apperr.CodeConflict,
			"remote workload directory is not empty",
			map[string]any{
				"reason": "namespace_residuals_exist",
				"paths": []string{
					"/opt/stackpier/workloads/app/" + secretToken,
					"/opt/stackpier/workloads/app/stale-data",
				},
			},
		)
	}))

	ctx := context.Background()
	srv := env.createServer(t, "node-diag")
	art := env.uploadArtifact(t, "svc", "v1", "svc", "bin")
	w := env.createBinaryWorkload(t, srv.ID, "diag-app", "Diag App", art.ID, nil, nil)

	if err := env.taskSvc.Start(ctx); err != nil {
		t.Fatalf("Start failed: %v", err)
	}
	t.Cleanup(func() {
		stopCtx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		_ = env.taskSvc.Stop(stopCtx)
	})

	tsk, err := env.taskSvc.Enqueue(ctx, task.EnqueueRequest{
		ServerID:   srv.ID,
		WorkloadID: w.ID,
		Action:     task.ActionDeploy,
		InputJSON:  json.RawMessage(`{}`),
	})
	if err != nil {
		t.Fatalf("Enqueue failed: %v", err)
	}
	done := waitForTaskTerminal(t, env.taskSvc, tsk.ID)
	if done.Status != task.StatusFailed || done.ErrorCode != apperr.CodeConflict {
		t.Fatalf("task = (%s, %s, %q), want failed CONFLICT", done.Status, done.ErrorCode, done.ErrorMessage)
	}
	for _, want := range []string{"namespace_residuals_exist", "/opt/stackpier/workloads/app/stale-data", task.RedactedPlaceholder} {
		if !strings.Contains(done.ErrorMessage, want) {
			t.Errorf("error_message %q missing %q", done.ErrorMessage, want)
		}
	}
	if strings.Contains(done.ErrorMessage, secretToken) {
		t.Errorf("error_message leaked secret: %q", done.ErrorMessage)
	}
}

func TestService_RecoverInterrupted_ExposesExecutionsDuringCallback(t *testing.T) {
	t.Parallel()

	env := setupIntegrationEnv(t, nil)
	ctx := context.Background()
	srv := env.createServer(t, "node-rec-snap")
	art := env.uploadArtifact(t, "svc", "v1", "svc", "bin")
	w := env.createBinaryWorkload(t, srv.ID, "rec-snap", "Rec Snap", art.ID, nil, nil)

	wantSnap := `{"accepted_marker":"snap-42"}`
	tsk, err := env.taskSvc.Enqueue(ctx, task.EnqueueRequest{
		ServerID:   srv.ID,
		WorkloadID: w.ID,
		Action:     task.ActionDeploy,
		InputJSON:  json.RawMessage(wantSnap),
	})
	if err != nil {
		t.Fatalf("Enqueue failed: %v", err)
	}

	var observedSnap string
	recovered, err := env.taskSvc.RecoverInterrupted(ctx, func(ctx context.Context, tx *sql.Tx, items []task.Task) error {
		if len(items) != 1 || items[0].ID != tsk.ID {
			t.Fatalf("unexpected recovered items: %+v", items)
		}
		return tx.QueryRowContext(ctx, `SELECT input_json FROM task_executions WHERE task_id = ?`, tsk.ID).Scan(&observedSnap)
	})
	if err != nil {
		t.Fatalf("RecoverInterrupted failed: %v", err)
	}
	if recovered != 1 || observedSnap != wantSnap {
		t.Fatalf("recovered=%d observedSnap=%q, want 1 / %q", recovered, observedSnap, wantSnap)
	}
	var remaining int
	if err := env.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM task_executions WHERE task_id = ?`, tsk.ID).Scan(&remaining); err != nil || remaining != 0 {
		t.Fatalf("task_executions remaining=%d err=%v, want 0", remaining, err)
	}
}
