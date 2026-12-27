package api_test

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/kongshan4219/stackpier/internal/api"
	"github.com/kongshan4219/stackpier/internal/apperr"
	"github.com/kongshan4219/stackpier/internal/remote"
	remotessh "github.com/kongshan4219/stackpier/internal/remote/ssh"
	"github.com/kongshan4219/stackpier/internal/server"
	"github.com/kongshan4219/stackpier/internal/store"
	gossh "golang.org/x/crypto/ssh"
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
	db, err := store.OpenM5Fixture(ctx, dbPath)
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
		"username": "root",
		"auth_type": "password",
		"ssh_secret": "pw",
		"managed_root": "/opt/sp;rm -rf /"
	}`)
	decodeAPIError(t, rec, http.StatusBadRequest, apperr.CodeValidationError)

	// Unknown JSON field must also be rejected with 400 VALIDATION_ERROR.
	rec = doJSONRequest(t, router, http.MethodPost, "/api/v1/servers", masterKey, `{
		"name": "bad-field",
		"host": "192.0.2.10",
		"username": "root",
		"auth_type": "password",
		"ssh_secret": "pw",
		"unexpected_field": true
	}`)
	decodeAPIError(t, rec, http.StatusBadRequest, apperr.CodeValidationError)

	assertNoCredentials := func(body string) {
		t.Helper()
		for _, forbidden := range []string{"ssh_secret", "ssh_passphrase", sshSecret, sshPassphrase} {
			if strings.Contains(body, forbidden) {
				t.Error("server response exposed an SSH credential field or value")
			}
		}
	}

	// 4. POST /api/v1/servers valid -> 201 Created, credentials are write-only.
	createBody := `{
		"name": "edge-01",
		"host": "192.0.2.10",
		"port": 2222,
		"username": "root",
		"auth_type": "private_key",
		"ssh_secret": "` + sshSecret + `",
		"ssh_passphrase": "` + sshPassphrase + `",
		"use_sudo": false,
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
	assertNoCredentials(rec.Body.String())
	if err := json.Unmarshal(rec.Body.Bytes(), &singleResp); err != nil {
		t.Fatalf("unmarshal create response: %v (body=%s)", err, rec.Body.String())
	}
	srv := singleResp.Data
	if srv.ID == "" || srv.Name != "edge-01" || srv.Port != 2222 || srv.ManagedRoot != "/opt/stackpier" {
		t.Fatalf("unexpected created server: %+v", srv)
	}
	if !strings.HasSuffix(srv.CreatedAt, "+08:00") || !strings.HasSuffix(srv.UpdatedAt, "+08:00") {
		t.Fatalf("timestamps missing +08:00: created=%q updated=%q", srv.CreatedAt, srv.UpdatedAt)
	}

	// 5. GET /api/v1/servers -> 200 with meta.total=1.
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
	assertNoCredentials(rec.Body.String())
	if err := json.Unmarshal(rec.Body.Bytes(), &listResp); err != nil {
		t.Fatalf("unmarshal list response: %v", err)
	}
	if listResp.Meta.Total != 1 || len(listResp.Data) != 1 {
		t.Fatalf("list response count=%d total=%d, want 1", len(listResp.Data), listResp.Meta.Total)
	}

	// 6. GET /api/v1/servers/{id} -> 200; missing ID -> 404 NOT_FOUND.
	rec = doJSONRequest(t, router, http.MethodGet, "/api/v1/servers/"+srv.ID, masterKey, "")
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /api/v1/servers/{id} status = %d, want 200", rec.Code)
	}
	assertNoCredentials(rec.Body.String())
	if err := json.Unmarshal(rec.Body.Bytes(), &singleResp); err != nil {
		t.Fatalf("unmarshal get response: %v", err)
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
	assertNoCredentials(rec.Body.String())
	if err := json.Unmarshal(rec.Body.Bytes(), &singleResp); err != nil {
		t.Fatalf("unmarshal probe response: %v", err)
	}
	if singleResp.Data.Status != server.StatusOnline ||
		singleResp.Data.HostKeyFingerprint != "SHA256:learned-1" ||
		singleResp.Data.OSInfo != "Ubuntu 24.04 LTS" ||
		!singleResp.Data.Capabilities.Systemd ||
		singleResp.Data.Capabilities.DockerCompose {
		t.Fatalf("unexpected probe response data: %+v", singleResp.Data)
	}

	// 8. PATCH only name -> preserves ssh_secret, ssh_passphrase, host_key_fingerprint, and online status.
	rec = doJSONRequest(t, router, http.MethodPatch, "/api/v1/servers/"+srv.ID, masterKey, `{"name":"edge-01-prod"}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("PATCH name status = %d, want 200 (body=%s)", rec.Code, rec.Body.String())
	}
	assertNoCredentials(rec.Body.String())
	if err := json.Unmarshal(rec.Body.Bytes(), &singleResp); err != nil {
		t.Fatalf("unmarshal patch name response: %v", err)
	}
	if singleResp.Data.Name != "edge-01-prod" ||
		singleResp.Data.HostKeyFingerprint != "SHA256:learned-1" ||
		singleResp.Data.Status != server.StatusOnline {
		t.Fatalf("PATCH name did not preserve fields: %+v", singleResp.Data)
	}

	stored, err := svc.Get(ctx, srv.ID)
	if err != nil || stored.SSHSecret != sshSecret || stored.SSHPassphrase != sshPassphrase {
		t.Fatal("name-only PATCH did not preserve stored credentials")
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
	assertNoCredentials(rec.Body.String())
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
	assertNoCredentials(rec.Body.String())
	if err := json.Unmarshal(rec.Body.Bytes(), &singleResp); err != nil {
		t.Fatalf("unmarshal patch host response: %v", err)
	}
	if singleResp.Data.Host != "192.0.2.99" || singleResp.Data.HostKeyFingerprint != "" || singleResp.Data.Status != server.StatusUnknown {
		t.Fatalf("PATCH host did not reset fingerprint/status: %+v", singleResp.Data)
	}

	// 15. DELETE blocked by foreign key workload -> 409 SERVER_HAS_WORKLOADS.
	if _, err := db.ExecContext(ctx, `
		INSERT INTO workloads (
			id, server_id, slug, name, type, spec_json, desired_state, created_at, updated_at
		) VALUES (
			'wl-1', ?, 'demo-svc', 'Demo Service', 'systemd_service',
			'{"exec_start":"/bin/true","restart_policy":"on-failure"}', 'running',
			'2026-12-01T12:00:00+08:00', '2026-12-01T12:00:00+08:00'
		);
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

func TestServerRoutes_RejectsNullJSONPayloadsAndFields(t *testing.T) {
	t.Parallel()

	const masterKey = "null-check-master-key-0123456789abcdef"

	ctx := context.Background()
	dbPath := filepath.Join(t.TempDir(), "null-check.db")
	db, err := store.OpenM5Fixture(ctx, dbPath)
	if err != nil {
		t.Fatalf("store.Open failed: %v", err)
	}
	t.Cleanup(func() {
		_ = db.Close()
	})

	svc := server.NewService(server.NewRepository(db), &apiMockExecutor{}, 30, 10, nil)
	router := api.NewRouter(masterKey, nil, func(mux *http.ServeMux) {
		api.RegisterServerRoutes(mux, svc)
	})

	// Seed one valid server for PATCH / trust-host-key checks.
	rec := doJSONRequest(t, router, http.MethodPost, "/api/v1/servers", masterKey, `{
		"name": "valid",
		"host": "192.0.2.30",
		"username": "root",
		"auth_type": "password",
		"ssh_secret": "pw",
		"ssh_passphrase": "keep-me"
	}`)
	if rec.Code != http.StatusCreated {
		t.Fatalf("seed server status = %d, want 201 (body=%s)", rec.Code, rec.Body.String())
	}
	var created struct {
		Data server.Server `json:"data"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &created); err != nil {
		t.Fatalf("unmarshal created server: %v", err)
	}
	srvID := created.Data.ID

	invalidNullCases := []struct {
		name   string
		method string
		path   string
		body   string
	}{
		{name: "POST top-level null", method: http.MethodPost, path: "/api/v1/servers", body: `null`},
		{name: "POST null managed_root", method: http.MethodPost, path: "/api/v1/servers", body: `{"name":"s","host":"10.0.0.1","username":"root","auth_type":"password","ssh_secret":"pw","managed_root":null}`},
		{name: "POST null port", method: http.MethodPost, path: "/api/v1/servers", body: `{"name":"s","host":"10.0.0.1","username":"root","auth_type":"password","ssh_secret":"pw","port":null}`},
		{name: "POST null monitor_interval_sec", method: http.MethodPost, path: "/api/v1/servers", body: `{"name":"s","host":"10.0.0.1","username":"root","auth_type":"password","ssh_secret":"pw","monitor_interval_sec":null}`},
		{name: "POST null use_sudo", method: http.MethodPost, path: "/api/v1/servers", body: `{"name":"s","host":"10.0.0.1","username":"root","auth_type":"password","ssh_secret":"pw","use_sudo":null}`},
		{name: "PATCH top-level null", method: http.MethodPatch, path: "/api/v1/servers/" + srvID, body: `null`},
		{name: "PATCH null ssh_passphrase", method: http.MethodPatch, path: "/api/v1/servers/" + srvID, body: `{"ssh_passphrase":null}`},
		{name: "PATCH null managed_root", method: http.MethodPatch, path: "/api/v1/servers/" + srvID, body: `{"managed_root":null}`},
		{name: "PATCH null port", method: http.MethodPatch, path: "/api/v1/servers/" + srvID, body: `{"port":null}`},
		{name: "trust-host-key top-level null", method: http.MethodPost, path: "/api/v1/servers/" + srvID + "/trust-host-key", body: `null`},
		{name: "trust-host-key null confirm_change", method: http.MethodPost, path: "/api/v1/servers/" + srvID + "/trust-host-key", body: `{"confirm_change":null}`},
	}

	for _, tc := range invalidNullCases {
		t.Run(tc.name, func(t *testing.T) {
			resp := doJSONRequest(t, router, tc.method, tc.path, masterKey, tc.body)
			decodeAPIError(t, resp, http.StatusBadRequest, apperr.CodeValidationError)
		})
	}
}

func TestServerRoutes_RealSSHServerHostKeyLifecycle(t *testing.T) {
	t.Parallel()

	const (
		masterKey = "e2e-ssh-master-key-0123456789abcdef"
		sshUser   = "root"
		sshPass   = "e2e-real-ssh-password-8821"
	)

	genSigner := func() gossh.Signer {
		t.Helper()
		_, priv, err := ed25519.GenerateKey(rand.Reader)
		if err != nil {
			t.Fatalf("generate ed25519 key: %v", err)
		}
		signer, err := gossh.NewSignerFromKey(priv)
		if err != nil {
			t.Fatalf("new signer: %v", err)
		}
		return signer
	}

	var (
		mu          sync.Mutex
		hostSigner  = genSigner()
		activeConns = make(map[net.Conn]struct{})
		srvClosed   bool
		wg          sync.WaitGroup
	)
	closeActiveConns := func() {
		mu.Lock()
		conns := make([]net.Conn, 0, len(activeConns))
		for c := range activeConns {
			conns = append(conns, c)
		}
		mu.Unlock()
		for _, c := range conns {
			_ = c.Close()
		}
	}
	firstFP := gossh.FingerprintSHA256(hostSigner.PublicKey())
	pauseNextSession := make(chan chan struct{}, 1)

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen tcp: %v", err)
	}
	host, portStr, err := net.SplitHostPort(ln.Addr().String())
	if err != nil {
		_ = ln.Close()
		t.Fatalf("split host port: %v", err)
	}
	port, err := strconv.Atoi(portStr)
	if err != nil {
		_ = ln.Close()
		t.Fatalf("atoi port: %v", err)
	}

	wg.Add(1)
	go func() {
		defer wg.Done()
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			mu.Lock()
			if srvClosed {
				mu.Unlock()
				_ = conn.Close()
				return
			}
			activeConns[conn] = struct{}{}
			mu.Unlock()

			wg.Add(1)
			go func(c net.Conn) {
				defer wg.Done()
				defer func() {
					mu.Lock()
					delete(activeConns, c)
					mu.Unlock()
					_ = c.Close()
				}()

				mu.Lock()
				signer := hostSigner
				mu.Unlock()

				cfg := &gossh.ServerConfig{
					PasswordCallback: func(meta gossh.ConnMetadata, pass []byte) (*gossh.Permissions, error) {
						if meta.User() == sshUser && string(pass) == sshPass {
							return &gossh.Permissions{}, nil
						}
						return nil, errors.New("bad password")
					},
				}
				cfg.AddHostKey(signer)

				sshConn, chans, reqs, err := gossh.NewServerConn(c, cfg)
				if err != nil {
					return
				}
				defer func() { _ = sshConn.Close() }()
				go gossh.DiscardRequests(reqs)

				for newCh := range chans {
					if newCh.ChannelType() != "session" {
						_ = newCh.Reject(gossh.UnknownChannelType, "unsupported")
						continue
					}
					select {
					case resume := <-pauseNextSession:
						<-resume
					default:
					}
					ch, chReqs, err := newCh.Accept()
					if err != nil {
						return
					}
					wg.Add(1)
					go func() {
						defer wg.Done()
						defer func() { _ = ch.Close() }()
						for req := range chReqs {
							if req.Type != "exec" {
								if req.WantReply {
									_ = req.Reply(false, nil)
								}
								continue
							}
							if req.WantReply {
								_ = req.Reply(true, nil)
							}
							var p struct{ Command string }
							_ = gossh.Unmarshal(req.Payload, &p)
							if p.Command == "LC_ALL=C id -u" {
								_, _ = io.WriteString(ch, "0\n")
								_, _ = ch.SendRequest("exit-status", false, gossh.Marshal(struct{ Status uint32 }{0}))
								return
							}
							_, _ = io.WriteString(ch, "OS_PRETTY_NAME=Ubuntu 24.04 LTS\nARCH=x86_64\nCPU_CORES=4\nMEM_TOTAL_BYTES=8589934592\nCAP_SUDO=true\nCAP_SYSTEMD=true\nCAP_DOCKER_COMPOSE=true\n")
							_, _ = ch.SendRequest("exit-status", false, gossh.Marshal(struct{ Status uint32 }{Status: 0}))
							return
						}
					}()
				}
			}(conn)
		}
	}()
	t.Cleanup(func() {
		mu.Lock()
		srvClosed = true
		mu.Unlock()
		_ = ln.Close()
		closeActiveConns()
		wg.Wait()
	})

	ctx := context.Background()
	db, err := store.OpenM5Fixture(ctx, filepath.Join(t.TempDir(), "e2e-ssh.db"))
	if err != nil {
		t.Fatalf("store.Open failed: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })

	var logBuf apiSyncBuffer
	logger := slog.New(slog.NewTextHandler(&logBuf, nil))
	sshClient := remotessh.NewClient()
	t.Cleanup(func() { _ = sshClient.Close() })
	svc := server.NewService(server.NewRepository(db), sshClient, 30, 5, logger)
	router := api.NewRouter(masterKey, logger, func(mux *http.ServeMux) {
		api.RegisterServerRoutes(mux, svc)
	})

	// 1. Create server pointing to in-process real SSH server.
	createBody := fmt.Sprintf(`{"name":"real-ssh","host":%q,"port":%d,"username":%q,"auth_type":"password","ssh_secret":%q}`, host, port, sshUser, sshPass)
	rec := doJSONRequest(t, router, http.MethodPost, "/api/v1/servers", masterKey, createBody)
	if rec.Code != http.StatusCreated {
		t.Fatalf("POST /servers status = %d, want 201 (body=%s)", rec.Code, rec.Body.String())
	}
	var resp struct {
		Data server.Server `json:"data"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("unmarshal create: %v", err)
	}
	srvID := resp.Data.ID

	// 2. First probe auto-trusts & persists firstFP.
	rec = doJSONRequest(t, router, http.MethodPost, "/api/v1/servers/"+srvID+"/probe", masterKey, "")
	if rec.Code != http.StatusOK {
		t.Fatalf("first probe status = %d, want 200 (body=%s)", rec.Code, rec.Body.String())
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("unmarshal first probe: %v", err)
	}
	if resp.Data.HostKeyFingerprint != firstFP || resp.Data.Status != server.StatusOnline {
		t.Fatalf("first probe = {fp:%q status:%q}, want fp=%q status=online", resp.Data.HostKeyFingerprint, resp.Data.Status, firstFP)
	}

	// 3. Second probe verifies persisted firstFP and succeeds.
	rec = doJSONRequest(t, router, http.MethodPost, "/api/v1/servers/"+srvID+"/probe", masterKey, "")
	if rec.Code != http.StatusOK {
		t.Fatalf("second probe status = %d, want 200 (body=%s)", rec.Code, rec.Body.String())
	}

	t.Run("probe deadline during session open", func(t *testing.T) {
		resume := make(chan struct{})
		defer close(resume)
		pauseNextSession <- resume

		ctx, cancel := context.WithTimeout(t.Context(), 80*time.Millisecond)
		defer cancel()
		req := httptest.NewRequestWithContext(ctx, http.MethodPost, "/api/v1/servers/"+srvID+"/probe", nil)
		req.Header.Set("Authorization", "Bearer "+masterKey)
		rec := httptest.NewRecorder()
		start := time.Now()
		router.ServeHTTP(rec, req)
		elapsed := time.Since(start)
		decodeAPIError(t, rec, http.StatusGatewayTimeout, apperr.CodeSSHTimeout)
		if len(pauseNextSession) != 0 {
			t.Fatal("probe timed out before the SSH server received the session request")
		}
		if elapsed >= 200*time.Millisecond {
			t.Fatalf("probe returned 504 after %v with an 80ms deadline", elapsed)
		}
		until := time.Now().Add(time.Second)
		for {
			stored, err := svc.Get(t.Context(), srvID)
			if err != nil {
				t.Fatal(err)
			}
			if stored.Status == server.StatusOffline && strings.Contains(stored.LastError, "timed out") {
				break
			}
			if time.Now().After(until) {
				t.Fatalf("504 left SQLite status %q", stored.Status)
			}
			time.Sleep(5 * time.Millisecond)
		}
	})

	// 4. Rotate SSH server host key (closing active connections like sshd restart/reinstall)
	// -> probe must redial and fail with 409 SSH_HOSTKEY_MISMATCH.
	rotatedSigner := genSigner()
	secondFP := gossh.FingerprintSHA256(rotatedSigner.PublicKey())
	mu.Lock()
	hostSigner = rotatedSigner
	mu.Unlock()
	closeActiveConns()

	rec = doJSONRequest(t, router, http.MethodPost, "/api/v1/servers/"+srvID+"/probe", masterKey, "")
	details := decodeAPIError(t, rec, http.StatusConflict, apperr.CodeSSHHostKeyMismatch)
	if details["expected_fingerprint"] != firstFP || details["observed_fingerprint"] != secondFP {
		t.Fatalf("mismatch details = %#v, want expected=%q observed=%q", details, firstFP, secondFP)
	}

	// 5. trust-host-key with confirm_change: false -> 400 VALIDATION_ERROR.
	rec = doJSONRequest(t, router, http.MethodPost, "/api/v1/servers/"+srvID+"/trust-host-key", masterKey, `{"confirm_change":false}`)
	decodeAPIError(t, rec, http.StatusBadRequest, apperr.CodeValidationError)

	// Declining the change must leave firstFP pinned on the next handshake.
	rec = doJSONRequest(t, router, http.MethodPost, "/api/v1/servers/"+srvID+"/probe", masterKey, "")
	details = decodeAPIError(t, rec, http.StatusConflict, apperr.CodeSSHHostKeyMismatch)
	if details["expected_fingerprint"] != firstFP || details["observed_fingerprint"] != secondFP {
		t.Fatalf("probe after declined trust: details = %#v", details)
	}

	// 6. Change the key again before confirmation. Trust must fetch the current key,
	// not save the fingerprint previously reported by the mismatch response.
	currentSigner := genSigner()
	currentFP := gossh.FingerprintSHA256(currentSigner.PublicKey())
	mu.Lock()
	hostSigner = currentSigner
	mu.Unlock()
	rec = doJSONRequest(t, router, http.MethodPost, "/api/v1/servers/"+srvID+"/trust-host-key", masterKey, `{"confirm_change":true}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("trust-host-key(true) status = %d, want 200 (body=%s)", rec.Code, rec.Body.String())
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("unmarshal trust-host-key: %v", err)
	}
	if resp.Data.HostKeyFingerprint != currentFP {
		t.Fatalf("trusted fingerprint = %q, want current key %q", resp.Data.HostKeyFingerprint, currentFP)
	}

	// Read independently before probing: a missing pin could otherwise be silently
	// relearned on the recovery probe, making that probe a false positive.
	stored, err := svc.Get(t.Context(), srvID)
	if err != nil || stored.HostKeyFingerprint != currentFP {
		t.Fatalf("persisted fingerprint before recovery = %q, err=%v; want %q", stored.HostKeyFingerprint, err, currentFP)
	}

	// 7. Subsequent probe succeeds and restores online status.
	resp.Data = server.Server{}
	rec = doJSONRequest(t, router, http.MethodPost, "/api/v1/servers/"+srvID+"/probe", masterKey, "")
	if rec.Code != http.StatusOK {
		t.Fatalf("probe after trust-host-key status = %d, want 200 (body=%s)", rec.Code, rec.Body.String())
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("unmarshal recovered probe: %v", err)
	}
	if resp.Data.Status != server.StatusOnline || resp.Data.HostKeyFingerprint != currentFP {
		t.Fatalf("recovered probe = {status:%q fp:%q}, want online & %q", resp.Data.Status, resp.Data.HostKeyFingerprint, currentFP)
	}

	// SEC-01 check on logs.
	logs := logBuf.String()
	if strings.Contains(logs, masterKey) || strings.Contains(logs, sshPass) {
		t.Fatalf("e2e logs leaked secret:\n%s", logs)
	}
}
