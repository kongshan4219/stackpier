package api_test

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/kongshan4219/stackpier/internal/api"
	"github.com/kongshan4219/stackpier/internal/apperr"
)

const routerTestMasterKey = "router-test-master-key-0123456789abcdef"

func assertRouterNotFoundJSON(t *testing.T, rec *httptest.ResponseRecorder, wantMessage string) {
	t.Helper()

	if rec.Code != http.StatusNotFound {
		t.Fatalf("status = %d, want %d (body=%s)", rec.Code, http.StatusNotFound, rec.Body.String())
	}
	assertJSONContentType(t, rec)
	if got := rec.Header().Get("X-Content-Type-Options"); got != "" {
		t.Fatalf("X-Content-Type-Options = %q, want empty (default http.NotFound headers must not leak)", got)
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
	if errObj["message"] != wantMessage {
		t.Fatalf("error.message = %v, want %q", errObj["message"], wantMessage)
	}
	if _, hasDetails := errObj["details"]; hasDetails {
		t.Fatalf("error.details unexpectedly present: %v", errObj["details"])
	}
}

func TestNewRouter_UnregisteredRoutesReturnUnifiedJSON404(t *testing.T) {
	t.Parallel()

	router := api.NewRouter(routerTestMasterKey, nil, nil)

	t.Run("unauthenticated GET /api/v1/unknown still returns 401 UNAUTHORIZED", func(t *testing.T) {
		t.Parallel()
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodGet, "/api/v1/unknown", nil)
		router.ServeHTTP(rec, req)

		if rec.Code != http.StatusUnauthorized {
			t.Fatalf("status = %d, want %d (body=%s)", rec.Code, http.StatusUnauthorized, rec.Body.String())
		}
		assertJSONContentType(t, rec)

		var body struct {
			Error struct {
				Code string `json:"code"`
			} `json:"error"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
			t.Fatalf("unmarshal 401 response: %v (body=%s)", err, rec.Body.String())
		}
		if body.Error.Code != apperr.CodeUnauthorized {
			t.Fatalf("error.code = %q, want %q", body.Error.Code, apperr.CodeUnauthorized)
		}
	})

	t.Run("authenticated GET /api/v1/unknown returns 404 NOT_FOUND JSON", func(t *testing.T) {
		t.Parallel()
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodGet, "/api/v1/unknown", nil)
		req.Header.Set("Authorization", "Bearer "+routerTestMasterKey)
		router.ServeHTTP(rec, req)

		assertRouterNotFoundJSON(t, rec, "endpoint not found")
	})

	t.Run("authenticated POST to nested unknown route returns 404 NOT_FOUND JSON", func(t *testing.T) {
		t.Parallel()
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodPost, "/api/v1/unknown/nested", nil)
		req.Header.Set("Authorization", "Bearer "+routerTestMasterKey)
		router.ServeHTTP(rec, req)

		assertRouterNotFoundJSON(t, rec, "endpoint not found")
	})
}

func TestNewRouter_PathValueAndHandlerNotFoundPreserved(t *testing.T) {
	t.Parallel()

	router := api.NewRouter(routerTestMasterKey, nil, func(mux *http.ServeMux) {
		mux.HandleFunc("GET /api/v1/items/{id}", func(w http.ResponseWriter, r *http.Request) {
			id := r.PathValue("id")
			if id == "missing" {
				api.WriteError(w, apperr.New(
					http.StatusNotFound,
					apperr.CodeNotFound,
					"item not found",
					map[string]any{"resource": "item", "id": id},
				))
				return
			}
			api.WriteData(w, http.StatusOK, map[string]string{"id": id})
		})
	})

	t.Run("authenticated request reads PathValue correctly", func(t *testing.T) {
		t.Parallel()
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodGet, "/api/v1/items/srv-42", nil)
		req.Header.Set("Authorization", "Bearer "+routerTestMasterKey)
		router.ServeHTTP(rec, req)

		if rec.Code != http.StatusOK {
			t.Fatalf("status = %d, want %d (body=%s)", rec.Code, http.StatusOK, rec.Body.String())
		}
		assertJSONContentType(t, rec)

		var body struct {
			Data struct {
				ID string `json:"id"`
			} `json:"data"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
			t.Fatalf("unmarshal item response: %v (body=%s)", err, rec.Body.String())
		}
		if body.Data.ID != "srv-42" {
			t.Fatalf("data.id = %q, want %q", body.Data.ID, "srv-42")
		}
	})

	t.Run("matched handler custom 404 is not overwritten", func(t *testing.T) {
		t.Parallel()
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodGet, "/api/v1/items/missing", nil)
		req.Header.Set("Authorization", "Bearer "+routerTestMasterKey)
		router.ServeHTTP(rec, req)

		if rec.Code != http.StatusNotFound {
			t.Fatalf("status = %d, want %d (body=%s)", rec.Code, http.StatusNotFound, rec.Body.String())
		}
		assertJSONContentType(t, rec)

		var body struct {
			Error struct {
				Code    string         `json:"code"`
				Message string         `json:"message"`
				Details map[string]any `json:"details"`
			} `json:"error"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
			t.Fatalf("unmarshal handler 404 response: %v (body=%s)", err, rec.Body.String())
		}
		if body.Error.Code != apperr.CodeNotFound || body.Error.Message != "item not found" {
			t.Fatalf("unexpected error payload: %+v", body.Error)
		}
		if body.Error.Details["resource"] != "item" || body.Error.Details["id"] != "missing" {
			t.Fatalf("unexpected error details: %+v", body.Error.Details)
		}
	})

	t.Run("disallowed method on parameterized route keeps 405 and Allow header", func(t *testing.T) {
		t.Parallel()
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodDelete, "/api/v1/items/srv-42", nil)
		req.Header.Set("Authorization", "Bearer "+routerTestMasterKey)
		router.ServeHTTP(rec, req)

		if rec.Code != http.StatusMethodNotAllowed {
			t.Fatalf("status = %d, want %d (body=%s)", rec.Code, http.StatusMethodNotAllowed, rec.Body.String())
		}
		if allow := rec.Header().Get("Allow"); !strings.Contains(allow, http.MethodGet) {
			t.Fatalf("Allow header = %q, want it to include %q", allow, http.MethodGet)
		}
	})
}

func TestNewRouter_MethodNotAllowedAndCanonicalRedirectsPassThrough(t *testing.T) {
	t.Parallel()

	router := api.NewRouter(routerTestMasterKey, nil, func(mux *http.ServeMux) {
		mux.HandleFunc("GET /api/v1/docs/", func(w http.ResponseWriter, r *http.Request) {
			api.WriteData(w, http.StatusOK, map[string]string{"path": r.URL.Path})
		})
	})

	t.Run("POST /api/v1/health preserves 405 and Allow header", func(t *testing.T) {
		t.Parallel()
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodPost, "/api/v1/health", nil)
		req.Header.Set("Authorization", "Bearer "+routerTestMasterKey)
		router.ServeHTTP(rec, req)

		if rec.Code != http.StatusMethodNotAllowed {
			t.Fatalf("status = %d, want %d", rec.Code, http.StatusMethodNotAllowed)
		}
		if allow := rec.Header().Get("Allow"); !strings.Contains(allow, http.MethodGet) {
			t.Fatalf("Allow header = %q, want it to include %q", allow, http.MethodGet)
		}
	})

	assertCanonicalRedirect := func(t *testing.T, rec *httptest.ResponseRecorder, wantLocation string) {
		t.Helper()
		if rec.Code != http.StatusMovedPermanently && rec.Code != http.StatusTemporaryRedirect {
			t.Fatalf("status = %d, want 301 or 307 canonical redirect (body=%s)", rec.Code, rec.Body.String())
		}
		if loc := rec.Header().Get("Location"); loc != wantLocation {
			t.Fatalf("Location = %q, want %q", loc, wantLocation)
		}
	}

	t.Run("unmatched non-canonical path passes through 3xx redirect", func(t *testing.T) {
		t.Parallel()
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodGet, "/api/v1//unknown", nil)
		req.Header.Set("Authorization", "Bearer "+routerTestMasterKey)
		router.ServeHTTP(rec, req)

		assertCanonicalRedirect(t, rec, "/api/v1/unknown")
	})

	t.Run("matched non-canonical path passes through 3xx redirect", func(t *testing.T) {
		t.Parallel()
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodGet, "/api/v1//health", nil)
		req.Header.Set("Authorization", "Bearer "+routerTestMasterKey)
		router.ServeHTTP(rec, req)

		assertCanonicalRedirect(t, rec, "/api/v1/health")
	})

	t.Run("subtree path without trailing slash passes through 3xx redirect", func(t *testing.T) {
		t.Parallel()
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodGet, "/api/v1/docs", nil)
		req.Header.Set("Authorization", "Bearer "+routerTestMasterKey)
		router.ServeHTTP(rec, req)

		assertCanonicalRedirect(t, rec, "/api/v1/docs/")
	})
}
