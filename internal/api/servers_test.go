package api_test

import (
	"bytes"
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/kongshan4219/stackpier/internal/api"
	"github.com/kongshan4219/stackpier/internal/apperr"
	"github.com/kongshan4219/stackpier/internal/remote"
	"github.com/kongshan4219/stackpier/internal/server"
	"github.com/kongshan4219/stackpier/internal/store"
)

type apiMockExecutor struct {
	mu             sync.Mutex
	execFn         func(ctx context.Context, target remote.Target, cmd string) (remote.CommandResult, error)
	fetchHostKeyFn func(ctx context.Context, target remote.Target) (string, error)
	fetchCalls     int
}

func (m *apiMockExecutor) Exec(ctx context.Context, target remote.Target, cmd string) (remote.CommandResult, error) {
	m.mu.Lock()
	fn := m.execFn
	m.mu.Unlock()
	if fn != nil {
		return fn(ctx, target, cmd)
	}
	return remote.CommandResult{}, nil
}

func (m *apiMockExecutor) FetchHostKey(ctx context.Context, target remote.Target) (string, error) {
	m.mu.Lock()
	m.fetchCalls++
	fn := m.fetchHostKeyFn
	m.mu.Unlock()
	if fn != nil {
		return fn(ctx, target)
	}
	return "", nil
}

func (m *apiMockExecutor) setExec(fn func(ctx context.Context, target remote.Target, cmd string) (remote.CommandResult, error)) {
	m.mu.Lock()
	m.execFn = fn
	m.mu.Unlock()
}

func (m *apiMockExecutor) setFetchHostKey(fn func(ctx context.Context, target remote.Target) (string, error)) {
	m.mu.Lock()
	m.fetchHostKeyFn = fn
	m.mu.Unlock()
}

func (m *apiMockExecutor) getFetchCalls() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.fetchCalls
}

type apiSyncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *apiSyncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *apiSyncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

