package auth_test

import (
	"bytes"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/kongshan4219/stackpier/internal/api"
	"github.com/kongshan4219/stackpier/internal/apperr"
	"github.com/kongshan4219/stackpier/internal/auth"
)

const (
	testMasterKey       = "secret-master-key"
	testWrongToken      = "wrong-token-999"
	testBasicCredential = "Basic dXNlcjpwYXNz"
	wantContentTypeJSON = "application/json; charset=utf-8"
)

func assertUnauthorizedJSON(t *testing.T, rec *httptest.ResponseRecorder, forbiddenSecrets ...string) {
	t.Helper()

	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("status = %d, want %d (body=%s)", rec.Code, http.StatusUnauthorized, rec.Body.String())
	}
	if got := rec.Header().Get("Content-Type"); got != wantContentTypeJSON {
		t.Fatalf("Content-Type = %q, want %q", got, wantContentTypeJSON)
	}

	rawBody := rec.Body.String()
	for _, secret := range forbiddenSecrets {
		if secret != "" && strings.Contains(rawBody, secret) {
			t.Fatalf("unauthorized response leaked secret %q: %s", secret, rawBody)
		}
	}

	var body struct {
		Error struct {
			Code    string `json:"code"`
			Message string `json:"message"`
		} `json:"error"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("unmarshal 401 response: %v (body=%s)", err, rawBody)
	}
	if body.Error.Code != apperr.CodeUnauthorized {
		t.Fatalf("error.code = %q, want %q", body.Error.Code, apperr.CodeUnauthorized)
	}
	if strings.TrimSpace(body.Error.Message) == "" {
		t.Fatalf("error.message must not be empty")
	}
}

func TestRouter_HealthExemptOnlyForExactGET(t *testing.T) {
	t.Parallel()

	var logBuf bytes.Buffer
	logger := slog.New(slog.NewTextHandler(&logBuf, nil))
	router := api.NewRouter(testMasterKey, logger, nil)

	for _, tc := range []struct{ name, token string }{
		{"missing token", ""}, {"wrong token", testWrongToken}, {"valid token", testMasterKey},
	} {
		t.Run("GET health/"+tc.name, func(t *testing.T) {
			rec := httptest.NewRecorder()
			req := httptest.NewRequest(http.MethodGet, "/api/v1/health", nil)
			if tc.token != "" {
				req.Header.Set("Authorization", "Bearer "+tc.token)
			}
			router.ServeHTTP(rec, req)

			if rec.Code != http.StatusOK {
				t.Fatalf("status = %d, want %d", rec.Code, http.StatusOK)
			}
			if got := rec.Header().Get("Content-Type"); got != wantContentTypeJSON {
				t.Fatalf("Content-Type = %q, want %q", got, wantContentTypeJSON)
			}

			var body struct {
				Data struct {
					Status string `json:"status"`
				} `json:"data"`
			}
			if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
				t.Fatalf("unmarshal health response: %v (body=%s)", err, rec.Body.String())
			}
			if body.Data.Status != "ok" {
				t.Fatalf("data.status = %q, want %q", body.Data.Status, "ok")
			}
		})
	}

	t.Run("non-GET methods and non-exact health paths require auth", func(t *testing.T) {
		cases := []struct {
			name   string
			method string
			path   string
		}{
			{name: "POST /api/v1/health", method: http.MethodPost, path: "/api/v1/health"},
			{name: "HEAD /api/v1/health", method: http.MethodHead, path: "/api/v1/health"},
			{name: "DELETE /api/v1/health", method: http.MethodDelete, path: "/api/v1/health"},
			{name: "GET /api/v1/health/ trailing slash", method: http.MethodGet, path: "/api/v1/health/"},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				rec := httptest.NewRecorder()
				req := httptest.NewRequest(tc.method, tc.path, nil)
				router.ServeHTTP(rec, req)
				assertUnauthorizedJSON(t, rec, testMasterKey)
			})
		}
	})

	t.Run("POST /api/v1/health with valid token passes auth and hits 405", func(t *testing.T) {
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodPost, "/api/v1/health", nil)
		req.Header.Set("Authorization", "Bearer "+testMasterKey)
		router.ServeHTTP(rec, req)

		if rec.Code != http.StatusMethodNotAllowed {
			t.Fatalf("status = %d, want %d", rec.Code, http.StatusMethodNotAllowed)
		}
		if allow := rec.Header().Get("Allow"); !strings.Contains(allow, http.MethodGet) {
			t.Fatalf("Allow header = %q, want it to include %q", allow, http.MethodGet)
		}
	})
}

func TestRouter_BearerAuthAndLogRedaction(t *testing.T) {
	t.Parallel()

	var logBuf bytes.Buffer
	logger := slog.New(slog.NewTextHandler(&logBuf, nil))
	router := api.NewRouter(testMasterKey, logger, nil)

	unauthorizedHeaders := []struct {
		name    string
		headers []string
	}{
		{name: "missing header", headers: nil},
		{name: "empty header", headers: []string{""}},
		{name: "basic auth scheme", headers: []string{testBasicCredential}},
		{name: "token scheme instead of bearer", headers: []string{"Token " + testMasterKey}},
		{name: "lowercase bearer scheme", headers: []string{"bearer " + testMasterKey}},
		{name: "bearer without space", headers: []string{"Bearer"}},
		{name: "bearer with empty token", headers: []string{"Bearer "}},
		{name: "bearer with whitespace only token", headers: []string{"Bearer    "}},
		{name: "bearer with leading double space", headers: []string{"Bearer  " + testMasterKey}},
		{name: "bearer with extra trailing token", headers: []string{"Bearer " + testMasterKey + " extra"}},
		{name: "bearer with wrong token", headers: []string{"Bearer " + testWrongToken}},
		{name: "multiple authorization headers", headers: []string{"Bearer " + testMasterKey, "Bearer " + testWrongToken}},
	}

	protectedPaths := []string{
		"/api/v1/auth/verify",
		"/api/v1/unknown",
	}

	for _, path := range protectedPaths {
		for _, tc := range unauthorizedHeaders {
			t.Run(path+"/"+tc.name, func(t *testing.T) {
				rec := httptest.NewRecorder()
				req := httptest.NewRequest(http.MethodGet, path, nil)
				for _, h := range tc.headers {
					req.Header.Add("Authorization", h)
				}
				router.ServeHTTP(rec, req)
				assertUnauthorizedJSON(t, rec, testMasterKey, testWrongToken, "dXNlcjpwYXNz")
			})
		}
	}

	t.Run("GET /api/v1/auth/verify succeeds with valid master key", func(t *testing.T) {
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodGet, "/api/v1/auth/verify", nil)
		req.Header.Set("Authorization", "Bearer "+testMasterKey)
		router.ServeHTTP(rec, req)

		if rec.Code != http.StatusOK {
			t.Fatalf("status = %d, want %d (body=%s)", rec.Code, http.StatusOK, rec.Body.String())
		}
		if got := rec.Header().Get("Content-Type"); got != wantContentTypeJSON {
			t.Fatalf("Content-Type = %q, want %q", got, wantContentTypeJSON)
		}

		var body struct {
			Data struct {
				Valid bool `json:"valid"`
			} `json:"data"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
			t.Fatalf("unmarshal verify response: %v (body=%s)", err, rec.Body.String())
		}
		if !body.Data.Valid {
			t.Fatalf("data.valid = false, want true")
		}
	})

	t.Run("GET /api/v1/unknown with valid master key returns unified JSON 404", func(t *testing.T) {
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodGet, "/api/v1/unknown", nil)
		req.Header.Set("Authorization", "Bearer "+testMasterKey)
		router.ServeHTTP(rec, req)

		if rec.Code != http.StatusNotFound {
			t.Fatalf("status = %d, want %d (body=%s)", rec.Code, http.StatusNotFound, rec.Body.String())
		}
		if got := rec.Header().Get("Content-Type"); got != wantContentTypeJSON {
			t.Fatalf("Content-Type = %q, want %q", got, wantContentTypeJSON)
		}
		if strings.Contains(rec.Body.String(), testMasterKey) {
			t.Fatalf("404 response leaked master key: %s", rec.Body.String())
		}

		var raw map[string]map[string]any
		if err := json.Unmarshal(rec.Body.Bytes(), &raw); err != nil {
			t.Fatalf("unmarshal 404 response: %v (body=%s)", err, rec.Body.String())
		}
		errObj, ok := raw["error"]
		if !ok {
			t.Fatalf("404 response missing error object: %s", rec.Body.String())
		}
		if errObj["code"] != apperr.CodeNotFound {
			t.Fatalf("error.code = %v, want %q", errObj["code"], apperr.CodeNotFound)
		}
		if errObj["message"] != "endpoint not found" {
			t.Fatalf("error.message = %v, want %q", errObj["message"], "endpoint not found")
		}
		if _, hasDetails := errObj["details"]; hasDetails {
			t.Fatalf("error.details unexpectedly present in 404 response: %v", errObj["details"])
		}
	})

	logs := logBuf.String()
	if strings.TrimSpace(logs) == "" {
		t.Fatal("expected auth failures to emit redacted slog entries, got empty log buffer")
	}
	for _, secret := range []string{testMasterKey, testWrongToken, "dXNlcjpwYXNz"} {
		if strings.Contains(logs, secret) {
			t.Fatalf("slog output leaked sensitive value %q:\n%s", secret, logs)
		}
	}
	if !strings.Contains(logs, "method=GET") || !strings.Contains(logs, "path=/api/v1/auth/verify") || !strings.Contains(logs, "reason=") {
		t.Fatalf("slog output missing expected structured fields (method/path/reason):\n%s", logs)
	}
}

