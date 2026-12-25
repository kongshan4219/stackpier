package api_test

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/kongshan4219/stackpier/internal/api"
	"github.com/kongshan4219/stackpier/internal/certificate"
	"github.com/kongshan4219/stackpier/internal/certificate/issuance"
	"github.com/kongshan4219/stackpier/internal/certificate/material"
	"github.com/kongshan4219/stackpier/internal/cloudflare"
	"github.com/kongshan4219/stackpier/internal/dns"
	"github.com/kongshan4219/stackpier/internal/store"
)

type apiFakeCF struct {
	mu      sync.Mutex
	records map[string]map[string]any
	seq     int
}

func newAPIFakeCF() *apiFakeCF {
	return &apiFakeCF{records: map[string]map[string]any{}}
}

func (f *apiFakeCF) RoundTrip(r *http.Request) (*http.Response, error) {
	resp := func(status int, v any) *http.Response {
		b, _ := json.Marshal(v)
		return &http.Response{StatusCode: status, Header: http.Header{"Content-Type": {"application/json"}}, Body: io.NopCloser(strings.NewReader(string(b)))}
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	switch {
	case r.Method == http.MethodGet && r.URL.Path == "/client/v4/zones":
		return resp(200, map[string]any{
			"success":     true,
			"result":      []map[string]any{{"id": "z1", "name": "example.com", "status": "active", "name_servers": []string{"ns1.cloudflare.com"}}},
			"result_info": map[string]any{"page": 1, "total_pages": 1, "per_page": 50},
		}), nil
	case r.Method == http.MethodGet && r.URL.Path == "/client/v4/zones/z1/dns_records":
		out := make([]map[string]any, 0, len(f.records))
		for _, v := range f.records {
			out = append(out, v)
		}
		return resp(200, map[string]any{
			"success":     true,
			"result":      out,
			"result_info": map[string]any{"page": 1, "total_pages": 1, "per_page": 100},
		}), nil
	case r.Method == http.MethodPost && r.URL.Path == "/client/v4/zones/z1/dns_records":
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		f.seq++
		id := fmt.Sprintf("r%d", f.seq)
		now := time.Now().UTC().Format(time.RFC3339)
		rec := map[string]any{
			"id": id, "type": body["type"], "name": body["name"], "content": body["content"],
			"ttl": body["ttl"], "proxied": body["proxied"], "proxiable": true,
			"comment": body["comment"], "created_on": now, "modified_on": now,
		}
		f.records[id] = rec
		return resp(200, map[string]any{"success": true, "result": rec}), nil
	case strings.HasPrefix(r.URL.Path, "/client/v4/zones/z1/dns_records/"):
		id := strings.TrimPrefix(r.URL.Path, "/client/v4/zones/z1/dns_records/")
		rec, ok := f.records[id]
		if !ok {
			return resp(404, map[string]any{"success": false}), nil
		}
		switch r.Method {
		case http.MethodGet:
			return resp(200, map[string]any{"success": true, "result": rec}), nil
		case http.MethodPut:
			var body map[string]any
			_ = json.NewDecoder(r.Body).Decode(&body)
			now := time.Now().UTC().Format(time.RFC3339)
			updated := map[string]any{
				"id": id, "type": body["type"], "name": body["name"], "content": body["content"],
				"ttl": body["ttl"], "proxied": body["proxied"], "proxiable": true,
				"comment": body["comment"], "created_on": rec["created_on"], "modified_on": now,
			}
			f.records[id] = updated
			return resp(200, map[string]any{"success": true, "result": updated}), nil
		case http.MethodDelete:
			delete(f.records, id)
			return resp(200, map[string]any{"success": true, "result": map[string]string{"id": id}}), nil
		}
	}
	return resp(404, map[string]any{"success": false}), nil
}

func TestDNSHTTPRoutesAuthAndLifecycle(t *testing.T) {
	dir := t.TempDir()
	db, err := store.Open(t.Context(), filepath.Join(dir, "stackpier.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })

	// Verify schema version matches current M7 v2 schema (9) and no DNS cache table exists.
	var schemaVersion int
	if err := db.QueryRowContext(t.Context(), `SELECT schema_version FROM stackpier_metadata WHERE id=1`).Scan(&schemaVersion); err != nil {
		t.Fatal(err)
	}
	if schemaVersion != 10 {
		t.Fatalf("expected schema_version 10, got %d", schemaVersion)
	}

	fake := newAPIFakeCF()
	vault := material.New(db, dir)
	if err := vault.Initialize(); err != nil {
		t.Fatal(err)
	}
	creds := cloudflare.NewCredentials(db, vault, fake, time.Now)
	certs := certificate.New(db, dir, certificate.Options{
		Material: vault,
		Issuance: issuance.Options{Transport: fake, Credentials: creds},
	})
	dnsSvc := dns.New(db, creds, dns.Options{})

	const masterKey = "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
	router := api.NewManagementRouter(db, masterKey, slog.New(slog.NewTextHandler(io.Discard, nil)), func(mux *http.ServeMux) {
		api.RegisterCertificateRoutes(mux, certs)
		api.RegisterDNSRoutes(mux, dnsSvc)
	})

	do := func(method, path string, body any, auth bool) *httptest.ResponseRecorder {
		var reader io.Reader
		if body != nil {
			b, _ := json.Marshal(body)
			reader = bytes.NewReader(b)
		}
		req := httptest.NewRequest(method, "/api/v1"+path, reader)
		if body != nil {
			req.Header.Set("Content-Type", "application/json")
		}
		if auth {
			req.Header.Set("Authorization", "Bearer "+masterKey)
		}
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, req)
		return rec
	}

	// Create a Cloudflare credential through existing M8 endpoint.
	req := httptest.NewRequest(http.MethodPost, "/api/v1/cloudflare/credentials", strings.NewReader(`{"name":"Main","api_token":"cf-token-123"}`))
	req.Header.Set("Authorization", "Bearer "+masterKey)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Idempotency-Key", "11111111-1111-4111-8111-111111111111")
	credResp := httptest.NewRecorder()
	router.ServeHTTP(credResp, req)
	if credResp.Code != http.StatusCreated {
		t.Fatalf("create credential failed: %d %s", credResp.Code, credResp.Body.String())
	}
	var credEnv struct {
		Data struct {
			ID string `json:"id"`
		} `json:"data"`
	}
	_ = json.Unmarshal(credResp.Body.Bytes(), &credEnv)
	credID := credEnv.Data.ID

	base := fmt.Sprintf("/cloudflare/credentials/%s/zones/z1/records", credID)

	// Unauthenticated requests must return 401.
	for _, tc := range []struct{ method, path string }{
		{http.MethodGet, base},
		{http.MethodPost, base},
		{http.MethodPatch, base + "/r1"},
		{http.MethodDelete, base + "/r1"},
	} {
		w := do(tc.method, tc.path, nil, false)
		if w.Code != http.StatusUnauthorized {
			t.Fatalf("%s %s without auth: got %d", tc.method, tc.path, w.Code)
		}
	}

	// Zones endpoint returns name_servers.
	zRes := do(http.MethodGet, "/cloudflare/credentials/"+credID+"/zones", nil, true)
	if zRes.Code != 200 || !strings.Contains(zRes.Body.String(), `"name_servers":["ns1.cloudflare.com"]`) {
		t.Fatalf("zones response missing name_servers: %d %s", zRes.Code, zRes.Body.String())
	}

	// Unknown JSON field & unknown query param rejected.
	if w := do(http.MethodPost, base, map[string]any{"type": "A", "name": "@", "content": "1.2.3.4", "extra": 1}, true); w.Code != 400 {
		t.Fatalf("expected 400 for unknown field, got %d %s", w.Code, w.Body.String())
	}
	if w := do(http.MethodGet, base+"?unknown=1", nil, true); w.Code != 400 {
		t.Fatalf("expected 400 for unknown query, got %d", w.Code)
	}

	// Create A record.
	createRes := do(http.MethodPost, base, map[string]any{
		"type": "A", "name": "api", "content": "203.0.113.5", "proxied": false, "ttl": 300, "comment": "backend",
	}, true)
	if createRes.Code != http.StatusCreated || createRes.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("create failed: %d %s", createRes.Code, createRes.Body.String())
	}
	var created struct {
		Data dns.Record `json:"data"`
	}
	_ = json.Unmarshal(createRes.Body.Bytes(), &created)
	if created.Data.Name != "api.example.com" || created.Data.ID == "" {
		t.Fatalf("unexpected created record: %+v", created.Data)
	}

	// Inline proxied toggle via PATCH.
	patchRes := do(http.MethodPatch, base+"/"+created.Data.ID, map[string]any{
		"proxied":              true,
		"expected_modified_on": *created.Data.ModifiedOn,
	}, true)
	if patchRes.Code != http.StatusOK {
		t.Fatalf("patch failed: %d %s", patchRes.Code, patchRes.Body.String())
	}
	var patched struct {
		Data dns.Record `json:"data"`
	}
	_ = json.Unmarshal(patchRes.Body.Bytes(), &patched)
	if !patched.Data.Proxied || patched.Data.TTL != 1 {
		t.Fatalf("expected proxied=true ttl=1, got %+v", patched.Data)
	}

	// List records with meta.zone.
	listRes := do(http.MethodGet, base+"?type=A&q=api", nil, true)
	if listRes.Code != 200 || !strings.Contains(listRes.Body.String(), `"zone":{"id":"z1"`) {
		t.Fatalf("list failed: %d %s", listRes.Code, listRes.Body.String())
	}

	// Delete with expected_modified_on.
	delRes := do(http.MethodDelete, base+"/"+created.Data.ID+"?expected_modified_on="+url.QueryEscape(*patched.Data.ModifiedOn), nil, true)
	if delRes.Code != 200 || !strings.Contains(delRes.Body.String(), `"deleted":true`) {
		t.Fatalf("delete failed: %d %s", delRes.Code, delRes.Body.String())
	}
}