func doJSONRequest(t *testing.T, handler http.Handler, method, path, token, body string) *httptest.ResponseRecorder {
	t.Helper()
	var reader *strings.Reader
	if body != "" {
		reader = strings.NewReader(body)
	} else {
		reader = strings.NewReader("")
	}
	req := httptest.NewRequest(method, path, reader)
	if body != "" {
		req.Header.Set("Content-Type", "application/json")
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	return rec
}

func decodeAPIError(t *testing.T, rec *httptest.ResponseRecorder, wantStatus int, wantCode string) map[string]any {
	t.Helper()
	if rec.Code != wantStatus {
		t.Fatalf("status = %d, want %d (body=%s)", rec.Code, wantStatus, rec.Body.String())
	}
	assertJSONContentType(t, rec)

	var env struct {
		Error struct {
			Code    string         `json:"code"`
			Message string         `json:"message"`
			Details map[string]any `json:"details"`
		} `json:"error"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &env); err != nil {
		t.Fatalf("unmarshal error response: %v (body=%s)", err, rec.Body.String())
	}
	if env.Error.Code != wantCode {
		t.Fatalf("error.code = %q, want %q (body=%s)", env.Error.Code, wantCode, rec.Body.String())
	}
	if strings.TrimSpace(env.Error.Message) == "" {
		t.Fatalf("error.message must not be empty (body=%s)", rec.Body.String())
	}
	return env.Error.Details
}

func TestServerRoutes_FullLifecycleAndSecurityInvariants(t *testing.T) {
	t.Parallel()

	const (
		masterKey     = "api-integration-master-key-9921f0e8a7b6c5d4"
		wrongToken    = "api-integration-wrong-token-001122334455"
		sshSecret     = "super-secret-private-key-content-7741"
		sshPassphrase = "super-secret-passphrase-content-6632"
	)

	ctx := context.Background()
	dbPath := filepath.Join(t.TempDir(), "servers-api.db")
	db, err := store.Open(ctx, dbPath)
	if err != nil {
		t.Fatalf("store.Open failed: %v", err)
	}
	t.Cleanup(func() {
		_ = db.Close()
	})

	var logBuf apiSyncBuffer
	logger := slog.New(slog.NewTextHandler(&logBuf, nil))

	execMock := &apiMockExecutor{}
	repo := server.NewRepository(db)
	svc := server.NewService(repo, execMock, 30, 10, logger)

	router := api.NewRouter(masterKey, logger, func(mux *http.ServeMux) {
		api.RegisterServerRoutes(mux, svc)
	})

	// 1. Unauthenticated / wrong-token requests to /api/v1/servers must return 401 UNAUTHORIZED.
	rec := doJSONRequest(t, router, http.MethodGet, "/api/v1/servers", "", "")
	decodeAPIError(t, rec, http.StatusUnauthorized, apperr.CodeUnauthorized)

	rec = doJSONRequest(t, router, http.MethodGet, "/api/v1/servers", wrongToken, "")
	decodeAPIError(t, rec, http.StatusUnauthorized, apperr.CodeUnauthorized)

	// 2. Empty list returns 200 {"data":[],"meta":{"total":0}}.
	rec = doJSONRequest(t, router, http.MethodGet, "/api/v1/servers", masterKey, "")
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /api/v1/servers status = %d, want 200 (body=%s)", rec.Code, rec.Body.String())
	}
	var emptyList struct {
		Data []server.Server `json:"data"`
		Meta struct {
			Total int `json:"total"`
		} `json:"meta"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &emptyList); err != nil {
		t.Fatalf("unmarshal empty list: %v", err)
	}
	if emptyList.Data == nil || len(emptyList.Data) != 0 || emptyList.Meta.Total != 0 {
		t.Fatalf("unexpected empty list: %+v (raw=%s)", emptyList, rec.Body.String())
	}

	// 3. POST /api/v1/servers with illegal managed_root -> 400 VALIDATION_ERROR (SEC-02).
	rec = doJSONRequest(t, router, http.MethodPost, "/api/v1/servers", masterKey, `{
		"name": "bad-root",
		"host": "192.0.2.10",
		"username": "ops",
		"auth_type": "password",
		"ssh_secret": "pw",
		"managed_root": "/opt/sp;rm -rf /"
	}`)
	decodeAPIError(t, rec, http.StatusBadRequest, apperr.CodeValidationError)

	// Unknown JSON field must also be rejected with 400 VALIDATION_ERROR.
	rec = doJSONRequest(t, router, http.MethodPost, "/api/v1/servers", masterKey, `{
		"name": "bad-field",
		"host": "192.0.2.10",
		"username": "ops",
		"auth_type": "password",
		"ssh_secret": "pw",
		"unexpected_field": true
	}`)
	decodeAPIError(t, rec, http.StatusBadRequest, apperr.CodeValidationError)

	// 4. POST /api/v1/servers valid -> 201 Created, response contains plaintext ssh_secret & ssh_passphrase.
	createBody := `{
		"name": "edge-01",
		"host": "192.0.2.10",
		"port": 2222,
		"username": "deploy",
		"auth_type": "private_key",
		"ssh_secret": "` + sshSecret + `",
		"ssh_passphrase": "` + sshPassphrase + `",
		"use_sudo": true,
		"managed_root": "/opt/stackpier/"
	}`
	rec = doJSONRequest(t, router, http.MethodPost, "/api/v1/servers", masterKey, createBody)
	if rec.Code != http.StatusCreated {
		t.Fatalf("POST /api/v1/servers status = %d, want 201 (body=%s)", rec.Code, rec.Body.String())
	}
	assertJSONContentType(t, rec)

	var singleResp struct {
		Data server.Server `json:"data"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &singleResp); err != nil {
		t.Fatalf("unmarshal create response: %v (body=%s)", err, rec.Body.String())
	}
	srv := singleResp.Data
	if srv.ID == "" || srv.Name != "edge-01" || srv.Port != 2222 || srv.ManagedRoot != "/opt/stackpier" {
		t.Fatalf("unexpected created server: %+v", srv)
	}
	if srv.SSHSecret != sshSecret || srv.SSHPassphrase != sshPassphrase {
		t.Fatalf("create response did not return plaintext credentials: secret=%q passphrase=%q", srv.SSHSecret, srv.SSHPassphrase)
	}
	if !strings.HasSuffix(srv.CreatedAt, "+08:00") || !strings.HasSuffix(srv.UpdatedAt, "+08:00") {
		t.Fatalf("timestamps missing +08:00: created=%q updated=%q", srv.CreatedAt, srv.UpdatedAt)
	}

	// 5. GET /api/v1/servers -> 200 with meta.total=1 and plaintext credentials.
	rec = doJSONRequest(t, router, http.MethodGet, "/api/v1/servers", masterKey, "")
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /api/v1/servers status = %d, want 200", rec.Code)
	}
	var listResp struct {
		Data []server.Server `json:"data"`
		Meta struct {
			Total int `json:"total"`
		} `json:"meta"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &listResp); err != nil {
		t.Fatalf("unmarshal list response: %v", err)
	}
	if listResp.Meta.Total != 1 || len(listResp.Data) != 1 {
		t.Fatalf("list response count=%d total=%d, want 1", len(listResp.Data), listResp.Meta.Total)
	}
	if listResp.Data[0].SSHSecret != sshSecret || listResp.Data[0].SSHPassphrase != sshPassphrase {
		t.Fatalf("list response did not echo plaintext credentials")
	}

	// 6. GET /api/v1/servers/{id} -> 200 with plaintext credentials; missing ID -> 404 NOT_FOUND.
	rec = doJSONRequest(t, router, http.MethodGet, "/api/v1/servers/"+srv.ID, masterKey, "")
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /api/v1/servers/{id} status = %d, want 200", rec.Code)
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &singleResp); err != nil {
		t.Fatalf("unmarshal get response: %v", err)
	}
	if singleResp.Data.SSHSecret != sshSecret || singleResp.Data.SSHPassphrase != sshPassphrase {
		t.Fatalf("GET /{id} response did not echo plaintext credentials")
	}

	rec = doJSONRequest(t, router, http.MethodGet, "/api/v1/servers/nonexistent-id", masterKey, "")
	decodeAPIError(t, rec, http.StatusNotFound, apperr.CodeNotFound)

	// 7. POST /api/v1/servers/{id}/probe -> 200, learns first host key and updates host metadata & capabilities.
	execMock.setExec(func(cbCtx context.Context, target remote.Target, _ string) (remote.CommandResult, error) {
		if target.HostKeyFingerprint == "" && target.OnHostKeyLearned != nil {
			if err := target.OnHostKeyLearned(cbCtx, "SHA256:learned-1"); err != nil {
				return remote.CommandResult{}, err
			}
		}
		return remote.CommandResult{
			Stdout: "OS_PRETTY_NAME=Ubuntu 24.04 LTS\n" +
				"ARCH=x86_64\n" +
				"CPU_CORES=4\n" +
				"MEM_TOTAL_BYTES=8589934592\n" +
				"CAP_SUDO=true\n" +
				"CAP_SYSTEMD=true\n" +
				"CAP_DOCKER_COMPOSE=false\n",
			ExitCode: 0,
		}, nil
	})
	rec = doJSONRequest(t, router, http.MethodPost, "/api/v1/servers/"+srv.ID+"/probe", masterKey, "")
	if rec.Code != http.StatusOK {
		t.Fatalf("POST /probe status = %d, want 200 (body=%s)", rec.Code, rec.Body.String())
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &singleResp); err != nil {
		t.Fatalf("unmarshal probe response: %v", err)
	}
	if singleResp.Data.Status != server.StatusOnline ||
		singleResp.Data.HostKeyFingerprint != "SHA256:learned-1" ||
		singleResp.Data.OSInfo != "Ubuntu 24.04 LTS" ||
		!singleResp.Data.Capabilities.Sudo ||
		!singleResp.Data.Capabilities.Systemd ||
		singleResp.Data.Capabilities.DockerCompose {
		t.Fatalf("unexpected probe response data: %+v", singleResp.Data)
	}

	// 8. PATCH only name -> preserves ssh_secret, ssh_passphrase, host_key_fingerprint, and online status.
	rec = doJSONRequest(t, router, http.MethodPatch, "/api/v1/servers/"+srv.ID, masterKey, `{"name":"edge-01-prod"}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("PATCH name status = %d, want 200 (body=%s)", rec.Code, rec.Body.String())
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &singleResp); err != nil {
		t.Fatalf("unmarshal patch name response: %v", err)
	}
	if singleResp.Data.Name != "edge-01-prod" ||
		singleResp.Data.SSHSecret != sshSecret ||
		singleResp.Data.SSHPassphrase != sshPassphrase ||
		singleResp.Data.HostKeyFingerprint != "SHA256:learned-1" ||
		singleResp.Data.Status != server.StatusOnline {
		t.Fatalf("PATCH name did not preserve fields: %+v", singleResp.Data)
	}

	// 9. Probe with host key mismatch -> 409 SSH_HOSTKEY_MISMATCH with expected/observed fingerprints.
	execMock.setExec(func(_ context.Context, _ remote.Target, _ string) (remote.CommandResult, error) {
		return remote.CommandResult{}, &remote.HostKeyMismatchError{
			ExpectedFingerprint: "SHA256:learned-1",
			ObservedFingerprint: "SHA256:rotated-2",
		}
	})
	rec = doJSONRequest(t, router, http.MethodPost, "/api/v1/servers/"+srv.ID+"/probe", masterKey, "")
	mismatchDetails := decodeAPIError(t, rec, http.StatusConflict, apperr.CodeSSHHostKeyMismatch)
	if mismatchDetails["expected_fingerprint"] != "SHA256:learned-1" || mismatchDetails["observed_fingerprint"] != "SHA256:rotated-2" {
		t.Fatalf("mismatch details = %#v, want expected=SHA256:learned-1 observed=SHA256:rotated-2", mismatchDetails)
	}

	// 10. Probe timeout -> 504 SSH_TIMEOUT.
	execMock.setExec(func(_ context.Context, _ remote.Target, _ string) (remote.CommandResult, error) {
		return remote.CommandResult{}, &remote.TimeoutError{Message: "deadline exceeded"}
	})
	rec = doJSONRequest(t, router, http.MethodPost, "/api/v1/servers/"+srv.ID+"/probe", masterKey, "")
	decodeAPIError(t, rec, http.StatusGatewayTimeout, apperr.CodeSSHTimeout)

	// 11. Probe auth failure -> 502 SSH_AUTH_FAILED (must not leak secret into response or logs).
	execMock.setExec(func(_ context.Context, _ remote.Target, _ string) (remote.CommandResult, error) {
		return remote.CommandResult{}, &remote.AuthError{Message: "auth failed"}
	})
	rec = doJSONRequest(t, router, http.MethodPost, "/api/v1/servers/"+srv.ID+"/probe", masterKey, "")
	decodeAPIError(t, rec, http.StatusBadGateway, apperr.CodeSSHAuthFailed)

	// 12. POST /trust-host-key with confirm_change: false -> 400 VALIDATION_ERROR; FetchHostKey not called.
	execMock.setFetchHostKey(func(_ context.Context, _ remote.Target) (string, error) {
		return "SHA256:rotated-2", nil
	})
	rec = doJSONRequest(t, router, http.MethodPost, "/api/v1/servers/"+srv.ID+"/trust-host-key", masterKey, `{"confirm_change":false}`)
	decodeAPIError(t, rec, http.StatusBadRequest, apperr.CodeValidationError)
	if calls := execMock.getFetchCalls(); calls != 0 {
		t.Fatalf("FetchHostKey calls = %d, want 0", calls)
	}

	// 13. POST /trust-host-key with confirm_change: true -> 200 and updates fingerprint.
	rec = doJSONRequest(t, router, http.MethodPost, "/api/v1/servers/"+srv.ID+"/trust-host-key", masterKey, `{"confirm_change":true}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("POST /trust-host-key status = %d, want 200 (body=%s)", rec.Code, rec.Body.String())
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &singleResp); err != nil {
		t.Fatalf("unmarshal trust-host-key response: %v", err)
	}
	if singleResp.Data.HostKeyFingerprint != "SHA256:rotated-2" {
		t.Fatalf("trusted HostKeyFingerprint = %q, want %q", singleResp.Data.HostKeyFingerprint, "SHA256:rotated-2")
	}

	// 14. PATCH host -> clears host_key_fingerprint and resets status to unknown.
	rec = doJSONRequest(t, router, http.MethodPatch, "/api/v1/servers/"+srv.ID, masterKey, `{"host":"192.0.2.99"}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("PATCH host status = %d, want 200 (body=%s)", rec.Code, rec.Body.String())
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &singleResp); err != nil {
		t.Fatalf("unmarshal patch host response: %v", err)
	}
	if singleResp.Data.Host != "192.0.2.99" || singleResp.Data.HostKeyFingerprint != "" || singleResp.Data.Status != server.StatusUnknown {
		t.Fatalf("PATCH host did not reset fingerprint/status: %+v", singleResp.Data)
	}

	// 15. DELETE blocked by foreign key workload -> 409 SERVER_HAS_WORKLOADS.
	if _, err := db.ExecContext(ctx, `
		CREATE TABLE workloads (
			id        TEXT PRIMARY KEY,
			server_id TEXT NOT NULL REFERENCES servers(id) ON DELETE RESTRICT
		);
		INSERT INTO workloads (id, server_id) VALUES ('wl-1', ?);
	`, srv.ID); err != nil {
		t.Fatalf("seed workload FK failed: %v", err)
	}
	rec = doJSONRequest(t, router, http.MethodDelete, "/api/v1/servers/"+srv.ID, masterKey, "")
	fkDetails := decodeAPIError(t, rec, http.StatusConflict, apperr.CodeServerHasWorkloads)
	if fkDetails["server_id"] != srv.ID || fkDetails["workload_count"] != float64(1) {
		t.Fatalf("SERVER_HAS_WORKLOADS details = %#v, want server_id=%q workload_count=1", fkDetails, srv.ID)
	}

	// 16. After removing referencing workload, DELETE succeeds with 200 {"data":{"deleted":true}}.
	if _, err := db.ExecContext(ctx, `DELETE FROM workloads WHERE server_id = ?`, srv.ID); err != nil {
		t.Fatalf("clear workload FK failed: %v", err)
	}
	rec = doJSONRequest(t, router, http.MethodDelete, "/api/v1/servers/"+srv.ID, masterKey, "")
	if rec.Code != http.StatusOK {
		t.Fatalf("DELETE /api/v1/servers/{id} status = %d, want 200 (body=%s)", rec.Code, rec.Body.String())
	}
	var delResp struct {
		Data struct {
			Deleted bool `json:"deleted"`
		} `json:"data"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &delResp); err != nil {
		t.Fatalf("unmarshal delete response: %v (body=%s)", err, rec.Body.String())
	}
	if !delResp.Data.Deleted {
		t.Fatalf("delete response data.deleted = false, want true")
	}

	// 17. SEC-01: Captured runtime logs must never contain master_key, wrongToken, ssh_secret, or ssh_passphrase.
	logs := logBuf.String()
	for _, forbidden := range []string{masterKey, wrongToken, sshSecret, sshPassphrase} {
		if strings.Contains(logs, forbidden) {
			t.Fatalf("captured logs leaked secret %q:\n%s", forbidden, logs)
		}
	}
}