func TestRouter_RegisterCallbackMountsProtectedRoutes(t *testing.T) {
	t.Parallel()

	called := false
	router := api.NewRouter(testMasterKey, nil, func(mux *http.ServeMux) {
		mux.HandleFunc("GET /api/v1/custom", func(w http.ResponseWriter, r *http.Request) {
			called = true
			api.WriteData(w, http.StatusOK, map[string]string{"route": "custom"})
		})
	})

	// Unauthenticated request must be blocked before invoking the registered handler.
	recUnauth := httptest.NewRecorder()
	reqUnauth := httptest.NewRequest(http.MethodGet, "/api/v1/custom", nil)
	router.ServeHTTP(recUnauth, reqUnauth)
	assertUnauthorizedJSON(t, recUnauth, testMasterKey)
	if called {
		t.Fatal("registered handler was invoked for unauthenticated request")
	}

	// Authenticated request invokes the registered handler.
	recAuth := httptest.NewRecorder()
	reqAuth := httptest.NewRequest(http.MethodGet, "/api/v1/custom", nil)
	reqAuth.Header.Set("Authorization", "Bearer "+testMasterKey)
	router.ServeHTTP(recAuth, reqAuth)

	if recAuth.Code != http.StatusOK {
		t.Fatalf("status = %d, want %d (body=%s)", recAuth.Code, http.StatusOK, recAuth.Body.String())
	}
	if !called {
		t.Fatal("registered handler was not invoked for authenticated request")
	}
	if !strings.Contains(recAuth.Body.String(), `"route":"custom"`) {
		t.Fatalf("unexpected custom route body: %s", recAuth.Body.String())
	}
}

