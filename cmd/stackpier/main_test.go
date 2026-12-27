package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gofrs/flock"
	"github.com/kongshan4219/stackpier/internal/store"
)

const (
	wantContentTypeJSON  = "application/json; charset=utf-8"
	wantUnauthorizedCode = "UNAUTHORIZED"
)

var lowerHex64Pattern = regexp.MustCompile(`^[0-9a-f]{64}$`)

type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

func startRunForTest(t *testing.T, ctx context.Context, opts runOptions, logger *slog.Logger) (string, <-chan error) {
	t.Helper()

	addrCh := make(chan string, 1)
	prevOnListen := opts.onListen
	opts.onListen = func(addr string) {
		if prevOnListen != nil {
			prevOnListen(addr)
		}
		select {
		case addrCh <- addr:
		default:
		}
	}

	errCh := make(chan error, 1)
	go func() {
		errCh <- run(ctx, opts, logger)
	}()

	select {
	case addr := <-addrCh:
		return addr, errCh
	case err := <-errCh:
		t.Fatalf("run exited before listening: %v", err)
		return "", errCh
	case <-time.After(10 * time.Second):
		t.Fatal("timed out waiting for server to start listening")
		return "", errCh
	}
}

func waitRunExit(t *testing.T, errCh <-chan error) error {
	t.Helper()

	select {
	case err := <-errCh:
		return err
	case <-time.After(10 * time.Second):
		t.Fatal("timed out waiting for run to exit gracefully")
		return nil
	}
}

func doHTTPRequest(t *testing.T, client *http.Client, method, url, bearerToken string) (int, string, []byte) {
	t.Helper()
	return doHTTPJSONRequest(t, client, method, url, bearerToken, "")
}

func doHTTPJSONRequest(t *testing.T, client *http.Client, method, url, bearerToken, jsonBody string) (int, string, []byte) {
	t.Helper()

	var bodyReader io.Reader
	if jsonBody != "" {
		bodyReader = strings.NewReader(jsonBody)
	}
	req, err := http.NewRequest(method, url, bodyReader)
	if err != nil {
		t.Fatalf("http.NewRequest(%s, %q): %v", method, url, err)
	}
	if jsonBody != "" {
		req.Header.Set("Content-Type", "application/json")
	}
	if bearerToken != "" {
		req.Header.Set("Authorization", "Bearer "+bearerToken)
	}

	resp, err := client.Do(req)
	if err != nil {
		t.Fatalf("HTTP %s %s failed: %v", method, url, err)
	}
	defer func() {
		_ = resp.Body.Close()
	}()

	if strings.HasSuffix(url, "/api/v1/servers") && resp.Header.Get("Cache-Control") != "no-store" {
		t.Error("server list may be cached")
	}
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("read response body for %s %s: %v", method, url, err)
	}
	return resp.StatusCode, resp.Header.Get("Content-Type"), body
}

func assertUnauthorizedResponse(t *testing.T, status int, contentType string, body []byte, forbiddenSecrets ...string) {
	t.Helper()

	if status != http.StatusUnauthorized {
		t.Fatalf("status = %d, want %d (body=%s)", status, http.StatusUnauthorized, string(body))
	}
	if contentType != wantContentTypeJSON {
		t.Fatalf("Content-Type = %q, want %q", contentType, wantContentTypeJSON)
	}

	rawBody := string(body)
	for _, secret := range forbiddenSecrets {
		if secret != "" && strings.Contains(rawBody, secret) {
			t.Fatalf("unauthorized response leaked secret %q: %s", secret, rawBody)
		}
	}

	var env struct {
		Error struct {
			Code    string `json:"code"`
			Message string `json:"message"`
		} `json:"error"`
	}
	if err := json.Unmarshal(body, &env); err != nil {
		t.Fatalf("unmarshal 401 response: %v (body=%s)", err, rawBody)
	}
	if env.Error.Code != wantUnauthorizedCode {
		t.Fatalf("error.code = %q, want %q", env.Error.Code, wantUnauthorizedCode)
	}
	if strings.TrimSpace(env.Error.Message) == "" {
		t.Fatalf("error.message must not be empty")
	}
}

