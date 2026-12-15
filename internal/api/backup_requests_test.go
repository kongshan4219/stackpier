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
		"GET":    {"backup-requests/k", "backup-storage", "backup-operations/o", "backup-plans", "backup-batches", "workloads/w/backup-options", "workload-backups/b", "workload-backups/b/events", "workload-backups/b/restore-options", "project-templates/t/versions/1/backup-definition", "backup-imports/u"},
		"POST":   {"backup-storage/reconcile", "backup-plans/p/run", "backup-plans/p/cleanup", "backup-batches/b/retry", "backup-attempts/a/reconcile", "backup-attempts/a/resolve", "workloads/w/backups", "workloads/w/restore/cleanup", "workload-backups/b/download", "workload-backups/b/delete", "workload-backups/b/recover-template", "backup-imports", "backup-imports/u/commit"},
		"PUT":    {"workload-backups/b/protection", "backup-imports/u/files/0"},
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
