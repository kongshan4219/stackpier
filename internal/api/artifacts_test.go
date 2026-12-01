package api_test

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"fmt"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/kongshan4219/stackpier/internal/api"
	"github.com/kongshan4219/stackpier/internal/apperr"
	"github.com/kongshan4219/stackpier/internal/artifact"
	"github.com/kongshan4219/stackpier/internal/store"
)

const artifactsURL = "/api/v1/artifacts"

func artifactRouter(t *testing.T, checks ...artifact.ReferenceCheck) (http.Handler, string) {
	t.Helper()
	dir := t.TempDir()
	db, err := store.Open(t.Context(), filepath.Join(dir, "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	svc := artifact.NewService(db, dir, 1024, checks...)
	return api.NewRouter("key", nil, func(mux *http.ServeMux) { api.RegisterArtifactRoutes(mux, svc) }), dir
}

func postArtifact(t *testing.T, h http.Handler, content string) *httptest.ResponseRecorder {
	t.Helper()
	var b bytes.Buffer
	m := multipart.NewWriter(&b)
	p, err := m.CreateFormFile("file", `folder/sub/app`)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = p.Write([]byte(content)); err != nil {
		t.Fatal(err)
	}
	if err = m.WriteField("name", "my app"); err != nil {
		t.Fatal(err)
	}
	if err = m.WriteField("version", "v1"); err != nil {
		t.Fatal(err)
	}
	if err = m.Close(); err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequest("POST", artifactsURL, &b)
	req.Header.Set("Authorization", "Bearer key")
	req.Header.Set("Content-Type", m.FormDataContentType())
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

type artifactRecord struct {
	ID, Name, Version, Filename, SHA256 string
	Size                                int64  `json:"size_bytes"`
	Path                                string `json:"storage_path"`
}

func createdArtifact(t *testing.T, rec *httptest.ResponseRecorder) artifactRecord {
	t.Helper()
	if rec.Code != 201 {
		t.Fatalf("upload = %d %s, want 201", rec.Code, rec.Body)
	}
	var response struct{ Data artifactRecord }
	if err := json.Unmarshal(rec.Body.Bytes(), &response); err != nil {
		t.Fatal(err)
	}
	return response.Data
}
func artifactFiles(t *testing.T, dir string, want int) {
	t.Helper()
	entries, err := os.ReadDir(filepath.Join(dir, "artifacts"))
	if err != nil || len(entries) != want {
		t.Fatalf("files = %v, %v; want %d", entries, err, want)
	}
}
func TestArtifactSharedFile(t *testing.T) {
	h, dir := artifactRouter(t)
	const data = "binary\x00data"
	a := createdArtifact(t, postArtifact(t, h, data))
	b := createdArtifact(t, postArtifact(t, h, data))
	digest := fmt.Sprintf("%x", sha256.Sum256([]byte(data)))
	if a.ID == "" || a.ID == b.ID || a.Name != "my app" || a.Version != "v1" || a.Filename != "app" || a.Size != int64(len(data)) || a.SHA256 != digest || a.Path != "artifacts/"+digest || b.Path != a.Path {
		t.Fatalf("unexpected records %+v %+v", a, b)
	}
	artifactFiles(t, dir, 1)
	for i, r := range []artifactRecord{a, b} {
		url := artifactsURL + "/" + r.ID
		detail := doJSONRequest(t, h, "GET", url, "key", "")
		if detail.Code != 200 || !strings.Contains(detail.Body.String(), r.ID) {
			t.Fatal(detail.Body)
		}
		del := doJSONRequest(t, h, "DELETE", url, "key", "")
		if del.Code != 200 || !strings.Contains(del.Body.String(), `"deleted":true`) {
			t.Fatal(del.Body)
		}
		artifactFiles(t, dir, 1-i)
		decodeAPIError(t, doJSONRequest(t, h, "GET", url, "key", ""), 404, "NOT_FOUND")
	}
}
func TestArtifactLimit(t *testing.T) {
	h, dir := artifactRouter(t)
	data := strings.Repeat("x", 1024)
	rec := postArtifact(t, h, data+"x")
	details := decodeAPIError(t, rec, 413, "PAYLOAD_TOO_LARGE")
	if details["max_bytes"] != float64(1024) {
		t.Fatal(details)
	}
	artifactFiles(t, dir, 0)
	createdArtifact(t, postArtifact(t, h, data))
	artifactFiles(t, dir, 1)
}
func TestArtifactReferenceCheck(t *testing.T) {
	check := func(ctx context.Context, tx *sql.Tx, id string) error {
		var found string
		if err := tx.QueryRowContext(ctx, `SELECT id FROM artifacts WHERE id=?`, id).Scan(&found); err != nil {
			return err
		}
		return apperr.New(409, apperr.CodeArtifactInUse, "artifact in use", map[string]any{"artifact_id": found, "workload_ids": []string{"test-workload"}})
	}
	h, dir := artifactRouter(t, check)
	a := createdArtifact(t, postArtifact(t, h, "referenced"))
	url := artifactsURL + "/" + a.ID
	details := decodeAPIError(t, doJSONRequest(t, h, "DELETE", url, "key", ""), 409, "ARTIFACT_IN_USE")
	if details["artifact_id"] != a.ID {
		t.Fatal(details)
	}
	if rec := doJSONRequest(t, h, "GET", url, "key", ""); rec.Code != 200 {
		t.Fatal(rec.Body)
	}
	content, err := os.ReadFile(filepath.Join(dir, a.Path))
	if err != nil || string(content) != "referenced" {
		t.Fatalf("protected content = %q, %v", content, err)
	}
}

func TestArtifactConcurrentUploadDelete(t *testing.T) {
	h, dir := artifactRouter(t)
	data := strings.Repeat("z", 1024)
	const rounds = 16
	for range rounds {
		prev := createdArtifact(t, postArtifact(t, h, data))
		start := make(chan struct{})
		deleted := make(chan *httptest.ResponseRecorder, 1)
		go func() { <-start; deleted <- doJSONRequest(t, h, "DELETE", artifactsURL+"/"+prev.ID, "key", "") }()
		close(start)
		survivor := createdArtifact(t, postArtifact(t, h, data))
		if rec := <-deleted; rec.Code != 200 {
			t.Fatal(rec.Body)
		}
		list := doJSONRequest(t, h, "GET", artifactsURL, "key", "")
		var resp struct {
			Data []artifactRecord
			Meta struct{ Total int }
		}
		if err := json.Unmarshal(list.Body.Bytes(), &resp); err != nil || list.Code != 200 || len(resp.Data) != 1 || resp.Meta.Total != 1 || resp.Data[0].ID != survivor.ID {
			t.Fatal(list.Body)
		}
		content, err := os.ReadFile(filepath.Join(dir, resp.Data[0].Path))
		if err != nil || string(content) != data {
			t.Fatalf("survivor incomplete: %v", err)
		}
		if rec := doJSONRequest(t, h, "DELETE", artifactsURL+"/"+survivor.ID, "key", ""); rec.Code != 200 {
			t.Fatal(rec.Body)
		}
	}
}