func assertLogContainsPath(t *testing.T, logs, path string) {
	t.Helper()

	if !strings.Contains(logs, path) && !strings.Contains(logs, strconv.Quote(path)) {
		t.Fatalf("logs do not contain config path %q:\n%s", path, logs)
	}
}

func assertNoSecrets(t *testing.T, label, content string, secrets ...string) {
	t.Helper()

	for _, secret := range secrets {
		if secret != "" && strings.Contains(content, secret) {
			t.Fatalf("%s leaked secret %q:\n%s", label, secret, content)
		}
	}
}

func readSyncedMasterKey(t *testing.T, dbPath string) string {
	t.Helper()

	ctx := context.Background()
	db, err := store.Open(ctx, dbPath)
	if err != nil {
		t.Fatalf("store.Open(%q) failed: %v", dbPath, err)
	}
	defer func() {
		if closeErr := db.Close(); closeErr != nil {
			t.Errorf("db.Close() failed: %v", closeErr)
		}
	}()

	got, err := store.GetSetting(ctx, db, store.SettingKeyMasterKey)
	if err != nil {
		t.Fatalf("store.GetSetting(%q) failed: %v", store.SettingKeyMasterKey, err)
	}
	return got
}

type deadlineRecorder struct {
	*httptest.ResponseRecorder
	deadlines []time.Time
}

func (w *deadlineRecorder) SetReadDeadline(at time.Time) error {
	w.deadlines = append(w.deadlines, at)
	return nil
}

func TestUploadDeadlineProgress(t *testing.T) {
	for _, size := range []int{64, 2 << 20} {
		w := &deadlineRecorder{ResponseRecorder: httptest.NewRecorder()}
		req := httptest.NewRequest("PUT", "/api/v1/backup-imports/id/files/0", strings.NewReader(strings.Repeat("a", size)))
		start := time.Now()
		secureHTTP(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if n, err := io.Copy(io.Discard, r.Body); err != nil || n != int64(size) {
				t.Fatalf("read %d: %v", n, err)
			}
		})).ServeHTTP(w, req)
		if len(w.deadlines) != size>>20 {
			t.Fatalf("unexpected deadline renewals: %v", w.deadlines)
		}
		for _, at := range w.deadlines {
			if at.Before(start.Add(bodyReadTimeout)) {
				t.Fatal("premature deadline")
			}
		}
	}
}

