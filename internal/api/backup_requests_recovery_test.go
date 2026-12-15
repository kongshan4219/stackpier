package api

import (
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"github.com/google/uuid"

	"github.com/kongshan4219/stackpier/internal/apperr"
	"github.com/kongshan4219/stackpier/internal/store"
)

func TestRejectedDownloadCannotBecomeAcceptedOnReplay(t *testing.T) {
	db, err := store.Open(t.Context(), filepath.Join(t.TempDir(), "db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	handler := backupGuard(db, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		WriteError(w, apperr.New(409, apperr.CodeConflict, "stale", map[string]string{"reason": "preview_stale"}))
	}))
	key := uuid.NewString()
	for i := range 2 {
		req := httptest.NewRequest("POST", "/api/v1/workload-backups/item/download", strings.NewReader(`{"confirm_token":"stale"}`))
		req.Header.Set("Idempotency-Key", key)
		out := httptest.NewRecorder()
		handler.ServeHTTP(out, req)
		if out.Code != 409 || !strings.Contains(out.Body.String(), "preview_stale") {
			t.Fatalf("try %d: %d %s", i, out.Code, out.Body.String())
		}
	}
}
