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
	"sync"
	"testing"
	"time"

	"github.com/kongshan4219/stackpier/internal/api"
	"github.com/kongshan4219/stackpier/internal/apperr"
	"github.com/kongshan4219/stackpier/internal/artifact"
	"github.com/kongshan4219/stackpier/internal/config"
	"github.com/kongshan4219/stackpier/internal/remote"
	"github.com/kongshan4219/stackpier/internal/server"
	"github.com/kongshan4219/stackpier/internal/store"
	"github.com/kongshan4219/stackpier/internal/workload"
	"github.com/kongshan4219/stackpier/internal/workload/driver"
)

const (
	workloadsURL   = "/api/v1/workloads"
	workloadAPIKey = "workload-test-master-key"
)

type countingRemoteExecutor struct {
	mu             sync.Mutex
	execCalls      int
	fetchHostCalls int
}

func (c *countingRemoteExecutor) Exec(_ context.Context, _ remote.Target, cmd string) (remote.CommandResult, error) {
	c.mu.Lock()
	c.execCalls++
	c.mu.Unlock()
	if strings.Contains(cmd, "STACKPIER_CHECK_DIR_ABSENT") {
		return remote.CommandResult{Stdout: "STACKPIER_DIR_ABSENT\n"}, nil
	}
	return remote.CommandResult{}, nil
}

func (c *countingRemoteExecutor) FetchHostKey(context.Context, remote.Target) (string, error) {
	c.mu.Lock()
	c.fetchHostCalls++
	c.mu.Unlock()
	return "SHA256:mock", nil
}

func (c *countingRemoteExecutor) totalCalls() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.execCalls + c.fetchHostCalls
}

type workloadTestEnv struct {
	handler     http.Handler
	db          *sql.DB
	exec        *countingRemoteExecutor
	logs        *apiSyncBuffer
	serverSvc   *server.Service
	artifactSvc *artifact.Service
	workloadSvc *workload.Service
}

