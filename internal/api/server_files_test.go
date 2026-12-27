package api_test

import (
	"net/http"
	"path/filepath"
	"testing"

	"github.com/kongshan4219/stackpier/internal/api"
	"github.com/kongshan4219/stackpier/internal/server"
	"github.com/kongshan4219/stackpier/internal/store"
)

func TestServerFiles(t *testing.T) {
	db, err := store.Open(t.Context(), filepath.Join(t.TempDir(), "files.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	svc := server.NewService(server.NewRepository(db), &apiMockExecutor{}, 30, 10, nil)
	h := api.NewRouter("key", nil, func(m *http.ServeMux) { api.RegisterServerRoutes(m, svc) })
	for _, tc := range []struct {
		key, body string
		status    int
	}{
		{"", `{"path":"/"}`, 401}, {"key", `{"path":"/a/../etc"}`, 400}, {"key", `{"path":"/"}`, 404},
	} {
		r := doJSONRequest(t, h, "POST", "/api/v1/servers/missing/files/list", tc.key, tc.body)
		if r.Code != tc.status {
			t.Fatalf("want %d got %d %s", tc.status, r.Code, r.Body)
		}
	}
}
