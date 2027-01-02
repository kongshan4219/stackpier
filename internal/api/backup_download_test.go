package api

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"mime"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/kongshan4219/stackpier/internal/backup"
	"github.com/kongshan4219/stackpier/internal/config"
	"github.com/kongshan4219/stackpier/internal/store"
)

func TestBackupLibraryHTTPDownloadHeadersAndProdMiddleware(t *testing.T) {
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
	planID, batchID := uuid.NewString(), uuid.NewString()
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

	const masterKey = "test-master-key-for-download-headers"
	router := NewManagementRouter(db, masterKey, slog.New(slog.NewTextHandler(io.Discard, nil)), func(mux *http.ServeMux) {
		RegisterBackupLibraryRoutes(mux, l)
	})
	srv := httptest.NewServer(router)
	defer srv.Close()

	doReq := func(method, path, body string, withKey bool) *http.Response {
		t.Helper()
		req, err := http.NewRequest(method, srv.URL+"/api/v1/"+path, strings.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Authorization", "Bearer "+masterKey)
		if body != "" {
			req.Header.Set("Content-Type", "application/json")
		}
		if withKey {
			req.Header.Set("Idempotency-Key", uuid.NewString())
		}
		resp, err := srv.Client().Do(req)
		if err != nil {
			t.Fatal(err)
		}
		return resp
	}

	// 1. Single file with Chinese + space filename.
	singleData := []byte("SELECT 1;\n")
	singleSum := sha256.Sum256(singleData)
	singleRec, err := l.Save(ctx, backup.Record{
		AttemptID: uuid.NewString(), PlanID: planID, BatchID: batchID, WorkloadID: uuid.NewString(),
		ServerID: uuid.NewString(), TemplateID: uuid.NewString(), Version: 1,
	}, []backup.Entry{{
		Type: "file", Path: "db/生产 备份.sql", Size: int64(len(singleData)),
		SHA256: hex.EncodeToString(singleSum[:]), Mode: 0o600,
	}}, func(_ string, _ int, w io.Writer) error {
		_, e := w.Write(singleData)
		return e
	})
	if err != nil {
		t.Fatal(err)
	}

	resp := doReq("POST", "workload-backups/"+singleRec.ID+"/download-preview", "{}", false)
	var singlePrev struct {
		Data struct {
			Token string `json:"confirm_token"`
			Scope struct {
				Filename string `json:"download_filename"`
				Format   string `json:"download_format"`
				Size     *int64 `json:"download_size_bytes"`
			} `json:"scope"`
		} `json:"data"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&singlePrev); err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if singlePrev.Data.Scope.Filename != "生产 备份.sql" || singlePrev.Data.Scope.Format != "raw" || singlePrev.Data.Scope.Size == nil || *singlePrev.Data.Scope.Size != int64(len(singleData)) {
		t.Fatalf("unexpected single preview: %+v", singlePrev.Data.Scope)
	}

	dlResp := doReq("POST", "workload-backups/"+singleRec.ID+"/download", `{"confirm_token":"`+singlePrev.Data.Token+`"}`, true)
	gotBody, err := io.ReadAll(dlResp.Body)
	dlResp.Body.Close()
	if err != nil || dlResp.StatusCode != 200 {
		t.Fatalf("single download status=%d err=%v", dlResp.StatusCode, err)
	}
	if dlResp.Header.Get("Content-Type") != "application/octet-stream" {
		t.Fatalf("single Content-Type = %q", dlResp.Header.Get("Content-Type"))
	}
	if dlResp.Header.Get("Content-Encoding") != "" {
		t.Fatalf("unexpected Content-Encoding = %q", dlResp.Header.Get("Content-Encoding"))
	}
	if dlResp.Header.Get("Content-Length") != "10" {
		t.Fatalf("single Content-Length = %q, want 10", dlResp.Header.Get("Content-Length"))
	}
	if dlResp.Header.Get("Cache-Control") != "no-store" || dlResp.Header.Get("X-Content-Type-Options") != "nosniff" {
		t.Fatalf("missing security headers: %v", dlResp.Header)
	}
	_, params, err := mime.ParseMediaType(dlResp.Header.Get("Content-Disposition"))
	if err != nil || params["filename"] != "生产 备份.sql" {
		t.Fatalf("Content-Disposition = %q, params=%v err=%v", dlResp.Header.Get("Content-Disposition"), params, err)
	}
	if !bytes.Equal(gotBody, singleData) {
		t.Fatalf("single body mismatch: %q", string(gotBody))
	}

	// Native form POST follows the same authenticated, confirmed path and
	// delegates Content-Disposition and stream integrity to the browser.
	ticketResp := doReq("POST", "workload-backups/"+singleRec.ID+"/download-ticket", `{"confirm_token":"`+singlePrev.Data.Token+`"}`, false)
	var issued struct {
		Data struct {
			Ticket string `json:"ticket"`
		} `json:"data"`
	}
	if err := json.NewDecoder(ticketResp.Body).Decode(&issued); err != nil || ticketResp.StatusCode != 200 || len(issued.Data.Ticket) != 64 {
		t.Fatalf("ticket issue: status=%d err=%v", ticketResp.StatusCode, err)
	}
	ticketResp.Body.Close()
	native := func(site string) *http.Response {
		req, err := http.NewRequest("POST", srv.URL+nativeDownloadPath, strings.NewReader("ticket="+issued.Data.Ticket))
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		req.Header.Set("Sec-Fetch-Site", site)
		resp, err := srv.Client().Do(req)
		if err != nil {
			t.Fatal(err)
		}
		return resp
	}
	cross := native("cross-site")
	if cross.StatusCode != http.StatusUnauthorized {
		t.Fatalf("cross-site native request: %d", cross.StatusCode)
	}
	cross.Body.Close()
	handoff := native("same-origin")
	nativeBody, nativeErr := io.ReadAll(handoff.Body)
	handoff.Body.Close()
	if handoff.StatusCode != 200 || nativeErr != nil || !bytes.Equal(nativeBody, singleData) || handoff.Header.Get("Content-Disposition") != dlResp.Header.Get("Content-Disposition") {
		t.Fatalf("native attachment mismatch: status=%d err=%v", handoff.StatusCode, nativeErr)
	}
	replay := native("same-origin")
	if replay.StatusCode != http.StatusUnauthorized {
		t.Fatalf("ticket replay: %d", replay.StatusCode)
	}
	replay.Body.Close()
	unauthenticated, err := http.NewRequest("POST", srv.URL+"/api/v1/workload-backups/"+singleRec.ID+"/download-ticket", strings.NewReader(`{"confirm_token":"`+singlePrev.Data.Token+`"}`))
	if err != nil {
		t.Fatal(err)
	}
	unauthenticated.Header.Set("Content-Type", "application/json")
	forbidden, err := srv.Client().Do(unauthenticated)
	if err != nil {
		t.Fatal(err)
	}
	forbidden.Body.Close()
	if forbidden.StatusCode != http.StatusUnauthorized {
		t.Fatalf("unauthenticated issuance: %d", forbidden.StatusCode)
	}

	// 2. Multi-file backup: application/gzip, no Content-Encoding, no Content-Length, valid tar.gz.
	aBytes := []byte("alpha-data")
	bBytes := []byte("beta-data")
	aSum := sha256.Sum256(aBytes)
	bSum := sha256.Sum256(bBytes)
	multiRec, err := l.Save(ctx, backup.Record{
		AttemptID: uuid.NewString(), PlanID: planID, BatchID: batchID, WorkloadID: uuid.NewString(),
		ServerID: uuid.NewString(), TemplateID: uuid.NewString(), Version: 1,
	}, []backup.Entry{
		{Type: "directory", Path: "empty", Mode: 0o700},
		{Type: "file", Path: "dir/a.txt", Size: int64(len(aBytes)), SHA256: hex.EncodeToString(aSum[:]), Mode: 0o600},
		{Type: "file", Path: "dir/b.txt", Size: int64(len(bBytes)), SHA256: hex.EncodeToString(bSum[:]), Mode: 0o644},
	}, func(_ string, idx int, w io.Writer) error {
		if idx == 1 {
			_, e := w.Write(aBytes)
			return e
		}
		_, e := w.Write(bBytes)
		return e
	})
	if err != nil {
		t.Fatal(err)
	}

	resp = doReq("POST", "workload-backups/"+multiRec.ID+"/download-preview", "{}", false)
	var multiPrev struct {
		Data struct {
			Token string `json:"confirm_token"`
			Scope struct {
				Filename string `json:"download_filename"`
				Format   string `json:"download_format"`
				Size     *int64 `json:"download_size_bytes"`
			} `json:"scope"`
		} `json:"data"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&multiPrev); err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	wantTarName := multiRec.ID + ".tar.gz"
	if multiPrev.Data.Scope.Filename != wantTarName || multiPrev.Data.Scope.Format != "tar_gz" || multiPrev.Data.Scope.Size != nil {
		t.Fatalf("unexpected multi preview: %+v", multiPrev.Data.Scope)
	}

	dlResp = doReq("POST", "workload-backups/"+multiRec.ID+"/download", `{"confirm_token":"`+multiPrev.Data.Token+`"}`, true)
	gotBody, err = io.ReadAll(dlResp.Body)
	dlResp.Body.Close()
	if err != nil || dlResp.StatusCode != 200 {
		t.Fatalf("multi download status=%d err=%v", dlResp.StatusCode, err)
	}
	if dlResp.Header.Get("Content-Type") != "application/gzip" {
		t.Fatalf("multi Content-Type = %q, want application/gzip", dlResp.Header.Get("Content-Type"))
	}
	if dlResp.Header.Get("Content-Encoding") != "" {
		t.Fatalf("multi Content-Encoding must be empty, got %q", dlResp.Header.Get("Content-Encoding"))
	}
	if dlResp.Header.Get("Content-Length") != "" {
		t.Fatalf("multi Content-Length must be omitted, got %q", dlResp.Header.Get("Content-Length"))
	}
	_, params, err = mime.ParseMediaType(dlResp.Header.Get("Content-Disposition"))
	if err != nil || params["filename"] != wantTarName {
		t.Fatalf("multi Content-Disposition = %q, params=%v err=%v", dlResp.Header.Get("Content-Disposition"), params, err)
	}
	if len(gotBody) < 2 || gotBody[0] != 0x1f || gotBody[1] != 0x8b {
		t.Fatalf("missing gzip magic: %x", gotBody[:min(len(gotBody), 4)])
	}
	gz, err := gzip.NewReader(bytes.NewReader(gotBody))
	if err != nil {
		t.Fatal(err)
	}
	tr := tar.NewReader(gz)
	gotFiles := map[string]string{}
	for {
		h, e := tr.Next()
		if errors.Is(e, io.EOF) {
			break
		}
		if e != nil {
			t.Fatal(e)
		}
		b, _ := io.ReadAll(tr)
		gotFiles[h.Name] = string(b)
	}
	gz.Close()
	if gotFiles["empty/"] != "" || gotFiles["dir/a.txt"] != "alpha-data" || gotFiles["dir/b.txt"] != "beta-data" {
		t.Fatalf("unexpected tar contents: %+v", gotFiles)
	}
	// Exercise legacy grouped archive and external copy through the same
	// production HTTP router, including selection with no original available.
	arch, err := l.Archive(ctx, planID, batchID, backup.Rule{ID: uuid.NewString(), MemberIDs: []string{"single", "multi"}, Compression: "gzip", DestinationIDs: []string{"disk"}}, map[string]string{"single": singleRec.ID, "multi": multiRec.ID})
	if err != nil {
		t.Fatal(err)
	}
	replica, err := l.Copy(ctx, arch.ID, "disk")
	if err != nil {
		t.Fatal(err)
	}
	for _, record := range []*backup.Record{singleRec, multiRec} {
		if _, err := db.ExecContext(ctx, "UPDATE backup_objects SET status='deleted' WHERE id=?", record.Objects[0].ID); err != nil {
			t.Fatal(err)
		}
	}
	for _, source := range []*backup.Object{arch, replica} {
		t.Run(source.Kind, func(t *testing.T) {
			for _, record := range []*backup.Record{singleRec, multiRec} {
				base := "workload-backups/" + record.ID
				resp := doReq("POST", base+"/download-preview", `{"object_id":"`+source.ID+`"}`, false)
				var preview struct {
					Data struct {
						Token string `json:"confirm_token"`
					} `json:"data"`
				}
				err := json.NewDecoder(resp.Body).Decode(&preview)
				resp.Body.Close()
				if err != nil || resp.StatusCode != 200 || preview.Data.Token == "" {
					t.Fatalf("archive preview: %d %v", resp.StatusCode, err)
				}
				resp = doReq("POST", base+"/download", `{"object_id":"`+source.ID+`","confirm_token":"`+preview.Data.Token+`"}`, true)
				body, err := io.ReadAll(resp.Body)
				resp.Body.Close()
				if err != nil || resp.StatusCode != 200 || resp.Header.Get("Content-Encoding") != "" {
					t.Fatalf("archive download: %d %v", resp.StatusCode, err)
				}
				if record.ID == singleRec.ID {
					if resp.Header.Get("Content-Length") != "10" || !bytes.Equal(body, singleData) {
						t.Fatal("archive raw mismatch")
					}
					continue
				}
				if resp.Header.Get("Content-Length") != "" || resp.Header.Get("Content-Type") != "application/gzip" {
					t.Fatal("archive attachment headers")
				}
				z, err := gzip.NewReader(bytes.NewReader(body))
				if err != nil {
					t.Fatal(err)
				}
				tr := tar.NewReader(z)
				seen := map[string]string{}
				for {
					h, e := tr.Next()
					if errors.Is(e, io.EOF) {
						break
					}
					if e != nil {
						t.Fatal(e)
					}
					b, e := io.ReadAll(tr)
					if e != nil {
						t.Fatal(e)
					}
					seen[h.Name] = string(b)
				}
				if _, err := io.Copy(io.Discard, z); err != nil {
					t.Fatal(err)
				}
				z.Close()
				if len(seen) != len(gotFiles) {
					t.Fatalf("unexpected member scope: %+v", seen)
				}
				for name, want := range gotFiles {
					if v, ok := seen[name]; !ok || v != want {
						t.Fatalf("member %s mismatch", name)
					}
				}
			}
		})
	}

}

func TestBackupLibraryHTTPDownloadAbortsMidStreamThroughProdMiddleware(t *testing.T) {
	ctx := context.Background()
	cfg := config.Config{DataDir: t.TempDir(), WorkloadBackupDir: t.TempDir(), BackupLimits: config.DefaultBackupLimits()}
	if err := os.Chmod(cfg.WorkloadBackupDir, 0o700); err != nil {
		t.Fatal(err)
	}
	cfg.BackupLimits.MinFreeBytes = 1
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

	// Create a multi-file incompressible backup (8 MiB total) so the HTTP stream
	// cannot fit inside kernel TCP buffers before mid-stream disconnect/faults.
	const partSize = 4 << 20
	data1 := make([]byte, partSize)
	data2 := make([]byte, partSize)
	if _, err := rand.Read(data1); err != nil {
		t.Fatal(err)
	}
	if _, err := rand.Read(data2); err != nil {
		t.Fatal(err)
	}
	sum1 := sha256.Sum256(data1)
	sum2 := sha256.Sum256(data2)
	rec, err := l.Save(ctx, backup.Record{
		AttemptID: uuid.NewString(), BatchID: uuid.NewString(), WorkloadID: uuid.NewString(),
		ServerID: uuid.NewString(), TemplateID: uuid.NewString(), Version: 1,
	}, []backup.Entry{
		{Type: "file", Path: "01.bin", Size: int64(len(data1)), SHA256: hex.EncodeToString(sum1[:]), Mode: 0o600},
		{Type: "file", Path: "02.bin", Size: int64(len(data2)), SHA256: hex.EncodeToString(sum2[:]), Mode: 0o600},
	}, func(_ string, idx int, w io.Writer) error {
		if idx == 0 {
			_, e := w.Write(data1)
			return e
		}
		_, e := w.Write(data2)
		return e
	})
	if err != nil {
		t.Fatal(err)
	}

	const masterKey = "test-master-key-abort-stream"
	router := NewManagementRouter(db, masterKey, slog.New(slog.NewTextHandler(io.Discard, nil)), func(mux *http.ServeMux) {
		RegisterBackupLibraryRoutes(mux, l)
	})
	srv := httptest.NewServer(router)
	defer srv.Close()

	previewToken := func(t *testing.T) string {
		t.Helper()
		req, err := http.NewRequest("POST", srv.URL+"/api/v1/workload-backups/"+rec.ID+"/download-preview", strings.NewReader("{}"))
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Authorization", "Bearer "+masterKey)
		req.Header.Set("Content-Type", "application/json")
		resp, err := srv.Client().Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		var out struct {
			Data struct {
				Token string `json:"confirm_token"`
			} `json:"data"`
		}
		if err := json.NewDecoder(resp.Body).Decode(&out); err != nil || out.Data.Token == "" {
			t.Fatalf("preview decode failed: status=%d err=%v", resp.StatusCode, err)
		}
		return out.Data.Token
	}

	waitForAuditReason := func(t *testing.T, wantReason string) {
		t.Helper()
		deadline := time.Now().Add(5 * time.Second)
		for time.Now().Before(deadline) {
			events, _, err := l.Events(ctx, rec.ID, 5, 0)
			if err == nil && len(events) > 0 && events[0].Kind == "download" && events[0].Reason == wantReason {
				return
			}
			time.Sleep(25 * time.Millisecond)
		}
		events, _, _ := l.Events(ctx, rec.ID, 5, 0)
		t.Fatalf("timed out waiting for download audit reason=%q; got %+v", wantReason, events)
	}

	assertNoRefsAndNotCompleted := func(t *testing.T, reqKey string) {
		t.Helper()
		var refCount int
		if err := db.QueryRow("SELECT count(*) FROM backup_refs WHERE holder_kind='download'").Scan(&refCount); err != nil || refCount != 0 {
			t.Fatalf("leaked download refs: count=%d err=%v", refCount, err)
		}
		var reqStatus int
		var reqResult string
		if err := db.QueryRow("SELECT status, result_json FROM backup_requests WHERE request_key=?", reqKey).Scan(&reqStatus, &reqResult); err != nil {
			t.Fatalf("query backup_requests: %v", err)
		}
		if reqStatus != 0 {
			t.Fatalf("aborted download must not be marked completed in backup_requests: status=%d result=%s", reqStatus, reqResult)
		}
	}

	// Subtest 1: Real client disconnect mid-stream on the real /download route.
	t.Run("real client disconnect mid-stream records failed and allows retry", func(t *testing.T) {
		tok := previewToken(t)
		reqKey := uuid.NewString()
		reqCtx, cancel := context.WithCancel(ctx)
		req, err := http.NewRequestWithContext(reqCtx, "POST", srv.URL+"/api/v1/workload-backups/"+rec.ID+"/download", strings.NewReader(`{"confirm_token":"`+tok+`"}`))
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Authorization", "Bearer "+masterKey)
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Idempotency-Key", reqKey)
		resp, err := srv.Client().Do(req)
		if err != nil {
			t.Fatal(err)
		}
		if resp.StatusCode != 200 || resp.Header.Get("Content-Type") != "application/gzip" {
			t.Fatalf("unexpected response: status=%d ct=%q", resp.StatusCode, resp.Header.Get("Content-Type"))
		}
		head := make([]byte, 32*1024)
		n, err := io.ReadFull(resp.Body, head)
		if err != nil || n != len(head) || head[0] != 0x1f || head[1] != 0x8b {
			t.Fatalf("expected valid gzip stream start: n=%d err=%v", n, err)
		}
		// Abort client connection mid-stream.
		cancel()
		resp.Body.Close()

		waitForAuditReason(t, "failed")
		assertNoRefsAndNotCompleted(t, reqKey)

		// Re-preview and retry with a fresh Idempotency-Key must succeed and record completed.
		tok2 := previewToken(t)
		retryReq, err := http.NewRequest("POST", srv.URL+"/api/v1/workload-backups/"+rec.ID+"/download", strings.NewReader(`{"confirm_token":"`+tok2+`"}`))
		if err != nil {
			t.Fatal(err)
		}
		retryReq.Header.Set("Authorization", "Bearer "+masterKey)
		retryReq.Header.Set("Content-Type", "application/json")
		retryReq.Header.Set("Idempotency-Key", uuid.NewString())
		retryResp, err := srv.Client().Do(retryReq)
		if err != nil {
			t.Fatal(err)
		}
		body, err := io.ReadAll(retryResp.Body)
		retryResp.Body.Close()
		if err != nil || retryResp.StatusCode != 200 || len(body) < partSize*2 {
			t.Fatalf("retry failed: status=%d bytes=%d err=%v", retryResp.StatusCode, len(body), err)
		}
		waitForAuditReason(t, "completed")
	})

	// Subtest 2: Real mid-stream source corruption triggers http.ErrAbortHandler through full production middleware.
	t.Run("real mid-stream corruption aborts HTTP stream without clean EOF or JSON", func(t *testing.T) {
		tok := previewToken(t)
		reqKey := uuid.NewString()
		req, err := http.NewRequest("POST", srv.URL+"/api/v1/workload-backups/"+rec.ID+"/download", strings.NewReader(`{"confirm_token":"`+tok+`"}`))
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Authorization", "Bearer "+masterKey)
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Idempotency-Key", reqKey)
		resp, err := srv.Client().Do(req)
		if err != nil {
			t.Fatal(err)
		}
		if resp.StatusCode != 200 || resp.Header.Get("Content-Type") != "application/gzip" {
			t.Fatalf("unexpected response: status=%d ct=%q", resp.StatusCode, resp.Header.Get("Content-Type"))
		}
		// Read initial bytes to ensure HTTP 200 streaming has started while server is still streaming 01.bin.
		head := make([]byte, 32*1024)
		if _, err := io.ReadFull(resp.Body, head); err != nil {
			resp.Body.Close()
			t.Fatalf("initial read failed: %v", err)
		}
		// Corrupt 02.bin in place (same size, flipped first byte) before server finishes streaming it.
		file2Path := filepath.Join(cfg.WorkloadBackupDir, rec.Objects[0].Path, "payload", "02.bin")
		corrupted := bytes.Clone(data2)
		corrupted[0] ^= 0xff
		if err := os.WriteFile(file2Path, corrupted, 0o600); err != nil {
			resp.Body.Close()
			t.Fatal(err)
		}
		// Continue reading; server must detect SHA-256 mismatch and abort the HTTP stream.
		rest, readErr := io.ReadAll(resp.Body)
		resp.Body.Close()
		if readErr == nil {
			t.Fatalf("expected truncated stream read error from http.ErrAbortHandler, got clean EOF with %d bytes", len(head)+len(rest))
		}
		if bytes.Contains(rest, []byte(`"error"`)) {
			t.Fatalf("JSON error must not be appended to binary stream")
		}
		waitForAuditReason(t, "failed")
		assertNoRefsAndNotCompleted(t, reqKey)
	})
}