func TestRun_AutoCreatesConfigSyncsMasterKeyAndShutsDownGracefully(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "config.json")
	dataDir := filepath.Join(dir, "data")
	dbPath := filepath.Join(dataDir, "stackpier.db")
	wrongToken := "wrong-smoke-token-never-log-7f3a9c"

	// --- First boot: missing config.json, auto-created directly by run() ---
	var logBuf1 syncBuffer
	logger1 := slog.New(slog.NewTextHandler(&logBuf1, nil))
	ctx1, cancel1 := context.WithCancel(context.Background())
	defer cancel1()

	addr1, errCh1 := startRunForTest(t, ctx1, runOptions{
		configPath:         cfgPath,
		listenAddrOverride: "127.0.0.1:0",
	}, logger1)

	rawCfgBytes, err := os.ReadFile(cfgPath)
	if err != nil {
		t.Fatalf("expected auto-created config.json at %q: %v", cfgPath, err)
	}
	var diskCfg map[string]any
	if err := json.Unmarshal(rawCfgBytes, &diskCfg); err != nil {
		t.Fatalf("unmarshal auto-created config.json: %v", err)
	}
	firstMasterKey, ok := diskCfg["master_key"].(string)
	if !ok || !lowerHex64Pattern.MatchString(firstMasterKey) {
		t.Fatalf("auto-created master_key = %q, want 64-char lowercase hex", firstMasterKey)
	}

	dataInfo, err := os.Stat(dataDir)
	if err != nil {
		t.Fatalf("expected data_dir %q to be created on demand: %v", dataDir, err)
	}
	if !dataInfo.IsDir() {
		t.Fatalf("data_dir %q is not a directory", dataDir)
	}

	startupLogs1 := logBuf1.String()
	assertLogContainsPath(t, startupLogs1, cfgPath)
	if !strings.Contains(startupLogs1, "[REDACTED]") {
		t.Fatalf("startup logs missing redacted master_key summary:\n%s", startupLogs1)
	}
	assertNoSecrets(t, "first startup logs", startupLogs1, firstMasterKey)

	client := &http.Client{Timeout: 5 * time.Second, Transport: &http.Transport{}}
	defer client.CloseIdleConnections()
	baseURL1 := "http://" + addr1
	t.Run("frontend", func(t *testing.T) { testFrontend(t, client, baseURL1) })

	for _, path := range []string{"/api", "/api/", "/api/unknown"} {
		status, ct, body := doHTTPRequest(t, client, http.MethodGet, baseURL1+path, "")
		assertUnauthorizedResponse(t, status, ct, body)
		status, ct, body = doHTTPRequest(t, client, http.MethodGet, baseURL1+path, firstMasterKey)
		if status != http.StatusNotFound || ct != wantContentTypeJSON || !bytes.Contains(body, []byte(`"code":"NOT_FOUND"`)) {
			t.Fatalf("authenticated GET %s = %d %s %s, want API 404", path, status, ct, body)
		}
	}

	req, err := http.NewRequest(http.MethodPost, baseURL1+"/api/v1/health", nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer "+firstMasterKey)
	resp, err := client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	// Consume the 405 response before the next request. Otherwise the client
	// may open a speculative connection which has no request to drain.
	if _, err = io.Copy(io.Discard, resp.Body); err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusMethodNotAllowed || !strings.Contains(resp.Header.Get("Allow"), http.MethodGet) {
		t.Fatalf("POST /api/v1/health = %d, Allow = %q", resp.StatusCode, resp.Header.Get("Allow"))
	}

	// GET /api/v1/health -> 200 without token
	status, ct, body := doHTTPRequest(t, client, http.MethodGet, baseURL1+"/api/v1/health", "")
	if status != http.StatusOK {
		t.Fatalf("GET /api/v1/health status = %d, want %d (body=%s)", status, http.StatusOK, string(body))
	}
	if ct != wantContentTypeJSON {
		t.Fatalf("GET /api/v1/health Content-Type = %q, want %q", ct, wantContentTypeJSON)
	}
	var healthResp struct {
		Data struct {
			Status string `json:"status"`
		} `json:"data"`
	}
	if err := json.Unmarshal(body, &healthResp); err != nil {
		t.Fatalf("unmarshal health response: %v (body=%s)", err, string(body))
	}
	if healthResp.Data.Status != "ok" {
		t.Fatalf("health data.status = %q, want %q", healthResp.Data.Status, "ok")
	}

	for _, path := range []string{"/", "/api/v1/servers"} {
		res, err := client.Get(baseURL1 + path)
		if err != nil {
			t.Fatal(err)
		}
		_, err = io.Copy(io.Discard, res.Body)
		res.Body.Close()
		if err != nil {
			t.Fatal(err)
		}
		h := res.Header
		if h.Get("X-Content-Type-Options") != "nosniff" || !strings.Contains(h.Get("Content-Security-Policy"), "frame-ancestors 'none'") || h.Get("X-Frame-Options") != "DENY" || h.Get("Referrer-Policy") != "no-referrer" {
			t.Errorf("missing security headers on %s", path)
		}
		if path != "/" && (h.Get("Cache-Control") != "no-store" || h.Get("WWW-Authenticate") != "Bearer") {
			t.Error("missing API cache protection or Bearer challenge")
		}
	}
	// GET /api/v1/auth/verify without token -> 401
	status, ct, body = doHTTPRequest(t, client, http.MethodGet, baseURL1+"/api/v1/auth/verify", "")
	assertUnauthorizedResponse(t, status, ct, body, firstMasterKey)

	// GET /api/v1/unknown with wrong token -> 401 and wrong token never logged
	status, ct, body = doHTTPRequest(t, client, http.MethodGet, baseURL1+"/api/v1/unknown", wrongToken)
	assertUnauthorizedResponse(t, status, ct, body, firstMasterKey, wrongToken)
	assertNoSecrets(t, "first run logs after wrong token", logBuf1.String(), firstMasterKey, wrongToken)

	// GET /api/v1/auth/verify with auto-generated Bearer token -> 200
	status, ct, body = doHTTPRequest(t, client, http.MethodGet, baseURL1+"/api/v1/auth/verify", firstMasterKey)
	if status != http.StatusOK {
		t.Fatalf("GET /api/v1/auth/verify status = %d, want %d (body=%s)", status, http.StatusOK, string(body))
	}
	if ct != wantContentTypeJSON {
		t.Fatalf("GET /api/v1/auth/verify Content-Type = %q, want %q", ct, wantContentTypeJSON)
	}
	var verifyResp struct {
		Data struct {
			Valid bool `json:"valid"`
		} `json:"data"`
	}
	if err := json.Unmarshal(body, &verifyResp); err != nil {
		t.Fatalf("unmarshal verify response: %v (body=%s)", err, string(body))
	}
	if !verifyResp.Data.Valid {
		t.Fatalf("verify data.valid = false, want true")
	}

	// GET /api/v1/servers without token -> 401 UNAUTHORIZED
	status, ct, body = doHTTPRequest(t, client, http.MethodGet, baseURL1+"/api/v1/servers", "")
	assertUnauthorizedResponse(t, status, ct, body, firstMasterKey)

	// GET /api/v1/servers with valid Bearer token -> 200 {"data":[],"meta":{"total":0}}
	status, ct, body = doHTTPRequest(t, client, http.MethodGet, baseURL1+"/api/v1/servers", firstMasterKey)
	if status != http.StatusOK {
		t.Fatalf("GET /api/v1/servers status = %d, want %d (body=%s)", status, http.StatusOK, string(body))
	}
	if ct != wantContentTypeJSON {
		t.Fatalf("GET /api/v1/servers Content-Type = %q, want %q", ct, wantContentTypeJSON)
	}
	if strings.TrimSpace(string(body)) != `{"data":[],"meta":{"total":0}}` {
		t.Fatalf("GET /api/v1/servers body = %s, want %s", strings.TrimSpace(string(body)), `{"data":[],"meta":{"total":0}}`)
	}

	// GET /api/v1/servers/nonexistent/metrics/latest without token -> 401 UNAUTHORIZED
	status, ct, body = doHTTPRequest(t, client, http.MethodGet, baseURL1+"/api/v1/servers/nonexistent/metrics/latest", "")
	assertUnauthorizedResponse(t, status, ct, body, firstMasterKey)

	// GET /api/v1/servers/nonexistent/metrics/latest with valid token -> 404 NOT_FOUND (from monitor service)
	status, ct, body = doHTTPRequest(t, client, http.MethodGet, baseURL1+"/api/v1/servers/nonexistent/metrics/latest", firstMasterKey)
	if status != http.StatusNotFound {
		t.Fatalf("GET /metrics/latest (nonexistent) status = %d, want 404 (body=%s)", status, string(body))
	}
	if ct != wantContentTypeJSON {
		t.Fatalf("GET /metrics/latest (nonexistent) Content-Type = %q, want %q", ct, wantContentTypeJSON)
	}
	var notFoundResp struct {
		Error struct {
			Code    string         `json:"code"`
			Details map[string]any `json:"details"`
		} `json:"error"`
	}
	if err := json.Unmarshal(body, &notFoundResp); err != nil {
		t.Fatalf("unmarshal 404 metrics response: %v (body=%s)", err, string(body))
	}
	if notFoundResp.Error.Code != "NOT_FOUND" || notFoundResp.Error.Details["resource"] != "server" || notFoundResp.Error.Details["id"] != "nonexistent" {
		t.Fatalf("GET /metrics/latest (nonexistent) error = %+v, want NOT_FOUND with resource=server id=nonexistent", notFoundResp.Error)
	}

	// Create server with monitor_enabled: false (avoid external dialing) and query /metrics/latest -> 200 {"data":null}
	const smokeSSHSecret = "smoke-ssh-secret-never-log-9182"
	createServerBody := `{"name":"smoke-node","host":"192.0.2.99","port":22,"username":"root","auth_type":"password","ssh_secret":"` + smokeSSHSecret + `","monitor_enabled":false}`
	status, ct, body = doHTTPJSONRequest(t, client, http.MethodPost, baseURL1+"/api/v1/servers", firstMasterKey, createServerBody)
	if status != http.StatusCreated {
		t.Fatalf("POST /api/v1/servers status = %d, want 201 (body=%s)", status, string(body))
	}
	if ct != wantContentTypeJSON {
		t.Fatalf("POST /api/v1/servers Content-Type = %q, want %q", ct, wantContentTypeJSON)
	}
	var createdSrvResp struct {
		Data struct {
			ID string `json:"id"`
		} `json:"data"`
	}
	if err := json.Unmarshal(body, &createdSrvResp); err != nil || createdSrvResp.Data.ID == "" {
		t.Fatalf("unmarshal POST /api/v1/servers: err=%v body=%s", err, string(body))
	}

	status, ct, body = doHTTPRequest(t, client, http.MethodGet, baseURL1+"/api/v1/servers/"+createdSrvResp.Data.ID+"/metrics/latest", firstMasterKey)
	if status != http.StatusOK {
		t.Fatalf("GET /metrics/latest (no samples) status = %d, want 200 (body=%s)", status, string(body))
	}
	if ct != wantContentTypeJSON {
		t.Fatalf("GET /metrics/latest (no samples) Content-Type = %q, want %q", ct, wantContentTypeJSON)
	}
	if strings.TrimSpace(string(body)) != `{"data":null}` {
		t.Fatalf("GET /metrics/latest (no samples) body = %s, want {\"data\":null}", strings.TrimSpace(string(body)))
	}

	status, ct, body = doHTTPRequest(t, client, http.MethodGet, baseURL1+"/api/v1/servers/"+createdSrvResp.Data.ID+"/metrics", firstMasterKey)
	if status != http.StatusOK {
		t.Fatalf("GET /metrics (no samples) status = %d, want 200 (body=%s)", status, string(body))
	}
	if ct != wantContentTypeJSON {
		t.Fatalf("GET /metrics (no samples) Content-Type = %q, want %q", ct, wantContentTypeJSON)
	}
	if strings.TrimSpace(string(body)) != `{"data":[],"meta":{"total":0}}` {
		t.Fatalf("GET /metrics (no samples) body = %s, want {\"data\":[],\"meta\":{\"total\":0}}", strings.TrimSpace(string(body)))
	}

	// Graceful shutdown on context cancel -> HTTP, monitor scheduler, SSH pool, and SQLite all close cleanly without error
	client.CloseIdleConnections()
	cancel1()
	if err := waitRunExit(t, errCh1); err != nil {
		t.Fatalf("first run graceful shutdown returned error: %v", err)
	}
	assertNoSecrets(t, "first run full logs", logBuf1.String(), firstMasterKey, wrongToken, smokeSSHSecret)

	if gotDBKey := readSyncedMasterKey(t, dbPath); gotDBKey != firstMasterKey {
		t.Fatalf("SQLite system_settings.master_key = %q, want %q", gotDBKey, firstMasterKey)
	}

	// --- Second boot: rotate master_key in config.json and verify one-way sync ---
	rotatedMasterKey := "legacy-key"
	if rotatedMasterKey == firstMasterKey {
		rotatedMasterKey = "fedcba9876543210fedcba9876543210fedcba9876543210fedcba9876543210"
	}
	diskCfg["master_key"] = rotatedMasterKey
	diskCfg["listen_addr"] = "127.0.0.1:0"
	updatedBytes, err := json.MarshalIndent(diskCfg, "", "  ")
	if err != nil {
		t.Fatalf("marshal updated config.json: %v", err)
	}
	if err := os.WriteFile(cfgPath, append(updatedBytes, '\n'), 0o600); err != nil {
		t.Fatalf("write updated config.json: %v", err)
	}

	var logBuf2 syncBuffer
	logger2 := slog.New(slog.NewTextHandler(&logBuf2, nil))
	ctx2, cancel2 := context.WithCancel(context.Background())
	defer cancel2()

	addr2, errCh2 := startRunForTest(t, ctx2, runOptions{
		configPath: cfgPath,
	}, logger2)
	baseURL2 := "http://" + addr2

	if !strings.Contains(logBuf2.String(), "short master_key") {
		t.Error("missing short key warning")
	}
	// Old token must now be rejected with 401
	status, ct, body = doHTTPRequest(t, client, http.MethodGet, baseURL2+"/api/v1/auth/verify", firstMasterKey)
	assertUnauthorizedResponse(t, status, ct, body, firstMasterKey, rotatedMasterKey)

	// New token must succeed with 200
	status, ct, body = doHTTPRequest(t, client, http.MethodGet, baseURL2+"/api/v1/auth/verify", rotatedMasterKey)
	if status != http.StatusOK {
		t.Fatalf("second run verify with new token status = %d, want %d (body=%s)", status, http.StatusOK, string(body))
	}
	if ct != wantContentTypeJSON {
		t.Fatalf("second run verify Content-Type = %q, want %q", ct, wantContentTypeJSON)
	}

	// Graceful shutdown on second run
	client.CloseIdleConnections()
	cancel2()
	if err := waitRunExit(t, errCh2); err != nil {
		t.Fatalf("second run graceful shutdown returned error: %v", err)
	}

	fullLogs2 := logBuf2.String()
	assertLogContainsPath(t, fullLogs2, cfgPath)
	if !strings.Contains(fullLogs2, "[REDACTED]") {
		t.Fatalf("second run logs missing redacted summary:\n%s", fullLogs2)
	}
	assertNoSecrets(t, "second run full logs", fullLogs2, firstMasterKey, rotatedMasterKey)

	if gotDBKey := readSyncedMasterKey(t, dbPath); gotDBKey != rotatedMasterKey {
		t.Fatalf("SQLite system_settings.master_key after rotation = %q, want %q", gotDBKey, rotatedMasterKey)
	}
}

