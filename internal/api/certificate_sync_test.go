package api

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"math/big"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/kongshan4219/stackpier/internal/certificate"
	"github.com/kongshan4219/stackpier/internal/certificate/material"
	certsync "github.com/kongshan4219/stackpier/internal/certificate/sync"
	"github.com/kongshan4219/stackpier/internal/config"
	"github.com/kongshan4219/stackpier/internal/remote"
	"github.com/kongshan4219/stackpier/internal/server"
	"github.com/kongshan4219/stackpier/internal/store"
	"github.com/kongshan4219/stackpier/internal/systemd"
	"github.com/kongshan4219/stackpier/internal/task"
)

type apiFakeRemote struct{}

func (apiFakeRemote) Sync(ctx context.Context, _ remote.Target, req certsync.RemoteSyncRequest) (certsync.RemoteSyncResult, error) {
	files, proceed, err := req.PrepareUpload(ctx, true, "", req.NewDirectoryIdentity)
	if err != nil {
		return certsync.RemoteSyncResult{}, err
	}
	if !proceed {
		return certsync.RemoteSyncResult{Status: certsync.ResultSuperseded}, nil
	}
	_ = files
	return certsync.RemoteSyncResult{
		Status:            certsync.ResultSynced,
		DeliveryID:        req.DeliveryID,
		DirectoryIdentity: req.NewDirectoryIdentity,
		FirstDelivery:     true,
		UploadSent:        true,
	}, nil
}

func (apiFakeRemote) Reconcile(context.Context, remote.Target, certsync.RemoteReconcileRequest) (certsync.RemoteReconcileResult, error) {
	return certsync.RemoteReconcileResult{Status: "not_written"}, nil
}

