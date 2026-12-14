package api_test

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/kongshan4219/stackpier/internal/api"
	"github.com/kongshan4219/stackpier/internal/apperr"
	"github.com/kongshan4219/stackpier/internal/remote"
	"github.com/kongshan4219/stackpier/internal/server"
	"github.com/kongshan4219/stackpier/internal/store"
	"github.com/kongshan4219/stackpier/internal/task"
	"github.com/kongshan4219/stackpier/internal/workload"
	"github.com/kongshan4219/stackpier/internal/workload/driver"
)

const (
	tasksURL   = "/api/v1/tasks"
	taskAPIKey = "task-test-master-key"
)

type taskAPIEnv struct {
	handler     http.Handler
	db          *sql.DB
	serverSvc   *server.Service
	workloadSvc *workload.Service
	taskSvc     *task.Service
}

func setupTaskAPIEnv(t *testing.T, runner task.Runner) *taskAPIEnv {
	t.Helper()

	dir := t.TempDir()
	db, err := store.OpenM5Fixture(context.Background(), filepath.Join(dir, "stackpier.db"))
	if err != nil {
		t.Fatalf("store.Open failed: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })

	logger := slog.New(slog.NewTextHandler(&apiSyncBuffer{}, nil))
	serverRepo := server.NewRepository(db)
	serverSvc := server.NewService(serverRepo, &countingRemoteExecutor{}, 30, 10, logger)
	workloadSvc := workload.NewService(db, logger, func(context.Context, string, driver.WorkloadRef) error { return nil })
	taskSvc := task.NewService(
		db,
		runner,
		task.WithLogger(logger),
		task.WithPollInterval(10*time.Millisecond),
		task.WithFlushInterval(20*time.Millisecond),
	)
	workloadSvc.SetActiveTaskCheck(taskSvc.ActiveTaskIDTx)

	handler := api.NewRouter(taskAPIKey, logger, func(mux *http.ServeMux) {
		api.RegisterServerRoutes(mux, serverSvc)
		api.RegisterWorkloadRoutes(mux, workloadSvc)
		api.RegisterTaskRoutes(mux, taskSvc)
	})

	return &taskAPIEnv{
		handler:     handler,
		db:          db,
		serverSvc:   serverSvc,
		workloadSvc: workloadSvc,
		taskSvc:     taskSvc,
	}
}

func (e *taskAPIEnv) createServer(t *testing.T, name, host string) server.Server {
	t.Helper()
	srv, err := e.serverSvc.Create(context.Background(), server.CreateInput{
		Name:      name,
		Host:      host,
		Username:  "root",
		AuthType:  remote.AuthTypePassword,
		SSHSecret: "secret-pass",
	})
	if err != nil {
		t.Fatalf("create server failed: %v", err)
	}
	return srv
}

func (e *taskAPIEnv) createServiceWorkload(t *testing.T, serverID, slug, name string) workload.Workload {
	t.Helper()
	w, err := e.workloadSvc.Create(context.Background(), workload.CreateInput{
		ServerID: serverID,
		Slug:     slug,
		Name:     name,
		Type:     workload.TypeSystemdService,
		Spec:     json.RawMessage(`{"exec_start":"/usr/bin/env"}`),
		Env:      map[string]string{"SECRET_KEY": "do-not-expose-in-task-payload"},
	})
	if err != nil {
		t.Fatalf("create workload failed: %v", err)
	}
	return w
}

func decodeTaskData(t *testing.T, rec *httptest.ResponseRecorder) task.Task {
	t.Helper()
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200 (body=%s)", rec.Code, rec.Body.String())
	}
	assertJSONContentType(t, rec)
	var resp struct {
		Data task.Task `json:"data"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("unmarshal task response failed: %v (body=%s)", err, rec.Body.String())
	}
	return resp.Data
}

func decodeTaskList(t *testing.T, rec *httptest.ResponseRecorder) ([]task.Task, int) {
	t.Helper()
	if rec.Code != http.StatusOK {
		t.Fatalf("list status = %d, want 200 (body=%s)", rec.Code, rec.Body.String())
	}
	assertJSONContentType(t, rec)
	var resp struct {
		Data []task.Task `json:"data"`
		Meta struct {
			Total int `json:"total"`
		} `json:"meta"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("unmarshal task list failed: %v (body=%s)", err, rec.Body.String())
	}
	return resp.Data, resp.Meta.Total
}

func TestTasksAPI_RegisterNilGuards(t *testing.T) {
	t.Parallel()
	// Must not panic when mux or svc is nil.
	api.RegisterTaskRoutes(nil, nil)
	api.RegisterTaskRoutes(http.NewServeMux(), nil)
}

func TestTasksAPI_AuthEmptyListFilterPaginationAndValidation(t *testing.T) {
	t.Parallel()

	env := setupTaskAPIEnv(t, nil)
	ctx := context.Background()

	// 401 unauthorized checks.
	decodeAPIError(t, doJSONRequest(t, env.handler, http.MethodGet, tasksURL, "", ""), http.StatusUnauthorized, apperr.CodeUnauthorized)
	decodeAPIError(t, doJSONRequest(t, env.handler, http.MethodGet, tasksURL, "wrong-key", ""), http.StatusUnauthorized, apperr.CodeUnauthorized)
	decodeAPIError(t, doJSONRequest(t, env.handler, http.MethodGet, tasksURL+"/missing", "", ""), http.StatusUnauthorized, apperr.CodeUnauthorized)

	// Empty list must return data: [] (never null) and meta.total: 0.
	recEmpty := doJSONRequest(t, env.handler, http.MethodGet, tasksURL, taskAPIKey, "")
	if !strings.Contains(recEmpty.Body.String(), `"data":[]`) {
		t.Fatalf("empty list body = %s, want data:[]", recEmpty.Body.String())
	}
	items, total := decodeTaskList(t, recEmpty)
	if len(items) != 0 || total != 0 {
		t.Fatalf("empty list = (%d, %d), want (0, 0)", len(items), total)
	}

	// 404 on nonexistent task ID.
	rec404 := doJSONRequest(t, env.handler, http.MethodGet, tasksURL+"/nonexistent-id", taskAPIKey, "")
	nfDetails := decodeAPIError(t, rec404, http.StatusNotFound, apperr.CodeNotFound)
	if nfDetails["resource"] != "task" || nfDetails["id"] != "nonexistent-id" {
		t.Fatalf("404 details = %#v, want resource=task id=nonexistent-id", nfDetails)
	}

	// Seed 2 servers, 2 workloads, and 5 tasks with distinct timestamps & statuses.
	srv1 := env.createServer(t, "srv-1", "10.0.1.1")
	srv2 := env.createServer(t, "srv-2", "10.0.1.2")
	w1 := env.createServiceWorkload(t, srv1.ID, "alpha", "Alpha Service")
	w2 := env.createServiceWorkload(t, srv2.ID, "beta", "Beta Service")

	seed := []struct {
		id, srvID, wklID, action, status, createdAt string
	}{
		{"tsk-1", srv1.ID, w1.ID, "deploy", "succeeded", "2026-12-01T10:00:01+08:00"},
		{"tsk-2", srv1.ID, w1.ID, "restart", "failed", "2026-12-01T10:00:02+08:00"},
		{"tsk-3", srv1.ID, w1.ID, "start", "pending", "2026-12-01T10:00:03+08:00"},
		{"tsk-4", srv2.ID, w2.ID, "deploy", "succeeded", "2026-12-01T10:00:04+08:00"},
		{"tsk-5", srv2.ID, w2.ID, "stop", "running", "2026-12-01T10:00:05+08:00"},
	}
	for _, s := range seed {
		if _, err := env.db.ExecContext(ctx, `
			INSERT INTO tasks (id, server_id, workload_id, action, status, payload_json, created_at)
			VALUES (?, ?, ?, ?, ?, '{}', ?)
		`, s.id, s.srvID, s.wklID, s.action, s.status, s.createdAt); err != nil {
			t.Fatalf("seed task %s failed: %v", s.id, err)
		}
	}

	// Default list returns all 5 in descending created_at order.
	allItems, allTotal := decodeTaskList(t, doJSONRequest(t, env.handler, http.MethodGet, tasksURL, taskAPIKey, ""))
	if allTotal != 5 || len(allItems) != 5 {
		t.Fatalf("all list = (%d, %d), want (5, 5)", len(allItems), allTotal)
	}
	if allItems[0].ID != "tsk-5" || allItems[4].ID != "tsk-1" {
		t.Fatalf("unexpected ordering: first=%s last=%s, want tsk-5..tsk-1", allItems[0].ID, allItems[4].ID)
	}

	// Pagination: limit=2&offset=1 returns tsk-4, tsk-3 with meta.total=5.
	pageItems, pageTotal := decodeTaskList(t, doJSONRequest(t, env.handler, http.MethodGet, tasksURL+"?limit=2&offset=1", taskAPIKey, ""))
	if pageTotal != 5 || len(pageItems) != 2 || pageItems[0].ID != "tsk-4" || pageItems[1].ID != "tsk-3" {
		t.Fatalf("paginated list = total:%d items:%+v", pageTotal, pageItems)
	}

	// Filter by server_id + pagination: total must match filtered count (3), not global (5).
	srvItems, srvTotal := decodeTaskList(t, doJSONRequest(t, env.handler, http.MethodGet, fmt.Sprintf("%s?server_id=%s&limit=1&offset=1", tasksURL, srv1.ID), taskAPIKey, ""))
	if srvTotal != 3 || len(srvItems) != 1 || srvItems[0].ID != "tsk-2" {
		t.Fatalf("server filtered list = total:%d items:%+v", srvTotal, srvItems)
	}

	// Filter by workload_id + status.
	wklItems, wklTotal := decodeTaskList(t, doJSONRequest(t, env.handler, http.MethodGet, fmt.Sprintf("%s?workload_id=%s&status=succeeded", tasksURL, w1.ID), taskAPIKey, ""))
	if wklTotal != 1 || len(wklItems) != 1 || wklItems[0].ID != "tsk-1" {
		t.Fatalf("workload+status filtered list = total:%d items:%+v", wklTotal, wklItems)
	}

	// Filter by status=running.
	runItems, runTotal := decodeTaskList(t, doJSONRequest(t, env.handler, http.MethodGet, tasksURL+"?status=running", taskAPIKey, ""))
	if runTotal != 1 || len(runItems) != 1 || runItems[0].ID != "tsk-5" {
		t.Fatalf("status=running list = total:%d items:%+v", runTotal, runItems)
	}

	// Offset past end returns [] with accurate total.
	pastItems, pastTotal := decodeTaskList(t, doJSONRequest(t, env.handler, http.MethodGet, tasksURL+"?limit=10&offset=50", taskAPIKey, ""))
	if pastTotal != 5 || len(pastItems) != 0 {
		t.Fatalf("offset past end = (%d, %d), want (0, 5)", len(pastItems), pastTotal)
	}

	// Query parameter validation errors -> 400 VALIDATION_ERROR.
	badQueries := []string{
		"?status=bogus",
		"?limit=0",
		"?limit=-5",
		"?limit=201",
		"?limit=abc",
		"?limit=",
		"?limit=10&limit=20",
		"?offset=-1",
		"?offset=abc",
		"?offset=",
		"?offset=0&offset=1",
	}
	for _, q := range badQueries {
		t.Run("badQuery/"+q, func(t *testing.T) {
			rec := doJSONRequest(t, env.handler, http.MethodGet, tasksURL+q, taskAPIKey, "")
			decodeAPIError(t, rec, http.StatusBadRequest, apperr.CodeValidationError)
		})
	}
}

func TestTasksAPI_RemovePreservesTaskWithNullWorkloadIDAndPublicPayload(t *testing.T) {
	t.Parallel()

	var env *taskAPIEnv
	doneCh := make(chan struct{})

	runner := task.RunnerFunc(func(ctx context.Context, exec *task.Execution) (task.ExecutionResult, error) {
		_, _ = exec.Output.Write([]byte("removed systemd unit cleanly\n"))
		return task.ExecutionResult{
			OnCompleteTx: func(ctx context.Context, tx *sql.Tx) error {
				defer close(doneCh)
				return env.workloadSvc.DeleteTx(ctx, tx, exec.WorkloadID)
			},
		}, nil
	})

	env = setupTaskAPIEnv(t, runner)
	ctx := context.Background()

	srv := env.createServer(t, "srv-rm", "10.0.2.1")
	w := env.createServiceWorkload(t, srv.ID, "cleanup-worker", "Cleanup Worker")

	if err := env.taskSvc.Start(ctx); err != nil {
		t.Fatalf("Start failed: %v", err)
	}
	t.Cleanup(func() {
		stopCtx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		_ = env.taskSvc.Stop(stopCtx)
	})

	payloadBytes, _ := json.Marshal(map[string]any{
		"workload_slug": w.Slug,
		"workload_name": w.Name,
		"purge_volumes": false,
	})
	tsk, err := env.taskSvc.Enqueue(ctx, task.EnqueueRequest{
		ServerID:   srv.ID,
		WorkloadID: w.ID,
		Action:     task.ActionRemove,
		Payload:    payloadBytes,
		InputJSON:  json.RawMessage(`{"slug":"cleanup-worker","env":{"SECRET_KEY":"do-not-expose-in-task-payload"}}`),
	})
	if err != nil {
		t.Fatalf("Enqueue remove failed: %v", err)
	}

	select {
	case <-doneCh:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for remove task OnCompleteTx")
	}

	// Wait until task status reaches succeeded.
	var got task.Task
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		rec := doJSONRequest(t, env.handler, http.MethodGet, tasksURL+"/"+tsk.ID, taskAPIKey, "")
		got = decodeTaskData(t, rec)
		if got.Status == task.StatusSucceeded {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	if got.Status != task.StatusSucceeded {
		t.Fatalf("remove task status = %q, want succeeded", got.Status)
	}

	// Workload itself must be gone (404).
	recWkl := doJSONRequest(t, env.handler, http.MethodGet, "/api/v1/workloads/"+w.ID, taskAPIKey, "")
	decodeAPIError(t, recWkl, http.StatusNotFound, apperr.CodeNotFound)

	// GET /api/v1/tasks/{id} must still return 200 with JSON workload_id: null and retained slug/name snapshot!
	recTask := doJSONRequest(t, env.handler, http.MethodGet, tasksURL+"/"+tsk.ID, taskAPIKey, "")
	if !strings.Contains(recTask.Body.String(), `"workload_id":null`) {
		t.Fatalf("remove task JSON = %s, want \"workload_id\":null", recTask.Body.String())
	}
	if strings.Contains(recTask.Body.String(), "do-not-expose-in-task-payload") {
		t.Fatalf("remove task JSON leaked env secret: %s", recTask.Body.String())
	}

	finalTask := decodeTaskData(t, recTask)
	if finalTask.WorkloadID != nil {
		t.Fatalf("finalTask.WorkloadID = %v, want nil", *finalTask.WorkloadID)
	}
	var payload map[string]any
	if err := json.Unmarshal(finalTask.Payload, &payload); err != nil {
		t.Fatalf("unmarshal task payload failed: %v", err)
	}
	if payload["workload_slug"] != "cleanup-worker" || payload["workload_name"] != "Cleanup Worker" {
		t.Fatalf("retained payload = %#v, want workload_slug=cleanup-worker workload_name=Cleanup Worker", payload)
	}
	if finalTask.StartedAt == nil || finalTask.FinishedAt == nil {
		t.Fatalf("timestamps missing: started_at=%v finished_at=%v", finalTask.StartedAt, finalTask.FinishedAt)
	}
}
