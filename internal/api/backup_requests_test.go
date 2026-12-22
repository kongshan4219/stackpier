package api

import (
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"github.com/google/uuid"

	"github.com/kongshan4219/stackpier/internal/backup"
	"github.com/kongshan4219/stackpier/internal/store"
	"github.com/kongshan4219/stackpier/internal/systemd"
)

type importLimitReader struct{}

func (importLimitReader) Read([]byte) (int, error) { return 0, &http.MaxBytesError{Limit: 64 << 20} }

func TestImportBodyLimitDetails(t *testing.T) {
	for _, path := range []string{"/api/v1/backup-imports", "/api/v1/backup-imports/preview"} {
		req := httptest.NewRequest(http.MethodPost, path, importLimitReader{})
		req.Header.Set("Idempotency-Key", uuid.NewString())
		w := httptest.NewRecorder()
		backupGuard(nil, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { libraryBody(w, r, &backup.ImportInput{}) })).ServeHTTP(w, req)
		if w.Code != 413 || !strings.Contains(w.Body.String(), `"max_bytes":67108864`) {
			t.Errorf("%s: %d %s", path, w.Code, w.Body.String())
		}
	}
}

func TestBackupRequestAdmission(t *testing.T) {
	db, err := store.Open(t.Context(), filepath.Join(t.TempDir(), "index.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	calls := 0
	h := backupGuard(db, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		tx, err := db.BeginTx(context.Background(), nil)
		if err != nil {
			t.Fatal(err)
		}
		defer tx.Rollback()
		if err = backup.RecordRequestTx(r.Context(), tx, "batch", "b1"); err != nil {
			t.Fatal(err)
		}
		if err = tx.Commit(); err != nil {
			t.Fatal(err)
		}
		WriteData(w, 202, map[string]string{"batch_id": "b1"})
	}))
	post := func(k, body string) *httptest.ResponseRecorder {
		r := httptest.NewRequest("POST", "/api/v1/backup-plans/p/run", strings.NewReader(body))
		r.Header.Set("Idempotency-Key", k)
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		return w
	}
	key := uuid.NewString()
	if post("", "{}").Code != 400 {
		t.Fatal("missing key")
	}
	first := post(key, `{"a":1,"b":2}`)
	again := post(key, `{"b": 2,"a": 1}`)
	if first.Code != 202 || again.Code != 202 || !json.Valid(again.Body.Bytes()) || first.Body.String() != again.Body.String() || calls != 1 {
		t.Fatal(first, again, calls)
	}
	if post(key, "{}").Code != 409 || calls != 1 {
		t.Fatal("mismatch")
	}
	w := httptest.NewRecorder()
	readBackupRequest(w, httptest.NewRequest("GET", "/", nil), db, key)
	if w.Code != 200 || !strings.Contains(w.Body.String(), "b1") {
		t.Fatal(w)
	}
}

// Keep the M7 admission matrix tied to actual ServeMux registrations. Preview
// requests are read-only and file uploads use their own digest-based deduplication.
func TestBackupRouteIdempotency(t *testing.T) {
	mux := http.NewServeMux()
	lib := &backup.Library{}
	RegisterBackupLibraryRoutes(mux, lib)
	RegisterBackupWorkloadRoutes(mux, &systemd.Runtime{}, lib)
	RegisterBackupPlanRoutes(mux, &backup.Controller{})
	for _, group := range []struct {
		method   string
		required bool
		paths    []string
	}{
		{"POST", true, []string{
			"backup-system/switch-v2",
			"backup-storage/reconcile", "backup-imports", "backup-imports/i/commit",
			"backup-plans", "backup-plans/p/enable", "backup-plans/p/disable", "backup-plans/p/run", "backup-plans/p/delete", "backup-plans/p/cleanup",
			"backup-batches/b/cancel", "backup-batches/b/retry", "backup-attempts/a/reconcile", "backup-attempts/a/resolve",
			"workload-backups/b/verify", "workload-backups/b/download", "workload-backups/b/delete",
			"workloads/w/backups", "workloads/w/restore/verification", "workloads/w/restore/reconcile",
			"project-templates/t/versions/1/backup-approval",
		}},
		{"PUT", true, []string{"backup-plans/p", "workload-backups/b/protection", "project-templates/t/backup-config"}},
		{"DELETE", true, []string{"backup-imports/i"}},
		{"GET", false, []string{"backup-system/status", "backup-plans", "backup-imports/i", "workload-backups/b", "workloads/w/restore", "project-templates/t/backup-config"}},
		{"PUT", false, []string{"backup-imports/i/files/0"}},
		{"POST", false, []string{
			"backup-system/switch-v2/preview",
			"backup-storage/reconcile-preview", "backup-imports/preview", "backup-plans/p/preview", "backup-plans/p/cleanup-preview",
			"backup-batches/b/retry-preview", "backup-attempts/a/resolve-preview",
			"workload-backups/b/download-preview", "workload-backups/b/delete-preview", "workloads/w/backup-preview",
			"workloads/w/remove-preview", "project-templates/t/versions/1/backup-approval/preview",
		}},
	} {
		for _, path := range group.paths {
			req := httptest.NewRequest(group.method, "/api/v1/"+path, nil)
			if _, pattern := mux.Handler(req); pattern == "" {
				t.Errorf("unregistered route: %s %s", group.method, path)
			}
			if requiresKey(req) != group.required {
				t.Errorf("%s %s: expected key required=%t", group.method, path, group.required)
			}
		}
	}
}

func TestM7RequiresAuthenticationBeforeRequestAdmission(t *testing.T) {
	db, err := store.Open(t.Context(), filepath.Join(t.TempDir(), "index.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	handler := NewManagementRouter(db, "private", slog.Default(), func(mux *http.ServeMux) {
		lib := &backup.Library{}
		RegisterBackupLibraryRoutes(mux, lib)
		RegisterBackupWorkloadRoutes(mux, &systemd.Runtime{}, lib)
		RegisterBackupPlanRoutes(mux, &backup.Controller{})
	})
	for method, routes := range map[string][]string{
		"GET":    {"backup-system/status", "backup-requests/k", "backup-storage", "backup-operations/o", "backup-plans", "backup-batches", "workloads/w/backup-options", "workload-backups/b", "workload-backups/b/events", "workload-backups/b/restore-options", "project-templates/t/backup-config", "backup-imports/u"},
		"POST":   {"backup-system/switch-v2", "backup-storage/reconcile", "backup-plans/p/run", "backup-plans/p/cleanup", "backup-batches/b/retry", "backup-attempts/a/reconcile", "backup-attempts/a/resolve", "workloads/w/backups", "workloads/w/restore/verification", "workloads/w/restore/reconcile", "workload-backups/b/download", "workload-backups/b/delete", "backup-imports", "backup-imports/u/commit", "project-templates/t/versions/1/backup-approval"},
		"PUT":    {"workload-backups/b/protection", "backup-imports/u/files/0", "project-templates/t/backup-config"},
		"DELETE": {"backup-imports/u"},
	} {
		for _, route := range routes {
			req := httptest.NewRequest(method, "/api/v1/"+route, nil)
			req.Header.Set("Idempotency-Key", uuid.NewString())
			res := httptest.NewRecorder()
			handler.ServeHTTP(res, req)
			if res.Code != http.StatusUnauthorized {
				t.Errorf("%s %s: %d", method, route, res.Code)
			}
		}
	}
	var keys int
	if err := db.QueryRow("SELECT count(*) FROM backup_requests").Scan(&keys); err != nil || keys != 0 {
		t.Fatal("unauthenticated request reserved a key", keys, err)
	}
}