func TestCertificateSyncHTTPContractAndProtection(t *testing.T) {
	dir := t.TempDir()
	db, err := store.Open(t.Context(), filepath.Join(dir, "stackpier.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	// Create minimal synthetic CA + cert record.
	now := time.Now().Add(-time.Hour)
	rootKey, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	rootTmpl := &x509.Certificate{
		SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "API Root"},
		NotBefore: now, NotAfter: now.Add(365 * 24 * time.Hour),
		KeyUsage: x509.KeyUsageCertSign, BasicConstraintsValid: true, IsCA: true,
	}
	rootDER, _ := x509.CreateCertificate(rand.Reader, rootTmpl, rootTmpl, &rootKey.PublicKey, rootKey)
	rootCert, _ := x509.ParseCertificate(rootDER)
	roots := x509.NewCertPool()
	roots.AddCert(rootCert)

	cfg := config.Config{DataDir: dir, ArtifactDir: filepath.Join(dir, "artifacts"), MasterKey: "test-master-key-1234567890"}
	srvRepo := server.NewRepository(db)
	srvSvc := server.NewService(srvRepo, nil, 30, 5, nil)
	workloads := systemd.New(db, cfg, srvRepo, nil, nil)
	certs := certificate.New(db, dir, certificate.Options{Roots: roots})
	if err := certs.Initialize(); err != nil {
		t.Fatal(err)
	}
	syncSvc := certsync.New(db, certs.Material(), srvRepo, workloads.Tasks, nil, certsync.Options{RemoteHook: apiFakeRemote{}})
	workloads.Tasks.SetRunner(task.RunnerFunc(func(ctx context.Context, exec *task.Execution) (task.ExecutionResult, error) {
		if exec.Task.Action == task.ActionCertificateSync {
			return syncSvc.RunTask(ctx, exec)
		}
		return workloads.Operations.Run(ctx, exec)
	}))
	if err := workloads.Start(t.Context()); err != nil {
		t.Fatal(err)
	}
	defer func() {
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		_ = workloads.Tasks.Stop(ctx)
		workloads.Deletions.Close()
		_ = workloads.Projects.Shutdown()
	}()

	handler := NewManagementRouter(db, cfg.MasterKey, nil, func(mux *http.ServeMux) {
		RegisterCertificateRoutes(mux, certs)
		RegisterCertificateSyncRoutes(mux, syncSvc)
		RegisterServerRoutes(mux, srvSvc)
		RegisterSystemdRoutes(mux, workloads)
	})

	do := func(method, path string, body any, key string, auth bool) *httptest.ResponseRecorder {
		var buf bytes.Buffer
		if body != nil {
			_ = json.NewEncoder(&buf).Encode(body)
		}
		req := httptest.NewRequest(method, path, &buf)
		if body != nil {
			req.Header.Set("Content-Type", "application/json")
		}
		if key != "" {
			req.Header.Set("Idempotency-Key", key)
		}
		if auth {
			req.Header.Set("Authorization", "Bearer "+cfg.MasterKey)
		}
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		return rec
	}

	// Unauthenticated request returns 401.
	if rec := do("GET", "/api/v1/certificate-sync-requests/"+uuid.NewString(), nil, "", false); rec.Code != 401 {
		t.Fatalf("expected 401 without auth, got %d", rec.Code)
	}

	// Register trusted server + unpublished certificate.
	rootDir := "/opt/stackpier"
	srv, err := srvSvc.Create(t.Context(), server.CreateInput{
		Name: "Edge-A", Host: "10.0.0.10", Username: "root",
		AuthType: remote.AuthTypePassword, SSHSecret: "pw", ManagedRoot: &rootDir,
	})
	if err != nil {
		t.Fatal(err)
	}
	_, _ = db.Exec(`UPDATE servers SET host_key_fingerprint='SHA256:edgeA', status='online' WHERE id=?`, srv.ID)

	certID := uuid.NewString()
	defJSON, _ := json.Marshal(certificate.Definition{
		ID: certID, Name: "Edge Wildcard", Revision: 1, DirectoryName: "edge.example.com",
		Source: "import", PrimaryDomain: "edge.example.com", AdditionalDomains: []string{"*.edge.example.com"},
		KeyAlgorithm: "ec_p256", RenewBeforeDays: 15,
	})
	nowStr := time.Now().UTC().Format(time.RFC3339Nano)
	if _, err := db.Exec(`INSERT INTO certificates(id,name,directory_name,source,revision,auto_renew,config_json,created_at,updated_at) VALUES(?,'Edge Wildcard','edge.example.com','import',1,0,?,?,?)`, certID, string(defJSON), nowStr, nowStr); err != nil {
		t.Fatal(err)
	}

	// Strict JSON rejects unknown fields and explicit null.
	if rec := do("POST", "/api/v1/certificates/"+certID+"/sync-targets/preview", map[string]any{
		"revision": 1, "server_ids": []string{srv.ID}, "auto_sync": true, "sync_now": false, "extra": 1,
	}, "", true); rec.Code != 400 {
		t.Fatalf("expected 400 for unknown field, got %d %s", rec.Code, rec.Body.String())
	}

	// Preview + Add target.
	prevRec := do("POST", "/api/v1/certificates/"+certID+"/sync-targets/preview", map[string]any{
		"revision": 1, "server_ids": []string{srv.ID}, "auto_sync": true, "sync_now": false,
	}, "", true)
	if prevRec.Code != 200 || prevRec.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("preview failed: %d %s", prevRec.Code, prevRec.Body.String())
	}
	var prevEnv struct {
		Data certsync.Preview `json:"data"`
	}
	_ = json.Unmarshal(prevRec.Body.Bytes(), &prevEnv)
	if prevEnv.Data.ConfirmToken == "" || len(prevEnv.Data.Scope.Targets) != 1 || prevEnv.Data.Scope.Targets[0].Directory != "/opt/stackpier/cert/edge.example.com" {
		t.Fatalf("unexpected preview: %+v", prevEnv.Data)
	}

	idemKey := uuid.NewString()
	addRec := do("POST", "/api/v1/certificates/"+certID+"/sync-targets", map[string]any{
		"revision": 1, "server_ids": []string{srv.ID}, "auto_sync": true, "sync_now": false, "confirm_token": prevEnv.Data.ConfirmToken,
	}, idemKey, true)
	if addRec.Code != 201 {
		t.Fatalf("add failed: %d %s", addRec.Code, addRec.Body.String())
	}
	var addEnv struct {
		Data certsync.AddResult `json:"data"`
	}
	_ = json.Unmarshal(addRec.Body.Bytes(), &addEnv)
	targetID := addEnv.Data.Targets[0].ID

	// Lookup receipt via GET /certificate-sync-requests/{key}.
	reqRec := do("GET", "/api/v1/certificate-sync-requests/"+idemKey, nil, "", true)
	if reqRec.Code != 200 {
		t.Fatalf("request lookup failed: %d %s", reqRec.Code, reqRec.Body.String())
	}

	// List by certificate and by server.
	if rec := do("GET", "/api/v1/certificates/"+certID+"/sync-targets", nil, "", true); rec.Code != 200 {
		t.Fatalf("list by cert failed: %d", rec.Code)
	}
	if rec := do("GET", "/api/v1/servers/"+srv.ID+"/certificate-sync-targets", nil, "", true); rec.Code != 200 {
		t.Fatalf("list by server failed: %d", rec.Code)
	}

	// Server delete-preview blocks with sync_targets_exist (and omits delete_token).
	sDelPrev := do("POST", "/api/v1/servers/"+srv.ID+"/delete-preview", nil, "", true)
	if sDelPrev.Code != 200 {
		t.Fatalf("server delete-preview failed: %d %s", sDelPrev.Code, sDelPrev.Body.String())
	}
	var sDelEnv struct {
		Data server.DeletePreview `json:"data"`
	}
	_ = json.Unmarshal(sDelPrev.Body.Bytes(), &sDelEnv)
	if sDelEnv.Data.Token != "" || len(sDelEnv.Data.Blockers) == 0 || sDelEnv.Data.Blockers[0]["reason"] != "sync_targets_exist" {
		t.Fatalf("expected server delete blocker sync_targets_exist, got %+v", sDelEnv.Data)
	}

	// Certificate delete-preview blocks with sync_targets_exist.
	cDelPrev := do("POST", "/api/v1/certificates/"+certID+"/delete/preview", map[string]any{"revision": 1}, "", true)
	if cDelPrev.Code != 200 {
		t.Fatalf("cert delete-preview failed: %d %s", cDelPrev.Code, cDelPrev.Body.String())
	}
	var cDelEnv struct {
		Data certificate.Preview `json:"data"`
	}
	_ = json.Unmarshal(cDelPrev.Body.Bytes(), &cDelEnv)
	if cDelEnv.Data.ConfirmToken != "" || len(cDelEnv.Data.Blockers) == 0 {
		t.Fatalf("expected cert delete blocker, got %+v", cDelEnv.Data)
	}

	// Server PATCH managed_root returns 409 sync_targets_exist.
	if rec := do("PATCH", "/api/v1/servers/"+srv.ID, map[string]any{"managed_root": "/opt/other"}, "", true); rec.Code != 409 {
		t.Fatalf("expected 409 patching managed_root, got %d %s", rec.Code, rec.Body.String())
	}

	// Disable auto_sync without preview succeeds; re-enable requires preview.
	if rec := do("PATCH", "/api/v1/certificates/"+certID+"/sync-targets/"+targetID, map[string]any{
		"revision": 1, "auto_sync": false,
	}, uuid.NewString(), true); rec.Code != 200 {
		t.Fatalf("disable auto_sync failed: %d %s", rec.Code, rec.Body.String())
	}
	if rec := do("PATCH", "/api/v1/certificates/"+certID+"/sync-targets/"+targetID, map[string]any{
		"revision": 2, "auto_sync": true,
	}, uuid.NewString(), true); rec.Code != 409 {
		t.Fatalf("enable auto_sync without confirm_token should fail with 409, got %d", rec.Code)
	}

	// Delete target returns 200 {deleted: true}, after which server delete-preview has no sync_targets_exist blocker.
	if rec := do("DELETE", "/api/v1/certificates/"+certID+"/sync-targets/"+targetID+"?revision=2", nil, uuid.NewString(), true); rec.Code != 200 {
		t.Fatalf("delete target failed: %d %s", rec.Code, rec.Body.String())
	}
	sDelPrev2 := do("POST", "/api/v1/servers/"+srv.ID+"/delete-preview", nil, "", true)
	var sDelEnv2 struct {
		Data server.DeletePreview `json:"data"`
	}
	_ = json.Unmarshal(sDelPrev2.Body.Bytes(), &sDelEnv2)
	if sDelEnv2.Data.Token == "" {
		t.Fatalf("expected delete_token after removing sync target, got blockers=%+v", sDelEnv2.Data.Blockers)
	}
	_ = hex.EncodeToString(sha256.New().Sum(nil))
	_ = pem.Block{}
	_ = material.Input{}
}
