package api_test

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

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

func TestBackupV4StorageMigrationAndLegacyConversion(t *testing.T) {
	dir := t.TempDir()
	dataDir := filepath.Join(dir, "data")
	dbPath := filepath.Join(dataDir, "stackpier.db")
	artifactDir := filepath.Join(dir, "artifacts")
	primary := filepath.Join(dir, "primary")
	newPrimary := filepath.Join(dir, "primary-new")
	destA := filepath.Join(dir, "dest-a")
	destB := filepath.Join(dir, "dest-b")
	for _, p := range []string{dataDir, artifactDir, primary, newPrimary, destA, destB} {
		if err := os.MkdirAll(p, 0o700); err != nil {
			t.Fatal(err)
		}
	}

	db, err := store.Open(t.Context(), dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	cfgPath := filepath.Join(dir, "config.json")
	cfg := config.Config{
		ListenAddr:                "127.0.0.1:8080",
		DataDir:                   dataDir,
		DBPath:                    dbPath,
		ArtifactDir:               artifactDir,
		MasterKey:                 "0123456789abcdef0123456789abcdef",
		MaxArtifactSizeBytes:      config.MinMaxArtifactSizeBytes,
		MonitorDefaultIntervalSec: config.MinMonitorIntervalSec,
		MonitorRetentionDays:      config.MinMonitorRetentionDays,
		DeployTimeoutSec:          60,
		ComposeWaitTimeoutSec:     30,
		ProbeTimeoutSec:           config.MinProbeTimeoutSec,
		TaskMaxConcurrency:        config.MinTaskMaxConcurrency,
		TaskOutputMaxBytes:        config.MinTaskOutputMaxBytes,
		WorkloadBackupDir:         primary,
		BackupDestinations: []config.BackupDestination{
			{ID: "dest-a", Kind: "directory", Path: destA, MinFreeBytes: 1},
			{ID: "dest-b", Kind: "directory", Path: destB, MinFreeBytes: 1},
		},
		BackupWebhooks: []config.BackupWebhook{},
		BackupLimits:   config.DefaultBackupLimits(),
	}
	rawCfg, err := json.MarshalIndent(cfg, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(cfgPath, rawCfg, 0o600); err != nil {
		t.Fatal(err)
	}

	lib, err := backup.OpenLibrary(t.Context(), db, cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer lib.Close()

	// Seed an existing archive marker in both primary and legacy destinations after store init.
	seedPri := filepath.Join(primary, "legacy-marker.txt")
	seedDestA := filepath.Join(destA, "archive-a.tar.gz")
	seedDestB := filepath.Join(destB, "archive-b.tar.gz")
	if err := os.WriteFile(seedPri, []byte("primary-data"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(seedDestA, []byte("dest-a-data"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(seedDestB, []byte("dest-b-data"), 0o600); err != nil {
		t.Fatal(err)
	}

	// Ensure backup_stores rows exist for legacy destinations so conversion can update roles.
	now := time.Now().UTC().Format(time.RFC3339Nano)
	for _, d := range cfg.BackupDestinations {
		var exists int
		_ = db.QueryRow(`SELECT count(*) FROM backup_stores WHERE destination_id=?`, d.ID).Scan(&exists)
		if exists == 0 {
			if _, err := db.Exec(`INSERT INTO backup_stores(id,role,destination_id,root,device,mount_point,identity,applied_sequence,status,reason,updated_at)
				VALUES(?, 'destination', ?, ?, 'dev', '/', 'id', 0, 'ready', '', ?)`, uuid.NewString(), d.ID, d.Path, now); err != nil {
				t.Fatal(err)
			}
		}
	}

	sysSettings := api.NewSystemSettings(cfgPath, cfg, nil, nil)
	lib.SetConfigUpdater(sysSettings.UpdateProgrammatic)

	router := api.NewManagementRouter(db, cfg.MasterKey, nil, func(mux *http.ServeMux) {
		api.RegisterBackupLibraryRoutes(mux, lib)
	})
	doReq := func(method, path string, body any) *httptest.ResponseRecorder {
		var buf bytes.Buffer
		if body != nil {
			_ = json.NewEncoder(&buf).Encode(body)
		}
		req := httptest.NewRequest(method, path, &buf)
		req.Header.Set("Authorization", "Bearer "+cfg.MasterKey)
		if body != nil {
			req.Header.Set("Content-Type", "application/json")
		}
		req.Header.Set("Idempotency-Key", uuid.NewString())
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, req)
		return rec
	}

	// 1. Storage migration preview -> execute -> poll -> verify switch -> rollback.
	prevResp := doReq("POST", "/api/v1/backup-storage/migrate-preview", map[string]any{
		"target_role": "primary",
		"new_path":    newPrimary,
	})
	if prevResp.Code != 200 {
		t.Fatalf("migrate-preview failed: %d %s", prevResp.Code, prevResp.Body.String())
	}
	var prevOut struct {
		Data struct {
			ConfirmToken string `json:"confirm_token"`
			Blockers     []any  `json:"blockers"`
		} `json:"data"`
	}
	if err := json.Unmarshal(prevResp.Body.Bytes(), &prevOut); err != nil || prevOut.Data.ConfirmToken == "" || len(prevOut.Data.Blockers) != 0 {
		t.Fatalf("unexpected migrate-preview payload: %s", prevResp.Body.String())
	}

	migResp := doReq("POST", "/api/v1/backup-storage/migrate", map[string]any{
		"target_role":   "primary",
		"new_path":      newPrimary,
		"confirm_token": prevOut.Data.ConfirmToken,
	})
	if migResp.Code != 202 {
		t.Fatalf("migrate failed: %d %s", migResp.Code, migResp.Body.String())
	}
	var migOut struct {
		Data struct {
			OperationID string `json:"operation_id"`
		} `json:"data"`
	}
	if err := json.Unmarshal(migResp.Body.Bytes(), &migOut); err != nil || migOut.Data.OperationID == "" {
		t.Fatalf("unexpected migrate response: %s", migResp.Body.String())
	}
	opID := migOut.Data.OperationID

	deadline := time.Now().Add(10 * time.Second)
	status := ""
	for time.Now().Before(deadline) {
		r := doReq("GET", "/api/v1/backup-operations/"+opID, nil)
		if r.Code != 200 {
			t.Fatalf("poll operation failed: %d %s", r.Code, r.Body.String())
		}
		var opOut struct {
			Data struct {
				Status string `json:"status"`
				Reason string `json:"reason"`
			} `json:"data"`
		}
		_ = json.Unmarshal(r.Body.Bytes(), &opOut)
		status = opOut.Data.Status
		if status == "succeeded" || status == "failed" {
			if status == "failed" {
				t.Fatalf("migration failed: %s", r.Body.String())
			}
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if status != "succeeded" {
		t.Fatalf("migration did not succeed, status=%s", status)
	}

	// Verify file copied, source untouched, backup_stores & config.json switched.
	copied, err := os.ReadFile(filepath.Join(newPrimary, "legacy-marker.txt"))
	if err != nil || string(copied) != "primary-data" {
		t.Fatalf("copied marker mismatch: %q %v", string(copied), err)
	}
	if _, err := os.Stat(seedPri); err != nil {
		t.Fatalf("source directory must remain untouched: %v", err)
	}
	var rootAfter string
	if err := db.QueryRow(`SELECT root FROM backup_stores WHERE role='primary'`).Scan(&rootAfter); err != nil || rootAfter != filepath.Clean(newPrimary) {
		t.Fatalf("backup_stores.root not switched: got %q err=%v", rootAfter, err)
	}
	snapAfter, err := config.LoadSnapshot(cfgPath)
	if err != nil || snapAfter.Resolved.WorkloadBackupDir != filepath.Clean(newPrimary) {
		t.Fatalf("config.json not switched: %q err=%v", snapAfter.Resolved.WorkloadBackupDir, err)
	}

	// Rollback switches both backup_stores & config.json back.
	rbResp := doReq("POST", "/api/v1/backup-storage/migrate-rollback", map[string]any{"operation_id": opID})
	if rbResp.Code != 200 || !strings.Contains(rbResp.Body.String(), `"rolled_back":true`) {
		t.Fatalf("migrate-rollback failed: %d %s", rbResp.Code, rbResp.Body.String())
	}
	var rootReverted string
	if err := db.QueryRow(`SELECT root FROM backup_stores WHERE role='primary'`).Scan(&rootReverted); err != nil || rootReverted != filepath.Clean(primary) {
		t.Fatalf("backup_stores.root not reverted: got %q err=%v", rootReverted, err)
	}
	snapReverted, err := config.LoadSnapshot(cfgPath)
	if err != nil || snapReverted.Resolved.WorkloadBackupDir != filepath.Clean(primary) {
		t.Fatalf("config.json not reverted: %q err=%v", snapReverted.Resolved.WorkloadBackupDir, err)
	}

	// 2. Legacy conversion with 2 destinations: promote dest-a, mark dest-b legacy_readonly, keep all archives.
	convPrev := doReq("POST", "/api/v1/backup-storage/legacy-convert-preview", map[string]any{})
	if convPrev.Code != 200 || !strings.Contains(convPrev.Body.String(), `"mode":"manual_select"`) {
		t.Fatalf("legacy-convert-preview failed: %d %s", convPrev.Code, convPrev.Body.String())
	}
	var convPrevOut struct {
		Data struct {
			ConfirmToken string `json:"confirm_token"`
		} `json:"data"`
	}
	_ = json.Unmarshal(convPrev.Body.Bytes(), &convPrevOut)

	convResp := doReq("POST", "/api/v1/backup-storage/legacy-convert", map[string]any{
		"confirm_token":           convPrevOut.Data.ConfirmToken,
		"selected_destination_id": "dest-a",
		"simplify_plans":          true,
	})
	if convResp.Code != 200 {
		t.Fatalf("legacy-convert failed: %d %s", convResp.Code, convResp.Body.String())
	}
	var convOut struct {
		Data backup.LegacyConversionResult `json:"data"`
	}
	if err := json.Unmarshal(convResp.Body.Bytes(), &convOut); err != nil {
		t.Fatal(err)
	}
	if convOut.Data.StorageMode != "dual" || convOut.Data.IndependentDir != destA {
		t.Fatalf("unexpected conversion result: %+v", convOut.Data)
	}
	var roleA, roleB string
	if err := db.QueryRow(`SELECT role FROM backup_stores WHERE destination_id=?`, backup.IndependentDestinationID).Scan(&roleA); err != nil || roleA != "independent" {
		t.Fatalf("dest-a not promoted to independent: role=%q err=%v", roleA, err)
	}
	if err := db.QueryRow(`SELECT role FROM backup_stores WHERE destination_id='dest-b'`).Scan(&roleB); err != nil || roleB != "legacy_readonly" {
		t.Fatalf("dest-b not marked legacy_readonly: role=%q err=%v", roleB, err)
	}
	snapConv, err := config.LoadSnapshot(cfgPath)
	if err != nil || snapConv.Resolved.BackupIndependentDir != destA || len(snapConv.Resolved.BackupDestinations) != 1 || snapConv.Resolved.BackupDestinations[0].ID != "dest-b" {
		t.Fatalf("unexpected config after legacy conversion: %+v err=%v", snapConv.Resolved, err)
	}
	if _, err := os.Stat(seedDestA); err != nil {
		t.Fatalf("dest-a archive deleted: %v", err)
	}
	if _, err := os.Stat(seedDestB); err != nil {
		t.Fatalf("dest-b archive deleted: %v", err)
	}
}