func setupWorkloadTestEnv(t *testing.T) *workloadTestEnv {
	t.Helper()

	dir := t.TempDir()
	db, err := store.OpenM5Fixture(context.Background(), filepath.Join(dir, "stackpier.db"))
	if err != nil {
		t.Fatalf("store.Open failed: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })

	logBuf := &apiSyncBuffer{}
	logger := slog.New(slog.NewTextHandler(logBuf, nil))

	exec := &countingRemoteExecutor{}
	serverRepo := server.NewRepository(db)
	serverSvc := server.NewService(serverRepo, exec, 30, 10, logger)
	workloadSvc := workload.NewService(db, logger, workload.NewDraftDirectoryCheck(driver.NewSystemdDriver(exec, nil), driver.NewDockerComposeDriver(exec, nil), config.Config{}))
	artifactSvc := artifact.NewService(db, dir, 1024*1024, workloadSvc.ArtifactReferenceCheck())

	handler := api.NewRouter(workloadAPIKey, logger, func(mux *http.ServeMux) {
		api.RegisterServerRoutes(mux, serverSvc)
		api.RegisterArtifactRoutes(mux, artifactSvc)
		api.RegisterWorkloadRoutes(mux, workloadSvc)
	})

	return &workloadTestEnv{
		handler:     handler,
		db:          db,
		exec:        exec,
		logs:        logBuf,
		serverSvc:   serverSvc,
		artifactSvc: artifactSvc,
		workloadSvc: workloadSvc,
	}
}

func (e *workloadTestEnv) createServer(t *testing.T, name, host string) server.Server {
	t.Helper()
	body := fmt.Sprintf(`{
		"name": %q,
		"host": %q,
		"username": "root",
		"auth_type": "password",
		"ssh_secret": "s3cr3t"
	}`, name, host)
	rec := doJSONRequest(t, e.handler, http.MethodPost, "/api/v1/servers", workloadAPIKey, body)
	if rec.Code != http.StatusCreated {
		t.Fatalf("create server = %d %s, want 201", rec.Code, rec.Body.String())
	}
	var resp struct {
		Data server.Server `json:"data"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode server response failed: %v", err)
	}
	return resp.Data
}

func (e *workloadTestEnv) uploadArtifact(t *testing.T, content string) artifactRecord {
	t.Helper()
	rec := postArtifactWithKey(t, e.handler, workloadAPIKey, content)
	return createdArtifact(t, rec)
}

func postArtifactWithKey(t *testing.T, h http.Handler, token, content string) *httptest.ResponseRecorder {
	t.Helper()
	rec := postArtifact(t, api.NewRouter("key", nil, func(mux *http.ServeMux) {
		mux.HandleFunc("POST /api/v1/artifacts", func(w http.ResponseWriter, r *http.Request) {
			r.Header.Set("Authorization", "Bearer "+token)
			h.ServeHTTP(w, r)
		})
	}), content)
	return rec
}

func decodeWorkloadData(t *testing.T, rec *httptest.ResponseRecorder, wantStatus int) workload.Workload {
	t.Helper()
	if rec.Code != wantStatus {
		t.Fatalf("status = %d, want %d (body=%s)", rec.Code, wantStatus, rec.Body.String())
	}
	assertJSONContentType(t, rec)
	var resp struct {
		Data workload.Workload `json:"data"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("unmarshal workload response failed: %v (body=%s)", err, rec.Body.String())
	}
	return resp.Data
}

func decodeWorkloadList(t *testing.T, rec *httptest.ResponseRecorder) ([]workload.Workload, int) {
	t.Helper()
	if rec.Code != http.StatusOK {
		t.Fatalf("list status = %d, want 200 (body=%s)", rec.Code, rec.Body.String())
	}
	assertJSONContentType(t, rec)
	var resp struct {
		Data []workload.Workload `json:"data"`
		Meta struct {
			Total int `json:"total"`
		} `json:"meta"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("unmarshal workload list failed: %v (body=%s)", err, rec.Body.String())
	}
	return resp.Data, resp.Meta.Total
}

func assertWorkloadShanghaiRFC3339(t *testing.T, label, ts string) {
	t.Helper()
	if !strings.HasSuffix(ts, "+08:00") {
		t.Fatalf("%s = %q, want +08:00 suffix", label, ts)
	}
	if _, err := time.Parse(time.RFC3339, ts); err != nil {
		t.Fatalf("%s = %q is invalid RFC3339: %v", label, ts, err)
	}
}

func TestRegisterWorkloadRoutes_NilGuard(t *testing.T) {
	t.Parallel()
	api.RegisterWorkloadRoutes(nil, nil)
	api.RegisterWorkloadRoutes(http.NewServeMux(), nil)
}

func TestWorkloads_AuthRequired(t *testing.T) {
	t.Parallel()
	env := setupWorkloadTestEnv(t)

	for _, ep := range []struct {
		method string
		path   string
		body   string
	}{
		{http.MethodGet, workloadsURL, ""},
		{http.MethodPost, workloadsURL, `{}`},
		{http.MethodGet, workloadsURL + "/some-id", ""},
		{http.MethodPatch, workloadsURL + "/some-id", `{}`},
		{http.MethodDelete, workloadsURL + "/some-id", ""},
	} {
		rec := doJSONRequest(t, env.handler, ep.method, ep.path, "", ep.body)
		decodeAPIError(t, rec, http.StatusUnauthorized, apperr.CodeUnauthorized)

		recWrong := doJSONRequest(t, env.handler, ep.method, ep.path, "wrong-token", ep.body)
		decodeAPIError(t, recWrong, http.StatusUnauthorized, apperr.CodeUnauthorized)
	}
}

func TestWorkloads_CreateSlugUniquenessListFilterAndServerDeleteGuard(t *testing.T) {
	t.Parallel()
	env := setupWorkloadTestEnv(t)

	// Empty list must return [] and total 0.
	emptyRec := doJSONRequest(t, env.handler, http.MethodGet, workloadsURL, workloadAPIKey, "")
	if !strings.Contains(emptyRec.Body.String(), `"data":[]`) {
		t.Fatalf("empty list body = %s, want []", emptyRec.Body.String())
	}
	items, total := decodeWorkloadList(t, emptyRec)
	if len(items) != 0 || total != 0 {
		t.Fatalf("empty list = (%d, %d), want (0, 0)", len(items), total)
	}

	srv1 := env.createServer(t, "Node 1", "10.0.0.1")
	srv2 := env.createServer(t, "Node 2", "10.0.0.2")
	art := env.uploadArtifact(t, "binary-payload-v1")

	// Nonexistent server -> 404 NOT_FOUND.
	recMissingSrv := doJSONRequest(t, env.handler, http.MethodPost, workloadsURL, workloadAPIKey, fmt.Sprintf(`{
		"server_id": "missing-server",
		"slug": "api-srv",
		"name": "API Server",
		"type": "systemd_service",
		"spec": {"exec_start": "/usr/bin/api"}
	}`))
	missingSrvDetails := decodeAPIError(t, recMissingSrv, http.StatusNotFound, apperr.CodeNotFound)
	if missingSrvDetails["resource"] != "server" {
		t.Fatalf("missing server details = %#v, want resource=server", missingSrvDetails)
	}

	// Nonexistent artifact -> 404 NOT_FOUND.
	recMissingArt := doJSONRequest(t, env.handler, http.MethodPost, workloadsURL, workloadAPIKey, fmt.Sprintf(`{
		"server_id": %q,
		"slug": "bin-missing-art",
		"name": "Missing Art",
		"type": "binary",
		"spec": {"artifact_id": "missing-artifact"}
	}`, srv1.ID))
	missingArtDetails := decodeAPIError(t, recMissingArt, http.StatusNotFound, apperr.CodeNotFound)
	if missingArtDetails["resource"] != "artifact" {
		t.Fatalf("missing artifact details = %#v, want resource=artifact", missingArtDetails)
	}

	// Create binary workload on srv1 with omitted env -> must serialize env as {} not null.
	recW1 := doJSONRequest(t, env.handler, http.MethodPost, workloadsURL, workloadAPIKey, fmt.Sprintf(`{
		"server_id": %q,
		"slug": "shared-slug",
		"name": "Gateway Binary",
		"description": "Edge gateway",
		"type": "binary",
		"spec": {
			"artifact_id": %q,
			"args": ["--listen", ":8080"],
			"config_files": [{"path": "conf/app.yaml", "content": "mode: prod\n"}]
		}
	}`, srv1.ID, art.ID))
	if !strings.Contains(recW1.Body.String(), `"env":{}`) {
		t.Fatalf("created workload body = %s, want \"env\":{}", recW1.Body.String())
	}
	w1 := decodeWorkloadData(t, recW1, http.StatusCreated)
	if w1.ConfigRevision != 1 || w1.DeployedRevision != 0 || !w1.HasPendingChanges {
		t.Fatalf("unexpected revision state: %+v", w1)
	}
	if w1.DesiredState != workload.DesiredStateRunning || w1.ObservedState != workload.ObservedStateUnknown || w1.LastSyncedAt != nil {
		t.Fatalf("unexpected initial state: %+v", w1)
	}
	assertWorkloadShanghaiRFC3339(t, "created_at", w1.CreatedAt)
	assertWorkloadShanghaiRFC3339(t, "updated_at", w1.UpdatedAt)

	// Same server + same slug -> 409 CONFLICT with details.field == "slug".
	recDup := doJSONRequest(t, env.handler, http.MethodPost, workloadsURL, workloadAPIKey, fmt.Sprintf(`{
		"server_id": %q,
		"slug": "shared-slug",
		"name": "Duplicate",
		"type": "systemd_service",
		"spec": {"exec_start": "/bin/true"}
	}`, srv1.ID))
	dupDetails := decodeAPIError(t, recDup, http.StatusConflict, apperr.CodeConflict)
	if dupDetails["field"] != "slug" {
		t.Fatalf("duplicate slug details = %#v, want field=slug", dupDetails)
	}

	// Different server + same slug -> 201 Created.
	recW2 := doJSONRequest(t, env.handler, http.MethodPost, workloadsURL, workloadAPIKey, fmt.Sprintf(`{
		"server_id": %q,
		"slug": "shared-slug",
		"name": "Worker Service",
		"type": "systemd_service",
		"desired_state": "stopped",
		"env": {"APP_ENV": "prod", "EMPTY_VAL": ""},
		"spec": {
			"exec_start": "/usr/local/bin/worker --concurrency 4",
			"working_dir": "/srv/worker",
			"run_user": "nobody",
			"restart_policy": "always",
			"extra_unit_options": {"After": "network.target", "RestartSec": "3s", "LimitNOFILE": "4096"}
		}
	}`, srv2.ID))
	w2 := decodeWorkloadData(t, recW2, http.StatusCreated)
	if w2.DesiredState != workload.DesiredStateStopped || w2.Env["APP_ENV"] != "prod" {
		t.Fatalf("unexpected w2: %+v", w2)
	}

	// List filtering by server_id and type.
	allItems, allTotal := decodeWorkloadList(t, doJSONRequest(t, env.handler, http.MethodGet, workloadsURL, workloadAPIKey, ""))
	if allTotal != 2 || len(allItems) != 2 {
		t.Fatalf("all list = (%d, %d), want (2, 2)", len(allItems), allTotal)
	}
	bySrv1, totalSrv1 := decodeWorkloadList(t, doJSONRequest(t, env.handler, http.MethodGet, workloadsURL+"?server_id="+srv1.ID, workloadAPIKey, ""))
	if totalSrv1 != 1 || len(bySrv1) != 1 || bySrv1[0].ID != w1.ID {
		t.Fatalf("filter server_id = %+v (total=%d), want [%s]", bySrv1, totalSrv1, w1.ID)
	}
	byTypeSvc, totalTypeSvc := decodeWorkloadList(t, doJSONRequest(t, env.handler, http.MethodGet, workloadsURL+"?type=systemd_service", workloadAPIKey, ""))
	if totalTypeSvc != 1 || len(byTypeSvc) != 1 || byTypeSvc[0].ID != w2.ID {
		t.Fatalf("filter type=systemd_service = %+v (total=%d), want [%s]", byTypeSvc, totalTypeSvc, w2.ID)
	}
	byBoth, totalBoth := decodeWorkloadList(t, doJSONRequest(t, env.handler, http.MethodGet, workloadsURL+"?server_id="+srv1.ID+"&type=systemd_service", workloadAPIKey, ""))
	if totalBoth != 0 || len(byBoth) != 0 {
		t.Fatalf("filter mismatched server+type = %+v (total=%d), want empty", byBoth, totalBoth)
	}
	recBadTypeFilter := doJSONRequest(t, env.handler, http.MethodGet, workloadsURL+"?type=bogus", workloadAPIKey, "")
	decodeAPIError(t, recBadTypeFilter, http.StatusBadRequest, apperr.CodeValidationError)

	// Deleting a server with an associated workload must return 409 SERVER_HAS_WORKLOADS.
	recDelSrv := doJSONRequest(t, env.handler, http.MethodDelete, "/api/v1/servers/"+srv1.ID, workloadAPIKey, "")
	srvDelDetails := decodeAPIError(t, recDelSrv, http.StatusConflict, apperr.CodeServerHasWorkloads)
	if srvDelDetails["server_id"] != srv1.ID || srvDelDetails["workload_count"] != float64(1) {
		t.Fatalf("SERVER_HAS_WORKLOADS details = %#v, want server_id=%s workload_count=1", srvDelDetails, srv1.ID)
	}

	// Deleting the draft workload frees the server for deletion.
	recDelW1 := doJSONRequest(t, env.handler, http.MethodDelete, workloadsURL+"/"+w1.ID, workloadAPIKey, "")
	if recDelW1.Code != http.StatusOK || !strings.Contains(recDelW1.Body.String(), `"deleted":true`) {
		t.Fatalf("delete draft workload = %d %s, want 200 deleted:true", recDelW1.Code, recDelW1.Body.String())
	}
	recDelSrvOK := doJSONRequest(t, env.handler, http.MethodDelete, "/api/v1/servers/"+srv1.ID, workloadAPIKey, "")
	if recDelSrvOK.Code != http.StatusOK || !strings.Contains(recDelSrvOK.Body.String(), `"deleted":true`) {
		t.Fatalf("delete server after removing workload = %d %s, want 200 deleted:true", recDelSrvOK.Code, recDelSrvOK.Body.String())
	}
}

func TestWorkloads_ArtifactReferenceProtectionOnCreatePatchAndDelete(t *testing.T) {
	t.Parallel()
	env := setupWorkloadTestEnv(t)

	srv := env.createServer(t, "App Node", "10.0.0.10")
	artA := env.uploadArtifact(t, "binary-A")
	artB := env.uploadArtifact(t, "binary-B")

	recCreate := doJSONRequest(t, env.handler, http.MethodPost, workloadsURL, workloadAPIKey, fmt.Sprintf(`{
		"server_id": %q,
		"slug": "demo-bin",
		"name": "Demo Binary",
		"type": "binary",
		"spec": {"artifact_id": %q}
	}`, srv.ID, artA.ID))
	w := decodeWorkloadData(t, recCreate, http.StatusCreated)

	// Artifact A is referenced -> DELETE returns 409 ARTIFACT_IN_USE.
	recDelA := doJSONRequest(t, env.handler, http.MethodDelete, artifactsURL+"/"+artA.ID, workloadAPIKey, "")
	inUseDetails := decodeAPIError(t, recDelA, http.StatusConflict, apperr.CodeArtifactInUse)
	if inUseDetails["artifact_id"] != artA.ID {
		t.Fatalf("details.artifact_id = %v, want %s", inUseDetails["artifact_id"], artA.ID)
	}
	wids, _ := inUseDetails["workload_ids"].([]any)
	if len(wids) != 1 || wids[0] != w.ID {
		t.Fatalf("details.workload_ids = %#v, want [%s]", inUseDetails["workload_ids"], w.ID)
	}

	// PATCH switching to nonexistent artifact -> 404 NOT_FOUND and preserves ref to A.
	recPatchMissing := doJSONRequest(t, env.handler, http.MethodPatch, workloadsURL+"/"+w.ID, workloadAPIKey, `{
		"spec": {"artifact_id": "nonexistent-artifact"}
	}`)
	decodeAPIError(t, recPatchMissing, http.StatusNotFound, apperr.CodeNotFound)

	// PATCH switching from artifact A to artifact B -> A becomes deletable, B becomes protected.
	recPatchB := doJSONRequest(t, env.handler, http.MethodPatch, workloadsURL+"/"+w.ID, workloadAPIKey, fmt.Sprintf(`{
		"spec": {"artifact_id": %q, "args": ["--v2"]}
	}`, artB.ID))
	patched := decodeWorkloadData(t, recPatchB, http.StatusOK)
	if patched.ConfigRevision != 2 || patched.DeployedRevision != 0 || !patched.HasPendingChanges {
		t.Fatalf("unexpected patched revision: %+v", patched)
	}

	recDelAOK := doJSONRequest(t, env.handler, http.MethodDelete, artifactsURL+"/"+artA.ID, workloadAPIKey, "")
	if recDelAOK.Code != http.StatusOK || !strings.Contains(recDelAOK.Body.String(), `"deleted":true`) {
		t.Fatalf("delete unreferenced artifact A = %d %s, want 200", recDelAOK.Code, recDelAOK.Body.String())
	}

	recDelB := doJSONRequest(t, env.handler, http.MethodDelete, artifactsURL+"/"+artB.ID, workloadAPIKey, "")
	inUseB := decodeAPIError(t, recDelB, http.StatusConflict, apperr.CodeArtifactInUse)
	if inUseB["artifact_id"] != artB.ID {
		t.Fatalf("details.artifact_id = %v, want %s", inUseB["artifact_id"], artB.ID)
	}

	// Deleting workload releases artifact B.
	recDelW := doJSONRequest(t, env.handler, http.MethodDelete, workloadsURL+"/"+w.ID, workloadAPIKey, "")
	if recDelW.Code != http.StatusOK {
		t.Fatalf("delete workload = %d %s, want 200", recDelW.Code, recDelW.Body.String())
	}
	recDelBOK := doJSONRequest(t, env.handler, http.MethodDelete, artifactsURL+"/"+artB.ID, workloadAPIKey, "")
	if recDelBOK.Code != http.StatusOK {
		t.Fatalf("delete artifact B after workload delete = %d %s, want 200", recDelBOK.Code, recDelBOK.Body.String())
	}
}

func TestWorkloads_PatchIncrementsConfigRevisionOnlyAndZeroRemoteCalls(t *testing.T) {
	t.Parallel()
	env := setupWorkloadTestEnv(t)

	srv := env.createServer(t, "Prod Node", "10.0.0.20")
	recCreate := doJSONRequest(t, env.handler, http.MethodPost, workloadsURL, workloadAPIKey, fmt.Sprintf(`{
		"server_id": %q,
		"slug": "web-api",
		"name": "Web API",
		"description": "v1",
		"type": "systemd_service",
		"env": {"PORT": "8080", "SECRET": "s1"},
		"spec": {"exec_start": "/usr/local/bin/web --port 8080"}
	}`, srv.ID))
	created := decodeWorkloadData(t, recCreate, http.StatusCreated)

	// Simulate that revision 1 has already been deployed so has_pending_changes is false before PATCH.
	if _, err := env.db.ExecContext(context.Background(), `
		UPDATE workloads SET deployed_revision = 1, observed_state = 'running' WHERE id = ?
	`, created.ID); err != nil {
		t.Fatalf("update deployed_revision failed: %v", err)
	}

	before := decodeWorkloadData(t, doJSONRequest(t, env.handler, http.MethodGet, workloadsURL+"/"+created.ID, workloadAPIKey, ""), http.StatusOK)
	if before.ConfigRevision != 1 || before.DeployedRevision != 1 || before.HasPendingChanges {
		t.Fatalf("before patch = %+v, want rev 1/1 pending=false", before)
	}

	// Partial PATCH: update name and env only; spec and description must be preserved.
	const secretEnvVal = "super-secret-env-value-do-not-log"
	recPatch := doJSONRequest(t, env.handler, http.MethodPatch, workloadsURL+"/"+created.ID, workloadAPIKey, fmt.Sprintf(`{
		"name": "Web API v2",
		"env": {"PORT": "9090", "API_TOKEN": %q}
	}`, secretEnvVal))
	after := decodeWorkloadData(t, recPatch, http.StatusOK)
	if after.ConfigRevision != 2 {
		t.Fatalf("config_revision = %d, want 2", after.ConfigRevision)
	}
	if after.DeployedRevision != 1 {
		t.Fatalf("deployed_revision = %d, want 1 (unchanged)", after.DeployedRevision)
	}
	if !after.HasPendingChanges {
		t.Fatal("has_pending_changes = false, want true")
	}
	if after.Name != "Web API v2" || after.Description != "v1" || after.Env["PORT"] != "9090" || after.Env["API_TOKEN"] != secretEnvVal || len(after.Env) != 2 {
		t.Fatalf("unexpected patched fields: %+v", after)
	}
	if strings.Contains(env.logs.String(), secretEnvVal) {
		t.Fatalf("logs leaked env secret value: %s", env.logs.String())
	}
	if env.exec.totalCalls() != 1 {
		t.Fatalf("remote executor calls = %d, want only the create check", env.exec.totalCalls())
	}

	// PATCH clearing env with {} must persist {} and serialize as {}.
	recClearEnv := doJSONRequest(t, env.handler, http.MethodPatch, workloadsURL+"/"+created.ID, workloadAPIKey, `{"env": {}}`)
	if !strings.Contains(recClearEnv.Body.String(), `"env":{}`) {
		t.Fatalf("cleared env body = %s, want \"env\":{}", recClearEnv.Body.String())
	}
	cleared := decodeWorkloadData(t, recClearEnv, http.StatusOK)
	if cleared.ConfigRevision != 3 || cleared.DeployedRevision != 1 || len(cleared.Env) != 0 {
		t.Fatalf("unexpected cleared workload: %+v", cleared)
	}

	// Immutable fields in PATCH must be rejected with 400 VALIDATION_ERROR.
	for _, body := range []string{
		`{"server_id": "other"}`,
		`{"slug": "new-slug"}`,
		`{"type": "binary"}`,
	} {
		rec := doJSONRequest(t, env.handler, http.MethodPatch, workloadsURL+"/"+created.ID, workloadAPIKey, body)
		decodeAPIError(t, rec, http.StatusBadRequest, apperr.CodeValidationError)
	}
	if env.exec.totalCalls() != 1 {
		t.Fatalf("remote executor calls after patches = %d, want only the create check", env.exec.totalCalls())
	}
}

func TestWorkloads_DeleteRestrictionsDraftDeployedForceLocalAndBusy(t *testing.T) {
	t.Parallel()
	env := setupWorkloadTestEnv(t)

	srv := env.createServer(t, "Delete Node", "10.0.0.30")
	createSvcWorkload := func(slug string) workload.Workload {
		rec := doJSONRequest(t, env.handler, http.MethodPost, workloadsURL, workloadAPIKey, fmt.Sprintf(`{
			"server_id": %q,
			"slug": %q,
			"name": %q,
			"type": "systemd_service",
			"spec": {"exec_start": "/bin/sleep 60"}
		}`, srv.ID, slug, "Svc "+slug))
		return decodeWorkloadData(t, rec, http.StatusCreated)
	}

	// 1. Draft workload deletes directly.
	draft := createSvcWorkload("draft-app")
	recDelDraft := doJSONRequest(t, env.handler, http.MethodDelete, workloadsURL+"/"+draft.ID, workloadAPIKey, "")
	if recDelDraft.Code != http.StatusOK || !strings.Contains(recDelDraft.Body.String(), `"deleted":true`) {
		t.Fatalf("delete draft = %d %s, want 200", recDelDraft.Code, recDelDraft.Body.String())
	}
	decodeAPIError(t, doJSONRequest(t, env.handler, http.MethodGet, workloadsURL+"/"+draft.ID, workloadAPIKey, ""), http.StatusNotFound, apperr.CodeNotFound)

	// 2. Deployed workload rejects direct DELETE and ?force_local=false, succeeds with ?force_local=true.
	deployed := createSvcWorkload("deployed-app")
	if _, err := env.db.ExecContext(context.Background(), `UPDATE workloads SET deployed_revision = 3 WHERE id = ?`, deployed.ID); err != nil {
		t.Fatalf("mark deployed_revision failed: %v", err)
	}

	for _, badQuery := range []string{"?force_local=yes", "?force_local=1", "?force_local=", "?force_local=true&force_local=false"} {
		recBad := doJSONRequest(t, env.handler, http.MethodDelete, workloadsURL+"/"+deployed.ID+badQuery, workloadAPIKey, "")
		decodeAPIError(t, recBad, http.StatusBadRequest, apperr.CodeValidationError)
	}

	recBlocked := doJSONRequest(t, env.handler, http.MethodDelete, workloadsURL+"/"+deployed.ID, workloadAPIKey, "")
	blockedDetails := decodeAPIError(t, recBlocked, http.StatusConflict, apperr.CodeWorkloadRemoteActive)
	if blockedDetails["workload_id"] != deployed.ID || blockedDetails["deployed_revision"] != float64(3) {
		t.Fatalf("WORKLOAD_REMOTE_ACTIVE details = %#v, want workload_id=%s deployed_revision=3", blockedDetails, deployed.ID)
	}

	recBlockedFalse := doJSONRequest(t, env.handler, http.MethodDelete, workloadsURL+"/"+deployed.ID+"?force_local=false", workloadAPIKey, "")
	decodeAPIError(t, recBlockedFalse, http.StatusConflict, apperr.CodeWorkloadRemoteActive)

	// 3. Active task hook blocks both normal DELETE and ?force_local=true with 409 WORKLOAD_BUSY.
	env.workloadSvc.SetActiveTaskCheck(func(_ context.Context, _ *sql.Tx, workloadID string) (string, error) {
		if workloadID == deployed.ID {
			return "task-active-99", nil
		}
		return "", nil
	})
	for _, suffix := range []string{"", "?force_local=true"} {
		recBusy := doJSONRequest(t, env.handler, http.MethodDelete, workloadsURL+"/"+deployed.ID+suffix, workloadAPIKey, "")
		busyDetails := decodeAPIError(t, recBusy, http.StatusConflict, apperr.CodeWorkloadBusy)
		if busyDetails["workload_id"] != deployed.ID || busyDetails["active_task_id"] != "task-active-99" {
			t.Fatalf("WORKLOAD_BUSY details = %#v, want workload_id=%s active_task_id=task-active-99", busyDetails, deployed.ID)
		}
	}

	// Clear active task and delete with ?force_local=true.
	env.workloadSvc.SetActiveTaskCheck(nil)
	recForce := doJSONRequest(t, env.handler, http.MethodDelete, workloadsURL+"/"+deployed.ID+"?force_local=true", workloadAPIKey, "")
	if recForce.Code != http.StatusOK || !strings.Contains(recForce.Body.String(), `"deleted":true`) {
		t.Fatalf("force_local delete = %d %s, want 200", recForce.Code, recForce.Body.String())
	}
	decodeAPIError(t, doJSONRequest(t, env.handler, http.MethodDelete, workloadsURL+"/nonexistent", workloadAPIKey, ""), http.StatusNotFound, apperr.CodeNotFound)
}

func TestWorkloads_OfflineServerObservedStateInListAndDetail(t *testing.T) {
	t.Parallel()
	env := setupWorkloadTestEnv(t)

	srv := env.createServer(t, "Offline Node", "10.0.0.40")
	recCreate := doJSONRequest(t, env.handler, http.MethodPost, workloadsURL, workloadAPIKey, fmt.Sprintf(`{
		"server_id": %q,
		"slug": "metrics-agent",
		"name": "Metrics Agent",
		"type": "systemd_service",
		"spec": {"exec_start": "/usr/local/bin/agent"}
	}`, srv.ID))
	w := decodeWorkloadData(t, recCreate, http.StatusCreated)

	// Mark workload running and server offline in DB.
	if _, err := env.db.ExecContext(context.Background(), `UPDATE workloads SET observed_state = 'running' WHERE id = ?`, w.ID); err != nil {
		t.Fatalf("update workload observed_state failed: %v", err)
	}
	if _, err := env.db.ExecContext(context.Background(), `UPDATE servers SET status = 'offline' WHERE id = ?`, srv.ID); err != nil {
		t.Fatalf("update server status failed: %v", err)
	}

	detail := decodeWorkloadData(t, doJSONRequest(t, env.handler, http.MethodGet, workloadsURL+"/"+w.ID, workloadAPIKey, ""), http.StatusOK)
	if detail.ObservedState != workload.ObservedStateServerOffline {
		t.Fatalf("detail observed_state = %q, want %q", detail.ObservedState, workload.ObservedStateServerOffline)
	}

	items, total := decodeWorkloadList(t, doJSONRequest(t, env.handler, http.MethodGet, workloadsURL+"?server_id="+srv.ID, workloadAPIKey, ""))
	if total != 1 || len(items) != 1 || items[0].ObservedState != workload.ObservedStateServerOffline {
		t.Fatalf("list observed_state = %+v, want server_offline", items)
	}

	patchedOffline := decodeWorkloadData(t, doJSONRequest(t, env.handler, http.MethodPatch, workloadsURL+"/"+w.ID, workloadAPIKey, `{"description":"patched while offline"}`), http.StatusOK)
	if patchedOffline.ObservedState != workload.ObservedStateServerOffline {
		t.Fatalf("patched observed_state while offline = %q, want server_offline", patchedOffline.ObservedState)
	}

	// When server comes back online, stored observed_state is shown again.
	if _, err := env.db.ExecContext(context.Background(), `UPDATE servers SET status = 'online' WHERE id = ?`, srv.ID); err != nil {
		t.Fatalf("restore server status failed: %v", err)
	}
	detailOnline := decodeWorkloadData(t, doJSONRequest(t, env.handler, http.MethodGet, workloadsURL+"/"+w.ID, workloadAPIKey, ""), http.StatusOK)
	if detailOnline.ObservedState != workload.ObservedStateRunning {
		t.Fatalf("detail observed_state after online = %q, want running", detailOnline.ObservedState)
	}
}

func TestWorkloads_ValidationErrorMatrix(t *testing.T) {
	t.Parallel()
	env := setupWorkloadTestEnv(t)

	srv := env.createServer(t, "Val Node", "10.0.0.50")
	art := env.uploadArtifact(t, "bin")

	cases := []struct {
		name string
		body string
	}{
		{"invalid slug uppercase", fmt.Sprintf(`{"server_id":%q,"slug":"BadSlug","name":"A","type":"systemd_service","spec":{"exec_start":"/bin/true"}}`, srv.ID)},
		{"invalid slug leading hyphen", fmt.Sprintf(`{"server_id":%q,"slug":"-bad","name":"A","type":"systemd_service","spec":{"exec_start":"/bin/true"}}`, srv.ID)},
		{"invalid slug too long", fmt.Sprintf(`{"server_id":%q,"slug":%q,"name":"A","type":"systemd_service","spec":{"exec_start":"/bin/true"}}`, srv.ID, strings.Repeat("a", 49))},
		{"empty name", fmt.Sprintf(`{"server_id":%q,"slug":"ok-1","name":"   ","type":"systemd_service","spec":{"exec_start":"/bin/true"}}`, srv.ID)},
		{"control char in name", fmt.Sprintf(`{"server_id":%q,"slug":"ok-2","name":"bad\nname","type":"systemd_service","spec":{"exec_start":"/bin/true"}}`, srv.ID)},
		{"unsupported unknown type", fmt.Sprintf(`{"server_id":%q,"slug":"ok-3","name":"A","type":"kubernetes","spec":{}}`, srv.ID)},
		{"docker_compose empty yaml", fmt.Sprintf(`{"server_id":%q,"slug":"ok-dc-1","name":"A","type":"docker_compose","spec":{"compose_yaml":"   "}}`, srv.ID)},
		{"docker_compose nul yaml", fmt.Sprintf(`{"server_id":%q,"slug":"ok-dc-2","name":"A","type":"docker_compose","spec":{"compose_yaml":"services:\u0000{}"}}`, srv.ID)},
		{"docker_compose invalid desired_state", fmt.Sprintf(`{"server_id":%q,"slug":"ok-dc-3","name":"A","type":"docker_compose","desired_state":"enabled","spec":{"compose_yaml":"services:{}"}}`, srv.ID)},
		{"docker_compose null pull_before_up", fmt.Sprintf(`{"server_id":%q,"slug":"ok-dc-4","name":"A","type":"docker_compose","spec":{"compose_yaml":"services:{}","pull_before_up":null}}`, srv.ID)},
		{"systemd_timer invalid desired_state", fmt.Sprintf(`{"server_id":%q,"slug":"ok-tm-1","name":"A","type":"systemd_timer","desired_state":"running","spec":{"exec_start":"/bin/true","schedule":"daily"}}`, srv.ID)},
		{"systemd_timer missing exec and script", fmt.Sprintf(`{"server_id":%q,"slug":"ok-tm-2","name":"A","type":"systemd_timer","spec":{"schedule":"daily"}}`, srv.ID)},
		{"systemd_timer invalid cron", fmt.Sprintf(`{"server_id":%q,"slug":"ok-tm-3","name":"A","type":"systemd_timer","spec":{"exec_start":"/bin/true","schedule_type":"cron","schedule":"*/0 * * * *"}}`, srv.ID)},
		{"systemd_timer schedule trailing backslash", fmt.Sprintf(`{"server_id":%q,"slug":"ok-tm-4","name":"A","type":"systemd_timer","spec":{"exec_start":"/bin/true","schedule":"daily \\"}}`, srv.ID)},
		{"systemd_timer null persistent", fmt.Sprintf(`{"server_id":%q,"slug":"ok-tm-5","name":"A","type":"systemd_timer","spec":{"exec_start":"/bin/true","schedule":"daily","persistent":null}}`, srv.ID)},
		{"invalid desired_state", fmt.Sprintf(`{"server_id":%q,"slug":"ok-4","name":"A","type":"systemd_service","desired_state":"enabled","spec":{"exec_start":"/bin/true"}}`, srv.ID)},
		{"invalid env key", fmt.Sprintf(`{"server_id":%q,"slug":"ok-5","name":"A","type":"systemd_service","env":{"1BAD":"x"},"spec":{"exec_start":"/bin/true"}}`, srv.ID)},
		{"invalid env value newline", fmt.Sprintf(`{"server_id":%q,"slug":"ok-6","name":"A","type":"systemd_service","env":{"OK":"a\nb"},"spec":{"exec_start":"/bin/true"}}`, srv.ID)},
		{"invalid env value nul", fmt.Sprintf(`{"server_id":%q,"slug":"ok-7","name":"A","type":"systemd_service","env":{"OK":"a\u0000b"},"spec":{"exec_start":"/bin/true"}}`, srv.ID)},
		{"unknown top-level field", fmt.Sprintf(`{"server_id":%q,"slug":"ok-8","name":"A","type":"systemd_service","spec":{"exec_start":"/bin/true"},"foo":"bar"}`, srv.ID)},
		{"unknown spec field", fmt.Sprintf(`{"server_id":%q,"slug":"ok-9","name":"A","type":"systemd_service","spec":{"exec_start":"/bin/true","bogus":1}}`, srv.ID)},
		{"blank exec_start", fmt.Sprintf(`{"server_id":%q,"slug":"ok-10","name":"A","type":"systemd_service","spec":{"exec_start":"   "}}`, srv.ID)},
		{"exec_start newline", fmt.Sprintf(`{"server_id":%q,"slug":"ok-11","name":"A","type":"systemd_service","spec":{"exec_start":"/bin/true\nUser=root"}}`, srv.ID)},
		{"extra_unit_options forbidden key", fmt.Sprintf(`{"server_id":%q,"slug":"ok-12","name":"A","type":"systemd_service","spec":{"exec_start":"/bin/true","extra_unit_options":{"EnvironmentFile":"/etc/shadow"}}}`, srv.ID)},
		{"relative working_dir", fmt.Sprintf(`{"server_id":%q,"slug":"ok-13","name":"A","type":"systemd_service","spec":{"exec_start":"/bin/true","working_dir":"relative/dir"}}`, srv.ID)},
		{"invalid run_user", fmt.Sprintf(`{"server_id":%q,"slug":"ok-14","name":"A","type":"systemd_service","spec":{"exec_start":"/bin/true","run_user":"root;id"}}`, srv.ID)},
		{"invalid restart_policy", fmt.Sprintf(`{"server_id":%q,"slug":"ok-15","name":"A","type":"systemd_service","spec":{"exec_start":"/bin/true","restart_policy":"whenever"}}`, srv.ID)},
		{"binary config_files leading slash", fmt.Sprintf(`{"server_id":%q,"slug":"ok-16","name":"A","type":"binary","spec":{"artifact_id":%q,"config_files":[{"path":"/etc/passwd","content":"x"}]}}`, srv.ID, art.ID)},
		{"binary config_files backslash", fmt.Sprintf(`{"server_id":%q,"slug":"ok-17","name":"A","type":"binary","spec":{"artifact_id":%q,"config_files":[{"path":"a\\b.conf","content":"x"}]}}`, srv.ID, art.ID)},
		{"binary config_files dotdot", fmt.Sprintf(`{"server_id":%q,"slug":"ok-18","name":"A","type":"binary","spec":{"artifact_id":%q,"config_files":[{"path":"sub/../a.conf","content":"x"}]}}`, srv.ID, art.ID)},
		{"binary config_files overwrite releases", fmt.Sprintf(`{"server_id":%q,"slug":"ok-19","name":"A","type":"binary","spec":{"artifact_id":%q,"config_files":[{"path":"releases","content":"x"}]}}`, srv.ID, art.ID)},
		{"binary config_files invalid mode", fmt.Sprintf(`{"server_id":%q,"slug":"ok-20","name":"A","type":"binary","spec":{"artifact_id":%q,"config_files":[{"path":"app.conf","content":"x","mode":"0888"}]}}`, srv.ID, art.ID)},
		{"uppercase ENV with null value", fmt.Sprintf(`{"server_id":%q,"slug":"ok-21","name":"A","type":"systemd_service","ENV":{"TOKEN":null},"spec":{"exec_start":"/bin/true"}}`, srv.ID)},
		{"uppercase EXTRA_UNIT_OPTIONS bypass", fmt.Sprintf(`{"server_id":%q,"slug":"ok-22","name":"A","type":"systemd_service","spec":{"exec_start":"/bin/true","EXTRA_UNIT_OPTIONS":{"ExecStart":"/bin/sh"}}}`, srv.ID)},
		{"uppercase SPEC", fmt.Sprintf(`{"server_id":%q,"slug":"ok-23","name":"A","type":"systemd_service","SPEC":{"exec_start":"/bin/true"}}`, srv.ID)},
		{"name trailing backslash", fmt.Sprintf(`{"server_id":%q,"slug":"ok-24","name":"Bad Name\\","type":"systemd_service","spec":{"exec_start":"/bin/true"}}`, srv.ID)},
		{"exec_start trailing backslash", fmt.Sprintf(`{"server_id":%q,"slug":"ok-25","name":"A","type":"systemd_service","spec":{"exec_start":"/bin/true \\"}}`, srv.ID)},
		{"extra_unit_options trailing backslash", fmt.Sprintf(`{"server_id":%q,"slug":"ok-26","name":"A","type":"systemd_service","spec":{"exec_start":"/bin/true","extra_unit_options":{"RestartSec":"5s\\"}}}`, srv.ID)},
		{"exec_start plus prefix", fmt.Sprintf(`{"server_id":%q,"slug":"ok-27","name":"A","type":"systemd_service","spec":{"exec_start":"+/bin/sh"}}`, srv.ID)},
		{"exec_start bang prefix", fmt.Sprintf(`{"server_id":%q,"slug":"ok-28","name":"A","type":"systemd_service","spec":{"exec_start":"!/bin/sh"}}`, srv.ID)},
		{"exec_start relative path", fmt.Sprintf(`{"server_id":%q,"slug":"ok-29","name":"A","type":"systemd_service","spec":{"exec_start":"relative/bin"}}`, srv.ID)},
		{"binary config_files prefix conflict file first", fmt.Sprintf(`{"server_id":%q,"slug":"ok-30","name":"A","type":"binary","spec":{"artifact_id":%q,"config_files":[{"path":"conf","content":"x"},{"path":"conf/app.yaml","content":"y"}]}}`, srv.ID, art.ID)},
		{"binary config_files prefix conflict dir first", fmt.Sprintf(`{"server_id":%q,"slug":"ok-31","name":"A","type":"binary","spec":{"artifact_id":%q,"config_files":[{"path":"conf/app.yaml","content":"y"},{"path":"conf","content":"x"}]}}`, srv.ID, art.ID)},
		{"binary config_files whitespace in path", fmt.Sprintf(`{"server_id":%q,"slug":"ok-32","name":"A","type":"binary","spec":{"artifact_id":%q,"config_files":[{"path":"conf/my app.yaml","content":"x"}]}}`, srv.ID, art.ID)},
		{"binary config_files shell metachar in path", fmt.Sprintf(`{"server_id":%q,"slug":"ok-33","name":"A","type":"binary","spec":{"artifact_id":%q,"config_files":[{"path":"conf/a;id.yaml","content":"x"}]}}`, srv.ID, art.ID)},
		{"null body", `null`},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rec := doJSONRequest(t, env.handler, http.MethodPost, workloadsURL, workloadAPIKey, tc.body)
			decodeAPIError(t, rec, http.StatusBadRequest, apperr.CodeValidationError)
		})
	}
}

func TestWorkloads_PatchValidationMatrixNotFoundAndNoSecretEcho(t *testing.T) {
	t.Parallel()
	env := setupWorkloadTestEnv(t)

	srv := env.createServer(t, "Patch Val Node", "10.0.0.60")
	art := env.uploadArtifact(t, "bin-patch")

	// PATCH nonexistent workload -> 404 NOT_FOUND.
	recNotFound := doJSONRequest(t, env.handler, http.MethodPatch, workloadsURL+"/missing-workload-id", workloadAPIKey, `{"name":"Ghost"}`)
	nfDetails := decodeAPIError(t, recNotFound, http.StatusNotFound, apperr.CodeNotFound)
	if nfDetails["resource"] != "workload" {
		t.Fatalf("404 details = %#v, want resource=workload", nfDetails)
	}

	// Create systemd_service and binary workloads for PATCH testing.
	svcWkl := decodeWorkloadData(t, doJSONRequest(t, env.handler, http.MethodPost, workloadsURL, workloadAPIKey, fmt.Sprintf(`{
		"server_id": %q,
		"slug": "patch-svc",
		"name": "Patch Svc",
		"type": "systemd_service",
		"spec": {"exec_start": "/usr/bin/demo"}
	}`, srv.ID)), http.StatusCreated)
	binWkl := decodeWorkloadData(t, doJSONRequest(t, env.handler, http.MethodPost, workloadsURL, workloadAPIKey, fmt.Sprintf(`{
		"server_id": %q,
		"slug": "patch-bin",
		"name": "Patch Bin",
		"type": "binary",
		"spec": {"artifact_id": %q}
	}`, srv.ID, art.ID)), http.StatusCreated)

	// Mark rev 1 deployed on svcWkl so we can assert empty PATCH does not trigger has_pending_changes.
	if _, err := env.db.ExecContext(context.Background(), `
		UPDATE workloads SET deployed_revision = 1, observed_state = 'running' WHERE id = ?
	`, svcWkl.ID); err != nil {
		t.Fatalf("update deployed_revision failed: %v", err)
	}

	// Empty PATCH {} must return 400 VALIDATION_ERROR with field=body, reason=empty_patch and keep revision unchanged.
	recEmpty := doJSONRequest(t, env.handler, http.MethodPatch, workloadsURL+"/"+svcWkl.ID, workloadAPIKey, `{}`)
	emptyDetails := decodeAPIError(t, recEmpty, http.StatusBadRequest, apperr.CodeValidationError)
	if emptyDetails["field"] != "body" || emptyDetails["reason"] != "empty_patch" {
		t.Fatalf("empty PATCH details = %#v, want field=body reason=empty_patch", emptyDetails)
	}

	patchSvcBadCases := []struct {
		name string
		body string
	}{
		{"null body", `null`},
		{"uppercase ENV null", `{"ENV":{"TOKEN":null}}`},
		{"uppercase SLUG", `{"SLUG":"renamed"}`},
		{"uppercase SPEC", `{"SPEC":{"exec_start":"/bin/true"}}`},
		{"null name", `{"name":null}`},
		{"blank name", `{"name":"   "}`},
		{"name trailing backslash", `{"name":"Svc \\"}`},
		{"invalid desired_state", `{"desired_state":"enabled"}`},
		{"uppercase EXTRA_UNIT_OPTIONS", `{"spec":{"exec_start":"/bin/true","EXTRA_UNIT_OPTIONS":{"ExecStart":"/bin/sh"}}}`},
		{"exec_start trailing backslash", `{"spec":{"exec_start":"/bin/true \\"}}`},
		{"exec_start plus prefix", `{"spec":{"exec_start":"+/bin/sh"}}`},
		{"exec_start bang prefix", `{"spec":{"exec_start":"!/bin/sh"}}`},
		{"extra_unit_options trailing backslash", `{"spec":{"exec_start":"/bin/true","extra_unit_options":{"RestartSec":"5s\\"}}}`},
	}

	for _, tc := range patchSvcBadCases {
		t.Run("patch-svc/"+tc.name, func(t *testing.T) {
			rec := doJSONRequest(t, env.handler, http.MethodPatch, workloadsURL+"/"+svcWkl.ID, workloadAPIKey, tc.body)
			decodeAPIError(t, rec, http.StatusBadRequest, apperr.CodeValidationError)
		})
	}

	// Verify revision and pending state on svcWkl were never mutated by invalid/empty PATCH calls.
	gotSvc := decodeWorkloadData(t, doJSONRequest(t, env.handler, http.MethodGet, workloadsURL+"/"+svcWkl.ID, workloadAPIKey, ""), http.StatusOK)
	if gotSvc.ConfigRevision != 1 || gotSvc.DeployedRevision != 1 || gotSvc.HasPendingChanges {
		t.Fatalf("svcWkl mutated after invalid patches: %+v", gotSvc)
	}

	patchBinBadCases := []struct {
		name string
		body string
	}{
		{"config_files prefix conflict", fmt.Sprintf(`{"spec":{"artifact_id":%q,"config_files":[{"path":"conf","content":"1"},{"path":"conf/app.yaml","content":"2"}]}}`, art.ID)},
		{"config_files whitespace path", fmt.Sprintf(`{"spec":{"artifact_id":%q,"config_files":[{"path":"conf/bad name.yaml","content":"1"}]}}`, art.ID)},
		{"config_files shell metachar path", fmt.Sprintf(`{"spec":{"artifact_id":%q,"config_files":[{"path":"conf/$(id).yaml","content":"1"}]}}`, art.ID)},
	}
	for _, tc := range patchBinBadCases {
		t.Run("patch-bin/"+tc.name, func(t *testing.T) {
			rec := doJSONRequest(t, env.handler, http.MethodPatch, workloadsURL+"/"+binWkl.ID, workloadAPIKey, tc.body)
			decodeAPIError(t, rec, http.StatusBadRequest, apperr.CodeValidationError)
		})
	}

	gotBin := decodeWorkloadData(t, doJSONRequest(t, env.handler, http.MethodGet, workloadsURL+"/"+binWkl.ID, workloadAPIKey, ""), http.StatusOK)
	if gotBin.ConfigRevision != 1 {
		t.Fatalf("binWkl config_revision = %d, want 1", gotBin.ConfigRevision)
	}

	// Env validation errors on both POST and PATCH must never echo sensitive values in HTTP response or logs.
	const envSecret = "SUPER_SENSITIVE_ENV_VAL_773311"
	recPostEnvErr := doJSONRequest(t, env.handler, http.MethodPost, workloadsURL, workloadAPIKey, fmt.Sprintf(`{
		"server_id": %q,
		"slug": "env-secret-post",
		"name": "Env Secret Post",
		"type": "systemd_service",
		"env": {"API_SECRET": %q},
		"spec": {"exec_start": "/bin/true"}
	}`, srv.ID, envSecret+"\nINJECT=1"))
	decodeAPIError(t, recPostEnvErr, http.StatusBadRequest, apperr.CodeValidationError)
	if strings.Contains(recPostEnvErr.Body.String(), envSecret) {
		t.Fatalf("POST env validation error echoed secret value: %s", recPostEnvErr.Body.String())
	}

	recPatchEnvErr := doJSONRequest(t, env.handler, http.MethodPatch, workloadsURL+"/"+svcWkl.ID, workloadAPIKey, fmt.Sprintf(`{
		"env": {"1BAD": %q}
	}`, envSecret))
	decodeAPIError(t, recPatchEnvErr, http.StatusBadRequest, apperr.CodeValidationError)
	if strings.Contains(recPatchEnvErr.Body.String(), envSecret) {
		t.Fatalf("PATCH env validation error echoed secret value: %s", recPatchEnvErr.Body.String())
	}
	if strings.Contains(env.logs.String(), envSecret) {
		t.Fatalf("logs echoed secret env value: %s", env.logs.String())
	}
}

func TestWorkloads_DockerComposeAndSystemdTimerCreateAndPatch(t *testing.T) {
	t.Parallel()
	env := setupWorkloadTestEnv(t)

	srv := env.createServer(t, "M4 Node", "10.0.0.70")

	// Create docker_compose with default desired_state="running" and pull_before_up=false.
	recCompose := doJSONRequest(t, env.handler, http.MethodPost, workloadsURL, workloadAPIKey, fmt.Sprintf(`{
		"server_id": %q,
		"slug": "compose-app",
		"name": "Compose App",
		"type": "docker_compose",
		"spec": {"compose_yaml": "services:\n  web:\n    image: nginx:alpine\n"}
	}`, srv.ID))
	composeWkl := decodeWorkloadData(t, recCompose, http.StatusCreated)
	if composeWkl.DesiredState != workload.DesiredStateRunning || composeWkl.ConfigRevision != 1 || composeWkl.DeployedRevision != 0 || !composeWkl.HasPendingChanges {
		t.Fatalf("unexpected compose create = %+v", composeWkl)
	}
	composeSpec, err := workload.DecodeDockerComposeSpec(composeWkl.Spec)
	if err != nil {
		t.Fatalf("DecodeDockerComposeSpec failed: %v", err)
	}
	if composeSpec.PullBeforeUp {
		t.Fatalf("default pull_before_up = true, want false")
	}

	// PATCH docker_compose spec increments config_revision while deployed_revision stays 0.
	recComposePatch := doJSONRequest(t, env.handler, http.MethodPatch, workloadsURL+"/"+composeWkl.ID, workloadAPIKey, `{
		"desired_state": "stopped",
		"spec": {"compose_yaml": "services:\n  web:\n    image: nginx:1.27\n", "pull_before_up": true}
	}`)
	composePatched := decodeWorkloadData(t, recComposePatch, http.StatusOK)
	if composePatched.DesiredState != workload.DesiredStateStopped || composePatched.ConfigRevision != 2 || composePatched.DeployedRevision != 0 || !composePatched.HasPendingChanges {
		t.Fatalf("unexpected compose patch = %+v", composePatched)
	}
	composePatchedSpec, err := workload.DecodeDockerComposeSpec(composePatched.Spec)
	if err != nil {
		t.Fatalf("DecodeDockerComposeSpec(patched) failed: %v", err)
	}
	if !composePatchedSpec.PullBeforeUp {
		t.Fatalf("patched pull_before_up = false, want true")
	}

	// Create systemd_timer with defaults desired_state="enabled", schedule_type="on_calendar", persistent=true.
	recTimer := doJSONRequest(t, env.handler, http.MethodPost, workloadsURL, workloadAPIKey, fmt.Sprintf(`{
		"server_id": %q,
		"slug": "nightly-backup",
		"name": "Nightly Backup",
		"type": "systemd_timer",
		"spec": {"script_content": "#!/bin/sh\necho ok\n", "schedule": "*-*-* 03:30:00"}
	}`, srv.ID))
	timerWkl := decodeWorkloadData(t, recTimer, http.StatusCreated)
	if timerWkl.DesiredState != workload.DesiredStateEnabled || timerWkl.ConfigRevision != 1 || timerWkl.DeployedRevision != 0 || !timerWkl.HasPendingChanges {
		t.Fatalf("unexpected timer create = %+v", timerWkl)
	}
	timerSpec, err := workload.DecodeSystemdTimerSpec(timerWkl.Spec)
	if err != nil {
		t.Fatalf("DecodeSystemdTimerSpec failed: %v", err)
	}
	if timerSpec.ScheduleType != workload.ScheduleTypeOnCalendar || !timerSpec.Persistent || timerSpec.Schedule != "*-*-* 03:30:00" {
		t.Fatalf("unexpected timer default spec = %+v", timerSpec)
	}

	// PATCH systemd_timer to cron + persistent=false + disabled; config_revision increments, deployed_revision stays 0.
	recTimerPatch := doJSONRequest(t, env.handler, http.MethodPatch, workloadsURL+"/"+timerWkl.ID, workloadAPIKey, `{
		"desired_state": "disabled",
		"spec": {
			"exec_start": "/usr/local/bin/backup",
			"schedule_type": "cron",
			"schedule": "15 4 1,15 * 1",
			"persistent": false
		}
	}`)
	timerPatched := decodeWorkloadData(t, recTimerPatch, http.StatusOK)
	if timerPatched.DesiredState != workload.DesiredStateDisabled || timerPatched.ConfigRevision != 2 || timerPatched.DeployedRevision != 0 || !timerPatched.HasPendingChanges {
		t.Fatalf("unexpected timer patch = %+v", timerPatched)
	}
	timerPatchedSpec, err := workload.DecodeSystemdTimerSpec(timerPatched.Spec)
	if err != nil {
		t.Fatalf("DecodeSystemdTimerSpec(patched) failed: %v", err)
	}
	if timerPatchedSpec.ScheduleType != workload.ScheduleTypeCron || timerPatchedSpec.Persistent || timerPatchedSpec.Schedule != "15 4 1,15 * 1" {
		t.Fatalf("unexpected timer patched spec = %+v", timerPatchedSpec)
	}

	// Invalid PATCHes for both types must be rejected with 400 VALIDATION_ERROR without bumping revision.
	decodeAPIError(t, doJSONRequest(t, env.handler, http.MethodPatch, workloadsURL+"/"+composeWkl.ID, workloadAPIKey, `{"desired_state":"enabled"}`), http.StatusBadRequest, apperr.CodeValidationError)
	decodeAPIError(t, doJSONRequest(t, env.handler, http.MethodPatch, workloadsURL+"/"+timerWkl.ID, workloadAPIKey, `{"desired_state":"running"}`), http.StatusBadRequest, apperr.CodeValidationError)
	decodeAPIError(t, doJSONRequest(t, env.handler, http.MethodPatch, workloadsURL+"/"+timerWkl.ID, workloadAPIKey, `{"spec":{"exec_start":"/bin/true","schedule_type":"cron","schedule":"60 * * * *"}}`), http.StatusBadRequest, apperr.CodeValidationError)

	// List filtering by type works for both new workload types.
	composeList, composeTotal := decodeWorkloadList(t, doJSONRequest(t, env.handler, http.MethodGet, workloadsURL+"?type=docker_compose", workloadAPIKey, ""))
	if composeTotal != 1 || len(composeList) != 1 || composeList[0].ID != composeWkl.ID {
		t.Fatalf("list type=docker_compose = %+v (total=%d), want [%s]", composeList, composeTotal, composeWkl.ID)
	}
	timerList, timerTotal := decodeWorkloadList(t, doJSONRequest(t, env.handler, http.MethodGet, workloadsURL+"?type=systemd_timer", workloadAPIKey, ""))
	if timerTotal != 1 || len(timerList) != 1 || timerList[0].ID != timerWkl.ID {
		t.Fatalf("list type=systemd_timer = %+v (total=%d), want [%s]", timerList, timerTotal, timerWkl.ID)
	}
	if composeList[0].ConfigRevision != 2 || timerList[0].ConfigRevision != 2 {
		t.Fatal("invalid PATCH advanced configuration revision")
	}
	if env.exec.totalCalls() != 4 {
		t.Fatalf("remote executor calls = %d, want four draft checks", env.exec.totalCalls())
	}
}