func TestMiddleware_EmptyMasterKeyRejectsAllProtectedRequests(t *testing.T) {
	t.Parallel()

	for _, key := range []string{"", "   "} {
		t.Run("masterKey="+key, func(t *testing.T) {
			t.Parallel()
			var logBuf bytes.Buffer
			logger := slog.New(slog.NewTextHandler(&logBuf, nil))
			router := api.NewRouter(key, logger, nil)

			// Health endpoint remains accessible.
			recHealth := httptest.NewRecorder()
			reqHealth := httptest.NewRequest(http.MethodGet, "/api/v1/health", nil)
			router.ServeHTTP(recHealth, reqHealth)
			if recHealth.Code != http.StatusOK {
				t.Fatalf("health status = %d, want %d", recHealth.Code, http.StatusOK)
			}

			// Protected endpoint rejects every possible Authorization header.
			for _, header := range []string{"", "Bearer ", "Bearer    ", "Bearer " + testMasterKey} {
				rec := httptest.NewRecorder()
				req := httptest.NewRequest(http.MethodGet, "/api/v1/auth/verify", nil)
				if header != "" {
					req.Header.Set("Authorization", header)
				}
				router.ServeHTTP(rec, req)
				assertUnauthorizedJSON(t, rec, testMasterKey)
			}
		})
	}
}

func TestMiddleware_NilLoggerDoesNotPanic(t *testing.T) {
	t.Parallel()

	router := api.NewRouter(testMasterKey, nil, nil)

	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/api/v1/auth/verify", nil)
	req.Header.Set("Authorization", "Bearer "+testWrongToken)
	router.ServeHTTP(rec, req)

	assertUnauthorizedJSON(t, rec, testMasterKey, testWrongToken)
}

func TestMiddleware_QueryStringNotLoggedAndVerifyHandlerDirect(t *testing.T) {
	t.Parallel()

	var logBuf bytes.Buffer
	logger := slog.New(slog.NewTextHandler(&logBuf, nil))
	handler := auth.Middleware(testMasterKey, logger)(http.HandlerFunc(auth.VerifyHandler))

	const querySecret = "query-secret-never-log-555"
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/api/v1/auth/verify?token="+querySecret, nil)
	handler.ServeHTTP(rec, req)

	assertUnauthorizedJSON(t, rec, testMasterKey, querySecret)
	if strings.Contains(logBuf.String(), querySecret) {
		t.Fatalf("slog output leaked query string secret: %s", logBuf.String())
	}

	recOK := httptest.NewRecorder()
	reqOK := httptest.NewRequest(http.MethodGet, "/api/v1/auth/verify", nil)
	reqOK.Header.Set("Authorization", "Bearer "+testMasterKey)
	handler.ServeHTTP(recOK, reqOK)
	if recOK.Code != http.StatusOK {
		t.Fatalf("status = %d, want %d", recOK.Code, http.StatusOK)
	}
	if !strings.Contains(recOK.Body.String(), `"valid":true`) {
		t.Fatalf("body = %s, want valid:true", recOK.Body.String())
	}
}