func TestM4ProbeDrain(t *testing.T) {
	for _, cause := range []string{"signal", "listener failure"} {
		t.Run(cause, func(t *testing.T) {
			t.Parallel()
			testBlockedProbeShutdown(t, cause == "listener failure")
		})
	}
}

type holdProbeHandler struct {
	slog.Handler
	entered, release chan struct{}
}

func (h holdProbeHandler) Handle(ctx context.Context, r slog.Record) error {
	if r.Message == "server probe failed" {
		close(h.entered)
		<-h.release // the admitted producer has not enqueued its write yet
	}
	return h.Handler.Handle(ctx, r)
}

func TestM4ProbeDrainTimeoutKeepsStore(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "config.json")
	if err := os.WriteFile(cfgPath, []byte(`{"listen_addr":"127.0.0.1:0","master_key":"fixture","probe_timeout_sec":1}`), 0600); err != nil {
		t.Fatal(err)
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0") // no SSH banner
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	var logs syncBuffer
	h := holdProbeHandler{slog.NewTextHandler(&logs, nil), make(chan struct{}), make(chan struct{})}
	release := sync.OnceFunc(func() { close(h.release) })
	defer release()
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	addr, exited := startRunForTest(t, ctx, runOptions{configPath: cfgPath}, slog.New(h))
	dbPath := filepath.Join(dir, "data", "stackpier.db")
	db, err := store.Open(t.Context(), dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec(`INSERT INTO servers(id,name,host,port,username,auth_type,ssh_secret,monitor_enabled,created_at,updated_at) VALUES('s','fixture','127.0.0.1',?,'root','password','fixture',0,'now','now')`, ln.Addr().(*net.TCPAddr).Port); err != nil {
		t.Fatal(err)
	}
	// Exclude a synchronous offline write before the probe deadline.
	tx, err := db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	if _, err := tx.Exec(`UPDATE servers SET name=name WHERE id='s'`); err != nil {
		t.Fatal(err)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, "http://"+addr+"/api/v1/servers/s/probe", nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer fixture")
	client := &http.Client{}
	defer client.CloseIdleConnections()
	go func() {
		if resp, err := client.Do(req); err == nil {
			resp.Body.Close()
		}
	}()
	select {
	case <-h.entered:
	case <-time.After(4 * time.Second):
		t.Fatal("probe did not reach enqueue gate")
	}
	if err := tx.Rollback(); err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	cancel()
	select {
	case err := <-exited:
		if !errors.Is(err, context.DeadlineExceeded) || !strings.Contains(err.Error(), "drain probe writes") || strings.Contains(logs.String(), "stopped gracefully") {
			t.Fatalf("run timeout: %v\n%s", err, logs.String())
		}
	case <-time.After(2*shutdownTimeout + 4*time.Second):
		t.Fatal("run blocked on an admitted probe beyond both shutdown budgets")
	}
	locks := []*flock.Flock{flock.New(filepath.Join(dir, "data", ".stackpier.lock")), flock.New(dbPath + ".lock")}
	for _, lock := range locks {
		defer lock.Unlock()
		if ok, err := lock.TryLock(); err != nil || ok {
			t.Errorf("storage ownership released before producer exit: locked=%v err=%v", ok, err)
		}
	}
	release()
	// Reacquisition synchronizes with final cleanup; it is not a delay to guess
	// whether the writer has managed to reach the DB.
	wait, cancelWait := context.WithTimeout(t.Context(), 4*time.Second)
	defer cancelWait()
	// The finalizer releases locks in reverse order; wait for the outer lock first.
	for _, lock := range locks {
		if ok, err := lock.TryLockContext(wait, 10*time.Millisecond); err != nil || !ok {
			t.Fatalf("storage not released after probe exit: %v", err)
		}
	}
	reopened, err := store.Open(wait, dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer reopened.Close()
	var status, reason string
	if err := reopened.QueryRowContext(wait, `SELECT status,last_error FROM servers WHERE id='s'`).Scan(&status, &reason); err != nil || status != "offline" || !strings.Contains(reason, "timed out") {
		t.Fatalf("late write after run timeout = %q %q, err=%v", status, reason, err)
	}
}

// Force the write budget to expire after shutdown begins but before the final
// drain call. A failed write must not disappear merely because another shutdown
// stage was still running when the worker finished.
type slowShutdownHandler struct {
	slog.Handler
	writeFailed chan struct{}
}

func (h slowShutdownHandler) Handle(ctx context.Context, r slog.Record) error {
	switch r.Message {
	case "stopping background monitor scheduler":
		select {
		case <-h.writeFailed:
		case <-time.After(7 * time.Second):
		}
	case "failed to persist expired probe":
		close(h.writeFailed)
	}
	return h.Handler.Handle(ctx, r)
}

func testBlockedProbeShutdown(t *testing.T, failListener bool) {
	t.Helper()
	// A loopback listener that never sends an SSH banner forces a real HTTP 504
	// without contacting a host. A second SQLite handle holds the writer lock
	// across shutdown, so the accepted observation cannot be persisted.
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "config.json")
	if err := os.WriteFile(cfgPath, []byte(`{"listen_addr":"127.0.0.1:0","master_key":"fixture","probe_timeout_sec":1}`), 0600); err != nil {
		t.Fatal(err)
	}
	var logs syncBuffer
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	var httpLn net.Listener
	opts := runOptions{configPath: cfgPath, listen: func(network, address string) (net.Listener, error) {
		ln, err := net.Listen(network, address)
		httpLn = ln
		return ln, err
	}}
	var handler slog.Handler = slog.NewTextHandler(&logs, nil)
	if !failListener {
		handler = slowShutdownHandler{handler, make(chan struct{})}
	}
	addr, exited := startRunForTest(t, ctx, opts, slog.New(handler))
	db, err := store.Open(ctx, filepath.Join(dir, "data", "stackpier.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec(`INSERT INTO servers(id,name,host,port,username,auth_type,ssh_secret,monitor_enabled,created_at,updated_at) VALUES('s','fixture','127.0.0.1',?,'root','password','fixture',0,'now','now')`, ln.Addr().(*net.TCPAddr).Port); err != nil {
		t.Fatal(err)
	}
	tx, err := db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	if _, err := tx.Exec(`UPDATE servers SET name=name WHERE id='s'`); err != nil {
		t.Fatal(err)
	}
	client := &http.Client{Timeout: 4 * time.Second}
	defer client.CloseIdleConnections()
	status, _, body := doHTTPRequest(t, client, "POST", "http://"+addr+"/api/v1/servers/s/probe", "fixture")
	if status != http.StatusGatewayTimeout || !strings.Contains(string(body), "SSH_TIMEOUT") {
		t.Fatalf("probe = %d %s", status, body)
	}
	if failListener {
		if err := httpLn.Close(); err != nil {
			t.Fatal(err)
		}
	} else {
		cancel()
	}
	err = waitRunExit(t, exited)
	if failListener && !errors.Is(err, net.ErrClosed) {
		t.Fatalf("lost Serve error: %v", err)
	}
	if err == nil || !strings.Contains(err.Error(), "drain probe writes") || strings.Contains(logs.String(), "stopped gracefully") {
		t.Fatalf("shutdown with blocked probe write: err=%v logs=%s", err, logs.String())
	}
}

func TestRun_RejectsInvalidConfigWithoutOverwriting(t *testing.T) {
	t.Parallel()

	const rejectedSecret = "rejected-config-secret-must-not-leak-0123456789abcdef"

	cases := []struct {
		name    string
		content string
		secrets []string
	}{
		{
			name:    "malformed json",
			content: "{\"listen_addr\": \":8080\", broken\n",
		},
		{
			name:    "blank master_key",
			content: "{\n  \"listen_addr\": \"127.0.0.1:0\",\n  \"master_key\": \"   \\t\\n  \"\n}\n",
		},
		{
			name:    "explicit zero numeric value",
			content: "{\n  \"listen_addr\": \"127.0.0.1:0\",\n  \"master_key\": \"" + rejectedSecret + "\",\n  \"task_max_concurrency\": 0\n}\n",
			secrets: []string{rejectedSecret},
		},
	}

	for _, tc := range cases {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			dir := t.TempDir()
			cfgPath := filepath.Join(dir, "config.json")
			original := []byte(tc.content)
			if err := os.WriteFile(cfgPath, original, 0o600); err != nil {
				t.Fatalf("write invalid config.json: %v", err)
			}

			var logBuf syncBuffer
			logger := slog.New(slog.NewTextHandler(&logBuf, nil))
			err := run(context.Background(), runOptions{
				configPath:         cfgPath,
				listenAddrOverride: "127.0.0.1:0",
			}, logger)
			if err == nil {
				t.Fatalf("run(%s) = nil, want non-nil error", tc.name)
			}

			assertNoSecrets(t, "error message", err.Error(), tc.secrets...)
			assertNoSecrets(t, "logs", logBuf.String(), tc.secrets...)

			after, readErr := os.ReadFile(cfgPath)
			if readErr != nil {
				t.Fatalf("read config.json after failed run: %v", readErr)
			}
			if !bytes.Equal(after, original) {
				t.Fatalf("invalid config.json was modified!\ngot:  %q\nwant: %q", string(after), string(original))
			}

			if _, statErr := os.Stat(filepath.Join(dir, "data")); !os.IsNotExist(statErr) {
				t.Fatalf("expected data directory not to be created on invalid config, stat err=%v", statErr)
			}
		})
	}
}

func TestRun_CreatesCustomDataDirAndClosesDBOnListenFailure(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "config.json")
	customDataDir := filepath.Join(dir, "custom-data")
	separateDBPath := filepath.Join(dir, "separate-db", "stackpier.db")
	const masterKey = "abcdef0123456789abcdef0123456789abcdef0123456789abcdef0123456789"

	occupiedLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("occupy local TCP port: %v", err)
	}
	defer func() {
		_ = occupiedLn.Close()
	}()

	cfgJSON := "{\n" +
		"  \"listen_addr\": \"127.0.0.1:0\",\n" +
		"  \"data_dir\": \"./custom-data\",\n" +
		"  \"db_path\": \"./separate-db/stackpier.db\",\n" +
		"  \"master_key\": \"" + masterKey + "\"\n" +
		"}\n"
	if err := os.WriteFile(cfgPath, []byte(cfgJSON), 0o600); err != nil {
		t.Fatalf("write config.json: %v", err)
	}

	var logBuf syncBuffer
	logger := slog.New(slog.NewTextHandler(&logBuf, nil))
	err = run(context.Background(), runOptions{
		configPath:         cfgPath,
		listenAddrOverride: occupiedLn.Addr().String(),
	}, logger)
	if err == nil {
		t.Fatal("run on occupied port = nil, want non-nil listen error")
	}

	assertNoSecrets(t, "error message", err.Error(), masterKey)
	assertNoSecrets(t, "logs", logBuf.String(), masterKey)

	info, statErr := os.Stat(customDataDir)
	if statErr != nil || !info.IsDir() {
		t.Fatalf("expected custom data_dir %q to be created on demand (stat err=%v)", customDataDir, statErr)
	}

	// Verify DB handle was released cleanly by reopening and deleting wouldn't be locked on Windows.
	if got := readSyncedMasterKey(t, separateDBPath); got != masterKey {
		t.Fatalf("SQLite system_settings.master_key = %q, want %q", got, masterKey)
	}
}
