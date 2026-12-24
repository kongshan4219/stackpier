package api

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"log/slog"
	"mime"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/kongshan4219/stackpier/internal/backup"
	"github.com/kongshan4219/stackpier/internal/config"
	"github.com/kongshan4219/stackpier/internal/store"
)

func TestBackupObjectDetailAndMemberGroupHTTPDownloads(t *testing.T) {
	ctx := context.Background()
	cfg := config.Config{DataDir: t.TempDir(), WorkloadBackupDir: t.TempDir(), BackupLimits: config.DefaultBackupLimits()}
	if err := os.Chmod(cfg.WorkloadBackupDir, 0o700); err != nil {
		t.Fatal(err)
	}
	cfg.BackupLimits.MinFreeBytes = 1
	copyDir := t.TempDir()
	if err := os.Chmod(copyDir, 0o700); err != nil {
		t.Fatal(err)
	}
	cfg.BackupDestinations = []config.BackupDestination{{ID: "disk", Kind: "directory", Path: copyDir, MinFreeBytes: 1}}
	db, err := store.Open(ctx, filepath.Join(cfg.DataDir, "db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	l, err := backup.OpenLibrary(ctx, db, cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()

	planID, batchID := uuid.NewString(), uuid.NewString()
	now := time.Now().UTC()
	saveOne := func(workloadName, filePath, content string) *backup.Record {
		t.Helper()
		sum := sha256.Sum256([]byte(content))
		rec, err := l.Save(ctx, backup.Record{
			AttemptID:    uuid.NewString(),
			BatchID:      batchID,
			PlanID:       planID,
			WorkloadID:   uuid.NewString(),
			WorkloadName: workloadName,
			ServerID:     uuid.NewString(),
			TemplateID:   uuid.NewString(),
			Version:      2,
			DataAt:       &now,
		}, []backup.Entry{
			{Type: "directory", Path: "empty_dir", Mode: 0o750},
			{Type: "file", Path: filePath, Size: int64(len(content)), SHA256: hex.EncodeToString(sum[:]), Mode: 0o640},
		}, func(_ string, _ int, w io.Writer) error {
			_, e := w.Write([]byte(content))
			return e
		})
		if err != nil {
			t.Fatal(err)
		}
		return rec
	}

	r1 := saveOne("MySQL 生产", "dump.sql", "SELECT 1;\n")
	r2 := saveOne("Nginx 网关", "conf/nginx.conf", "worker_processes auto;\n")
	rule := backup.Rule{ID: uuid.NewString(), MemberIDs: []string{"m1", "m2"}, Compression: "gzip", DestinationIDs: []string{"disk"}}
	arch, err := l.Archive(ctx, planID, batchID, rule, map[string]string{"m1": r1.ID, "m2": r2.ID})
	if err != nil {
		t.Fatal(err)
	}
	replica, err := l.Copy(ctx, arch.ID, "disk")
	if err != nil {
		t.Fatal(err)
	}

	const masterKey = "test-master-key-archive-download"
	router := NewManagementRouter(db, masterKey, slog.New(slog.NewTextHandler(io.Discard, nil)), func(mux *http.ServeMux) {
		RegisterBackupLibraryRoutes(mux, l)
	})
	srv := httptest.NewServer(router)
	defer srv.Close()

	doReq := func(method, path, body string) *http.Response {
		t.Helper()
		req, err := http.NewRequest(method, srv.URL+"/api/v1/"+path, strings.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Authorization", "Bearer "+masterKey)
		if body != "" {
			req.Header.Set("Content-Type", "application/json")
		}
		if method == http.MethodPost {
			req.Header.Set("Idempotency-Key", uuid.NewString())
		}
		resp, err := srv.Client().Do(req)
		if err != nil {
			t.Fatal(err)
		}
		return resp
	}

	// 1. GET /api/v1/backup-objects/{id}
	resp := doReq(http.MethodGet, "backup-objects/"+arch.ID, "")
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("object detail status = %d", resp.StatusCode)
	}
	var detailEnv struct {
		Data backup.ObjectDetail `json:"data"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&detailEnv); err != nil {
		t.Fatal(err)
	}
	if detailEnv.Data.Layout != backup.ArchiveLayoutIndependentMembers || len(detailEnv.Data.Members) != 2 {
		t.Fatalf("unexpected object detail: %+v", detailEnv.Data)
	}

	// 2. Single archive_member HTTP download with Chinese RFC 5987 filename & exact Content-Length
	pResp := doReq(http.MethodPost, "workload-backups/"+r1.ID+"/download-preview", `{"object_id":"`+replica.ID+`","mode":"archive_member"}`)
	defer pResp.Body.Close()
	if pResp.StatusCode != http.StatusOK {
		t.Fatalf("member preview status = %d", pResp.StatusCode)
	}
	var previewEnv struct {
		Data struct {
			Scope map[string]any `json:"scope"`
			Token string         `json:"confirm_token"`
		} `json:"data"`
	}
	if err := json.NewDecoder(pResp.Body).Decode(&previewEnv); err != nil {
		t.Fatal(err)
	}
	wantFilename := previewEnv.Data.Scope["download_filename"].(string)
	wantSize := int64(previewEnv.Data.Scope["download_size_bytes"].(float64))
	if !strings.Contains(wantFilename, "MySQL 生产") || !strings.HasSuffix(wantFilename, ".tar.gz") {
		t.Fatalf("unexpected member filename: %q", wantFilename)
	}

	dResp := doReq(http.MethodPost, "workload-backups/"+r1.ID+"/download", `{"object_id":"`+replica.ID+`","mode":"archive_member","confirm_token":"`+previewEnv.Data.Token+`"}`)
	defer dResp.Body.Close()
	if dResp.StatusCode != http.StatusOK {
		t.Fatalf("member download status = %d", dResp.StatusCode)
	}
	if dResp.Header.Get("Content-Type") != "application/gzip" {
		t.Fatalf("Content-Type = %q", dResp.Header.Get("Content-Type"))
	}
	if dResp.Header.Get("Content-Encoding") != "" {
		t.Fatalf("Content-Encoding must be empty, got %q", dResp.Header.Get("Content-Encoding"))
	}
	if dResp.Header.Get("Content-Length") != strconv.FormatInt(wantSize, 10) {
		t.Fatalf("Content-Length = %q, want %d", dResp.Header.Get("Content-Length"), wantSize)
	}
	_, params, err := mime.ParseMediaType(dResp.Header.Get("Content-Disposition"))
	if err != nil || params["filename"] != wantFilename {
		t.Fatalf("Content-Disposition = %q, params=%v err=%v", dResp.Header.Get("Content-Disposition"), params, err)
	}
	memberBytes, err := io.ReadAll(dResp.Body)
	if err != nil || int64(len(memberBytes)) != wantSize {
		t.Fatalf("member body len=%d want=%d err=%v", len(memberBytes), wantSize, err)
	}
	gz, err := gzip.NewReader(bytes.NewReader(memberBytes))
	if err != nil {
		t.Fatal(err)
	}
	tr := tar.NewReader(gz)
	var gotSQL string
	for {
		h, e := tr.Next()
		if e == io.EOF {
			break
		}
		if e != nil {
			t.Fatal(e)
		}
		if h.Name == "dump.sql" {
			b, _ := io.ReadAll(tr)
			gotSQL = string(b)
		}
	}
	gz.Close()
	if gotSQL != "SELECT 1;\n" {
		t.Fatalf("unexpected dump.sql content: %q", gotSQL)
	}

	// 3. Whole-group streaming TAR HTTP download
	gpResp := doReq(http.MethodPost, "backup-objects/"+arch.ID+"/download-preview", `{}`)
	defer gpResp.Body.Close()
	if gpResp.StatusCode != http.StatusOK {
		t.Fatalf("group preview status = %d", gpResp.StatusCode)
	}
	var gPreview struct {
		Data struct {
			Scope map[string]any `json:"scope"`
			Token string         `json:"confirm_token"`
		} `json:"data"`
	}
	if err := json.NewDecoder(gpResp.Body).Decode(&gPreview); err != nil {
		t.Fatal(err)
	}
	if gPreview.Data.Scope["download_filename"] != arch.ID+".tar" || gPreview.Data.Scope["download_format"] != backup.DownloadFormatTar {
		t.Fatalf("unexpected group preview scope: %+v", gPreview.Data.Scope)
	}

	gdResp := doReq(http.MethodPost, "backup-objects/"+arch.ID+"/download", `{"confirm_token":"`+gPreview.Data.Token+`"}`)
	defer gdResp.Body.Close()
	if gdResp.StatusCode != http.StatusOK {
		t.Fatalf("group download status = %d", gdResp.StatusCode)
	}
	if gdResp.Header.Get("Content-Type") != "application/x-tar" {
		t.Fatalf("group Content-Type = %q", gdResp.Header.Get("Content-Type"))
	}
	if gdResp.Header.Get("Content-Length") != "" {
		t.Fatalf("dynamic group TAR should omit Content-Length, got %q", gdResp.Header.Get("Content-Length"))
	}
	groupBytes, err := io.ReadAll(gdResp.Body)
	if err != nil {
		t.Fatal(err)
	}
	gtr := tar.NewReader(bytes.NewReader(groupBytes))
	var names []string
	for {
		h, e := gtr.Next()
		if e == io.EOF {
			break
		}
		if e != nil {
			t.Fatal(e)
		}
		names = append(names, h.Name)
	}
	if len(names) != 5 {
		t.Fatalf("expected 5 entries in group tar, got %v", names)
	}

	// 4. Invalid download mode rejected with 400
	badResp := doReq(http.MethodPost, "workload-backups/"+r1.ID+"/download-preview", `{"mode":"invalid"}`)
	defer badResp.Body.Close()
	if badResp.StatusCode != http.StatusBadRequest {
		t.Fatalf("invalid mode status = %d, want 400", badResp.StatusCode)
	}
}
