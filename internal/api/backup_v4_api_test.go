package api_test

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	"github.com/google/uuid"

	"github.com/kongshan4219/stackpier/internal/api"
	"github.com/kongshan4219/stackpier/internal/backup"
	"github.com/kongshan4219/stackpier/internal/config"
	"github.com/kongshan4219/stackpier/internal/server"
	"github.com/kongshan4219/stackpier/internal/store"
)

func TestBackupV4APIEndpoints(t *testing.T) {
	dir := t.TempDir()
	primary := filepath.Join(dir, "primary")
	indep := filepath.Join(dir, "indep")
	_ = os.MkdirAll(primary, 0o700)
	_ = os.MkdirAll(indep, 0o700)

	dbPath := filepath.Join(dir, "data", "stackpier.db")
	_ = os.MkdirAll(filepath.Dir(dbPath), 0o700)
	db, err := store.Open(t.Context(), dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	cfg := config.Config{
		ListenAddr:           ":8080",
		DataDir:              filepath.Join(dir, "data"),
		DBPath:               dbPath,
		MasterKey:            "0123456789abcdef0123456789abcdef",
		WorkloadBackupDir:    primary,
		BackupIndependentDir: indep,
		BackupLimits:         config.DefaultBackupLimits(),
	}
	lib, err := backup.OpenLibrary(t.Context(), db, cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer lib.Close()

	tplID := uuid.NewString()
	srvRepo := server.NewRepository(db)
	srvSvc := server.NewService(srvRepo, nil, 30, 10, nil)
	cacheRoot := "/data/stackpier-cache"
	srv, err := srvSvc.Create(t.Context(), server.CreateInput{
		Name:            "s1",
		Host:            "192.0.2.1",
		Username:        "root",
		AuthType:        "password",
		SSHSecret:       "secret",
		BackupCacheRoot: &cacheRoot,
	})
	if err != nil {
		t.Fatal(err)
	}
	wlID := uuid.NewString()
	if _, err := db.Exec(`INSERT INTO project_templates(template_name,template_id) VALUES('demo',?)`, tplID); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO workloads(id,server_id,template_id,slug,name,type,spec_json,desired_state,created_at,updated_at)
		VALUES(?,?,?,'demo','demo','docker_compose','{}','running','t','t')`, wlID, srv.ID, tplID); err != nil {
		t.Fatal(err)
	}

	router := api.NewManagementRouter(db, cfg.MasterKey, nil, func(mux *http.ServeMux) {
		api.RegisterBackupLibraryRoutes(mux, lib)
		mux.HandleFunc("GET /api/v1/workloads/{id}/backup-config", func(w http.ResponseWriter, req *http.Request) {
			c, err := backup.LoadWorkloadBackupConfig(req.Context(), lib.DB(), req.PathValue("id"))
			if err != nil {
				api.WriteError(w, err)
				return
			}
			api.WriteData(w, 200, c)
		})
		mux.HandleFunc("PUT /api/v1/workloads/{id}/backup-config", func(w http.ResponseWriter, req *http.Request) {
			var in backup.WorkloadBackupConfigInput
			if err := api.DecodeJSON(w, req, &in); err != nil {
				api.WriteError(w, err)
				return
			}
			c, err := backup.SaveWorkloadBackupConfig(req.Context(), lib.DB(), req.PathValue("id"), in)
			if err != nil {
				api.WriteError(w, err)
				return
			}
			api.WriteData(w, 200, c)
		})
	})

	doReq := func(method, path string, body any, idemp string) *httptest.ResponseRecorder {
		var buf bytes.Buffer
		if body != nil {
			_ = json.NewEncoder(&buf).Encode(body)
		}
		req := httptest.NewRequest(method, path, &buf)
		req.Header.Set("Authorization", "Bearer "+cfg.MasterKey)
		if body != nil {
			req.Header.Set("Content-Type", "application/json")
		}
		if idemp != "" {
			req.Header.Set("Idempotency-Key", idemp)
		}
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, req)
		return rec
	}

	// 1. Inspect paths endpoint reports dual-disk mode and space.
	r := doReq("POST", "/api/v1/backup-storage/inspect-paths", map[string]any{
		"workload_backup_dir":    primary,
		"backup_independent_dir": indep,
	}, uuid.NewString())
	if r.Code != 200 || !bytes.Contains(r.Body.Bytes(), []byte(`"storage_mode":"dual"`)) {
		t.Fatalf("inspect-paths failed: %d %s", r.Code, r.Body.String())
	}

	// 2. Storage overview reports dual mode.
	r = doReq("GET", "/api/v1/backup-storage", nil, "")
	if r.Code != 200 || !bytes.Contains(r.Body.Bytes(), []byte(`"storage_mode":"dual"`)) {
		t.Fatalf("backup-storage failed: %d %s", r.Code, r.Body.String())
	}

	// 3. Workload backup config GET/PUT with idempotency & revision check.
	r = doReq("GET", "/api/v1/workloads/"+wlID+"/backup-config", nil, "")
	if r.Code != 200 || !bytes.Contains(r.Body.Bytes(), []byte(`"compression":"gzip"`)) {
		t.Fatalf("get backup-config failed: %d %s", r.Code, r.Body.String())
	}
	r = doReq("PUT", "/api/v1/workloads/"+wlID+"/backup-config", map[string]any{
		"revision":            1,
		"compression":         "none",
		"cache_enabled":       true,
		"max_bytes":           10 << 30,
		"export_timeout_sec":  3600,
		"archive_timeout_sec": 7200,
	}, uuid.NewString())
	if r.Code != 200 || !bytes.Contains(r.Body.Bytes(), []byte(`"compression":"none"`)) {
		t.Fatalf("put backup-config failed: %d %s", r.Code, r.Body.String())
	}
	// Stale revision must return 409.
	r = doReq("PUT", "/api/v1/workloads/"+wlID+"/backup-config", map[string]any{
		"revision":    1,
		"compression": "gzip",
	}, uuid.NewString())
	if r.Code != 409 {
		t.Fatalf("expected 409 on stale revision, got %d %s", r.Code, r.Body.String())
	}

	// 4. Legacy convert preview succeeds cleanly with mode=none.
	r = doReq("POST", "/api/v1/backup-storage/legacy-convert-preview", map[string]any{}, uuid.NewString())
	if r.Code != 200 || !bytes.Contains(r.Body.Bytes(), []byte(`"mode":"none"`)) {
		t.Fatalf("legacy-convert-preview failed: %d %s", r.Code, r.Body.String())
	}
}
