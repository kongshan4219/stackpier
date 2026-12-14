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
	"net/textproto"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/kongshan4219/stackpier/internal/api"
	"github.com/kongshan4219/stackpier/internal/apperr"
	"github.com/kongshan4219/stackpier/internal/artifact"
	"github.com/kongshan4219/stackpier/internal/store"
)

const artifactsURL = "/api/v1/artifacts"

func artifactRouter(t *testing.T, checks ...artifact.ReferenceCheck) (http.Handler, string) {
	t.Helper()
	dir := t.TempDir()
	db, err := store.OpenM5Fixture(t.Context(), filepath.Join(dir, "test.db"))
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
	CreatedAt                           string `json:"created_at"`
}

func assertArtifactShanghaiRFC3339(t *testing.T, ts string) {
	t.Helper()
	if !strings.HasSuffix(ts, "+08:00") {
		t.Fatalf("created_at = %q, want +08:00 suffix", ts)
	}
	if _, err := time.Parse(time.RFC3339, ts); err != nil {
		t.Fatalf("created_at = %q is not valid RFC3339: %v", ts, err)
	}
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
	assertArtifactShanghaiRFC3339(t, a.CreatedAt)
	assertArtifactShanghaiRFC3339(t, b.CreatedAt)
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

func assertNoArtifactFiles(t *testing.T, dir string) {
	t.Helper()
	entries, err := os.ReadDir(filepath.Join(dir, "artifacts"))
	if os.IsNotExist(err) {
		return
	}
	if err != nil || len(entries) != 0 {
		t.Fatalf("artifacts dir entries = %v, err = %v; want empty", entries, err)
	}
}

func TestArtifactRegisterNilSafe(t *testing.T) {
	dir := t.TempDir()
	db, err := store.OpenM5Fixture(t.Context(), filepath.Join(dir, "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	svc := artifact.NewService(db, dir, 1024)

	api.RegisterArtifactRoutes(nil, nil)
	api.RegisterArtifactRoutes(http.NewServeMux(), nil)
	api.RegisterArtifactRoutes(nil, svc)
}

func TestArtifactEmptyListAndDeleteNotFound(t *testing.T) {
	h, _ := artifactRouter(t)

	listRec := doJSONRequest(t, h, "GET", artifactsURL, "key", "")
	if listRec.Code != http.StatusOK {
		t.Fatalf("GET %s = %d %s, want 200", artifactsURL, listRec.Code, listRec.Body)
	}
	// Verify JSON encodes [] (never null) and meta.total = 0.
	if !strings.Contains(listRec.Body.String(), `"data":[]`) {
		t.Fatalf("empty list response = %s, want \"data\":[]", listRec.Body.String())
	}
	var listResp struct {
		Data []artifactRecord `json:"data"`
		Meta struct {
			Total int `json:"total"`
		} `json:"meta"`
	}
	if err := json.Unmarshal(listRec.Body.Bytes(), &listResp); err != nil {
		t.Fatalf("unmarshal empty list failed: %v", err)
	}
	if listResp.Data == nil || len(listResp.Data) != 0 || listResp.Meta.Total != 0 {
		t.Fatalf("empty list = %+v, want empty slice and meta.total=0", listResp)
	}

	// DELETE nonexistent ID returns 404 NOT_FOUND with resource and id details.
	const missingID = "nonexistent-artifact-id"
	delDetails := decodeAPIError(t, doJSONRequest(t, h, "DELETE", artifactsURL+"/"+missingID, "key", ""), http.StatusNotFound, apperr.CodeNotFound)
	if delDetails["resource"] != "artifact" || delDetails["id"] != missingID {
		t.Fatalf("DELETE missing details = %#v, want resource=artifact id=%s", delDetails, missingID)
	}
}

func TestArtifactValidationErrors(t *testing.T) {
	h, dir := artifactRouter(t)

	checkValidation := func(t *testing.T, rec *httptest.ResponseRecorder, wantField string) {
		t.Helper()
		details := decodeAPIError(t, rec, http.StatusBadRequest, apperr.CodeValidationError)
		if details["field"] != wantField {
			t.Fatalf("details.field = %v, want %q (all: %#v)", details["field"], wantField, details)
		}
		reason, _ := details["reason"].(string)
		if strings.TrimSpace(reason) == "" {
			t.Fatalf("details.reason missing or empty in %#v", details)
		}
	}

	t.Run("non-multipart request", func(t *testing.T) {
		rec := doJSONRequest(t, h, "POST", artifactsURL, "key", `{"name":"app","version":"v1"}`)
		checkValidation(t, rec, "multipart")
	})

	postRawMultipart := func(t *testing.T, body string, boundary string) *httptest.ResponseRecorder {
		t.Helper()
		req := httptest.NewRequest("POST", artifactsURL, strings.NewReader(body))
		req.Header.Set("Authorization", "Bearer key")
		req.Header.Set("Content-Type", "multipart/form-data; boundary="+boundary)
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec
	}

	postCustomMultipart := func(t *testing.T, build func(w *multipart.Writer)) *httptest.ResponseRecorder {
		t.Helper()
		var buf bytes.Buffer
		w := multipart.NewWriter(&buf)
		build(w)
		if err := w.Close(); err != nil {
			t.Fatal(err)
		}
		req := httptest.NewRequest("POST", artifactsURL, &buf)
		req.Header.Set("Authorization", "Bearer key")
		req.Header.Set("Content-Type", w.FormDataContentType())
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec
	}

	t.Run("missing file field", func(t *testing.T) {
		rec := postCustomMultipart(t, func(w *multipart.Writer) {
			_ = w.WriteField("name", "app")
			_ = w.WriteField("version", "v1")
		})
		checkValidation(t, rec, "file")
	})

	t.Run("missing name field after file cleans temp file", func(t *testing.T) {
		rec := postCustomMultipart(t, func(w *multipart.Writer) {
			p, _ := w.CreateFormFile("file", "app.bin")
			_, _ = p.Write([]byte("staged-before-missing-name"))
			_ = w.WriteField("version", "v1")
		})
		checkValidation(t, rec, "name")
		assertNoArtifactFiles(t, dir)
	})

	t.Run("missing version field after file cleans temp file", func(t *testing.T) {
		rec := postCustomMultipart(t, func(w *multipart.Writer) {
			p, _ := w.CreateFormFile("file", "app.bin")
			_, _ = p.Write([]byte("staged-before-missing-version"))
			_ = w.WriteField("name", "app")
		})
		checkValidation(t, rec, "version")
		assertNoArtifactFiles(t, dir)
	})

	t.Run("invalid field after file cleans temp file", func(t *testing.T) {
		rec := postCustomMultipart(t, func(w *multipart.Writer) {
			p, _ := w.CreateFormFile("file", "app.bin")
			_, _ = p.Write([]byte("staged-before-bad-field"))
			_ = w.WriteField("name", "   ")
			_ = w.WriteField("version", "v1")
		})
		checkValidation(t, rec, "name")
		assertNoArtifactFiles(t, dir)
	})

	t.Run("control char in name after file cleans temp file", func(t *testing.T) {
		rec := postCustomMultipart(t, func(w *multipart.Writer) {
			p, _ := w.CreateFormFile("file", "app.bin")
			_, _ = p.Write([]byte("staged-before-control-name"))
			_ = w.WriteField("name", "app\nname")
			_ = w.WriteField("version", "v1")
		})
		checkValidation(t, rec, "name")
		assertNoArtifactFiles(t, dir)
	})

	t.Run("unknown field after file cleans temp file", func(t *testing.T) {
		rec := postCustomMultipart(t, func(w *multipart.Writer) {
			p, _ := w.CreateFormFile("file", "app.bin")
			_, _ = p.Write([]byte("staged-before-unknown-field"))
			_ = w.WriteField("name", "app")
			_ = w.WriteField("extra", "unexpected")
			_ = w.WriteField("version", "v1")
		})
		checkValidation(t, rec, "extra")
		assertNoArtifactFiles(t, dir)
	})

	invalidFilenames := []struct {
		label       string
		disposition string
	}{
		{"dot", `form-data; name="file"; filename="."`},
		{"dotdot", `form-data; name="file"; filename=".."`},
		{"nested dotdot", `form-data; name="file"; filename="folder/.."`},
		{"nested dot", `form-data; name="file"; filename="folder/."`},
		{"slash only", `form-data; name="file"; filename="/"`},
		{"trailing slash", `form-data; name="file"; filename="folder/"`},
		{"pure whitespace", `form-data; name="file"; filename="   "`},
		{"nested pure whitespace", `form-data; name="file"; filename="folder/   "`},
		{"padded dotdot", `form-data; name="file"; filename=" .. "`},
		{"nul byte rfc2231", `form-data; name="file"; filename*=UTF-8''app%00.bin`},
		{"crlf rfc2231", `form-data; name="file"; filename*=UTF-8''app%0D%0A.bin`},
		{"lf rfc2231", `form-data; name="file"; filename*=UTF-8''app%0A.bin`},
		{"tab rfc2231", `form-data; name="file"; filename*=UTF-8''app%09.bin`},
		{"c0 control rfc2231", `form-data; name="file"; filename*=UTF-8''app%01.bin`},
		{"del rfc2231", `form-data; name="file"; filename*=UTF-8''app%7F.bin`},
	}

	for _, tc := range invalidFilenames {
		t.Run("invalid filename/"+tc.label, func(t *testing.T) {
			rec := postCustomMultipart(t, func(w *multipart.Writer) {
				hdr := make(textproto.MIMEHeader)
				hdr.Set("Content-Disposition", tc.disposition)
				hdr.Set("Content-Type", "application/octet-stream")
				p, err := w.CreatePart(hdr)
				if err != nil {
					t.Fatal(err)
				}
				_, _ = p.Write([]byte("payload"))
				_ = w.WriteField("name", "app")
				_ = w.WriteField("version", "v1")
			})
			checkValidation(t, rec, "file")
			assertNoArtifactFiles(t, dir)
		})
	}

	t.Run("raw control byte in filename", func(t *testing.T) {
		const b = "testboundary123"
		raw := "--" + b + "\r\n" +
			"Content-Disposition: form-data; name=\"file\"; filename=\"app\x01.bin\"\r\n" +
			"Content-Type: application/octet-stream\r\n\r\n" +
			"payload\r\n" +
			"--" + b + "\r\n" +
			"Content-Disposition: form-data; name=\"name\"\r\n\r\napp\r\n" +
			"--" + b + "\r\n" +
			"Content-Disposition: form-data; name=\"version\"\r\n\r\nv1\r\n" +
			"--" + b + "--\r\n"
		rec := postRawMultipart(t, raw, b)
		checkValidation(t, rec, "multipart")
		assertNoArtifactFiles(t, dir)
	})

	t.Run("malformed or unnamed content-disposition returns invalid_disposition", func(t *testing.T) {
		cases := []struct {
			name        string
			disposition string
		}{
			{"missing name", `form-data; filename="app.bin"`},
			{"empty name", `form-data; name=""`},
			{"non form-data", `attachment; name="file"; filename="app.bin"`},
			{"malformed header", `form-data; name="unterminated`},
			{"missing header", ``},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				const b = "dispboundary123"
				var raw strings.Builder
				raw.WriteString("--" + b + "\r\n")
				if tc.disposition != "" {
					raw.WriteString("Content-Disposition: " + tc.disposition + "\r\n")
				}
				raw.WriteString("\r\npayload\r\n")
				raw.WriteString("--" + b + "--\r\n")
				rec := postRawMultipart(t, raw.String(), b)
				details := decodeAPIError(t, rec, http.StatusBadRequest, apperr.CodeValidationError)
				if details["field"] != "multipart" || details["reason"] != "invalid_disposition" {
					t.Fatalf("details = %#v, want field=multipart reason=invalid_disposition", details)
				}
				assertNoArtifactFiles(t, dir)
			})
		}

		// Valid Content-Disposition with an unknown field name still reports unknown_field.
		rec := postCustomMultipart(t, func(w *multipart.Writer) {
			_ = w.WriteField("unexpected_key", "val")
		})
		details := decodeAPIError(t, rec, http.StatusBadRequest, apperr.CodeValidationError)
		if details["field"] != "unexpected_key" || details["reason"] != "unknown_field" {
			t.Fatalf("details = %#v, want field=unexpected_key reason=unknown_field", details)
		}
	})
}
