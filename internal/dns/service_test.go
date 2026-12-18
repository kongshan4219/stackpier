package dns_test

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/kongshan4219/stackpier/internal/apperr"
	"github.com/kongshan4219/stackpier/internal/certificate/material"
	"github.com/kongshan4219/stackpier/internal/cloudflare"
	"github.com/kongshan4219/stackpier/internal/dns"
	"github.com/kongshan4219/stackpier/internal/store"
)

type fakeRecord struct {
	ID         string         `json:"id"`
	Type       string         `json:"type"`
	Name       string         `json:"name"`
	Content    string         `json:"content"`
	TTL        int            `json:"ttl"`
	Proxied    bool           `json:"proxied"`
	Proxiable  bool           `json:"proxiable"`
	Priority   int            `json:"priority,omitempty"`
	Data       map[string]any `json:"data,omitempty"`
	Comment    string         `json:"comment"`
	CreatedOn  string         `json:"created_on"`
	ModifiedOn string         `json:"modified_on"`
}

type fakeCloudflare struct {
	mu           sync.Mutex
	zonesByToken map[string][]cloudflare.Zone
	records      map[string]map[string]fakeRecord
	nextID       int
	writeCalls   int
	statusHook   func(r *http.Request) *http.Response
}

func newFakeCloudflare() *fakeCloudflare {
	return &fakeCloudflare{
		zonesByToken: map[string][]cloudflare.Zone{
			"token-a": {
				{ID: "zone1", Name: "example.com", Status: "active", NameServers: []string{"ns1.cloudflare.com", "ns2.cloudflare.com"}},
			},
			"token-b": {
				{ID: "zone2", Name: "other.net", Status: "active", NameServers: []string{"ns3.cloudflare.com"}},
			},
		},
		records: map[string]map[string]fakeRecord{
			"zone1": {},
			"zone2": {},
		},
	}
}

func jsonResp(status int, body any) *http.Response {
	raw, _ := json.Marshal(body)
	return &http.Response{
		StatusCode: status,
		Header:     http.Header{"Content-Type": {"application/json"}},
		Body:       io.NopCloser(strings.NewReader(string(raw))),
	}
}

func (f *fakeCloudflare) RoundTrip(r *http.Request) (*http.Response, error) {
	if f.statusHook != nil {
		if resp := f.statusHook(r); resp != nil {
			return resp, nil
		}
	}
	token := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
	f.mu.Lock()
	defer f.mu.Unlock()
	zones, ok := f.zonesByToken[token]
	if !ok {
		return jsonResp(403, map[string]any{"success": false, "errors": []map[string]any{{"code": 10000, "message": "forbidden " + token}}}), nil
	}
	path := r.URL.Path
	if r.Method == http.MethodGet && path == "/client/v4/zones" {
		return jsonResp(200, map[string]any{
			"success":     true,
			"result":      zones,
			"result_info": map[string]any{"page": 1, "total_pages": 1, "per_page": 50},
		}), nil
	}
	if !strings.HasPrefix(path, "/client/v4/zones/") {
		return jsonResp(404, map[string]any{"success": false}), nil
	}
	rest := strings.TrimPrefix(path, "/client/v4/zones/")
	parts := strings.Split(rest, "/")
	zoneID := parts[0]
	allowed := false
	for _, z := range zones {
		if z.ID == zoneID {
			allowed = true
			break
		}
	}
	if !allowed {
		return jsonResp(403, map[string]any{"success": false, "errors": []map[string]any{{"code": 10000, "message": "zone denied"}}}), nil
	}
	zRecords := f.records[zoneID]
	if zRecords == nil {
		zRecords = map[string]fakeRecord{}
		f.records[zoneID] = zRecords
	}
	if len(parts) == 2 && parts[1] == "dns_records" {
		switch r.Method {
		case http.MethodGet:
			list := make([]fakeRecord, 0, len(zRecords))
			for _, rec := range zRecords {
				list = append(list, rec)
			}
			return jsonResp(200, map[string]any{
				"success":     true,
				"result":      list,
				"result_info": map[string]any{"page": 1, "total_pages": 1, "per_page": 100},
			}), nil
		case http.MethodPost:
			f.writeCalls++
			var body map[string]any
			_ = json.NewDecoder(r.Body).Decode(&body)
			f.nextID++
			id := fmt.Sprintf("rec%d", f.nextID)
			rec := fakeRecordFromBody(id, body)
			zRecords[id] = rec
			return jsonResp(200, map[string]any{"success": true, "result": rec}), nil
		}
	}
	if len(parts) == 3 && parts[1] == "dns_records" {
		recID := parts[2]
		switch r.Method {
		case http.MethodGet:
			rec, exists := zRecords[recID]
			if !exists {
				return jsonResp(404, map[string]any{"success": false, "errors": []map[string]any{{"code": 81044, "message": "not found"}}}), nil
			}
			return jsonResp(200, map[string]any{"success": true, "result": rec}), nil
		case http.MethodPut:
			f.writeCalls++
			existing, exists := zRecords[recID]
			if !exists {
				return jsonResp(404, map[string]any{"success": false, "errors": []map[string]any{{"code": 81044, "message": "not found"}}}), nil
			}
			var body map[string]any
			_ = json.NewDecoder(r.Body).Decode(&body)
			rec := fakeRecordFromBody(recID, body)
			rec.CreatedOn = existing.CreatedOn
			rec.Proxiable = existing.Proxiable
			zRecords[recID] = rec
			return jsonResp(200, map[string]any{"success": true, "result": rec}), nil
		case http.MethodDelete:
			f.writeCalls++
			if _, exists := zRecords[recID]; !exists {
				return jsonResp(404, map[string]any{"success": false, "errors": []map[string]any{{"code": 81044, "message": "not found"}}}), nil
			}
			delete(zRecords, recID)
			return jsonResp(200, map[string]any{"success": true, "result": map[string]string{"id": recID}}), nil
		}
	}
	return jsonResp(404, map[string]any{"success": false}), nil
}

func fakeRecordFromBody(id string, body map[string]any) fakeRecord {
	typ := strings.ToUpper(fmt.Sprint(body["type"]))
	name := strings.ToLower(fmt.Sprint(body["name"]))
	content, _ := body["content"].(string)
	ttl := 1
	if v, ok := body["ttl"].(float64); ok {
		ttl = int(v)
	}
	proxied, _ := body["proxied"].(bool)
	comment, _ := body["comment"].(string)
	priority := 0
	if v, ok := body["priority"].(float64); ok {
		priority = int(v)
	}
	var data map[string]any
	if d, ok := body["data"].(map[string]any); ok {
		data = d
		if typ == "CAA" {
			content = fmt.Sprintf("%v %v %q", d["flags"], d["tag"], d["value"])
		}
		if typ == "SRV" {
			content = fmt.Sprintf("%v %v %v", d["weight"], d["port"], d["target"])
		}
	}
	now := time.Now().UTC().Format(time.RFC3339)
	return fakeRecord{
		ID:         id,
		Type:       typ,
		Name:       name,
		Content:    content,
		TTL:        ttl,
		Proxied:    proxied,
		Proxiable:  typ == "A" || typ == "AAAA" || typ == "CNAME",
		Priority:   priority,
		Data:       data,
		Comment:    comment,
		CreatedOn:  now,
		ModifiedOn: now,
	}
}

func setupDNSService(t *testing.T, fake *fakeCloudflare, enter func() (func(), bool)) (*sql.DB, *cloudflare.Credentials, *dns.Service, string, string) {
	t.Helper()
	dir := t.TempDir()
	db, err := store.Open(t.Context(), filepath.Join(dir, "stackpier.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	vault := material.New(db, dir)
	if err := vault.Initialize(); err != nil {
		t.Fatal(err)
	}
	creds := cloudflare.NewCredentials(db, vault, fake, time.Now)
	createCred := func(name, token string, enabled bool) string {
		cred, apply, err := creds.Prepare(t.Context(), "", cloudflare.Input{Name: &name, APIToken: &token, Enabled: &enabled})
		if err != nil {
			t.Fatal(err)
		}
		tx, err := db.BeginTx(t.Context(), nil)
		if err != nil {
			t.Fatal(err)
		}
		if err := apply(tx); err != nil {
			_ = tx.Rollback()
			t.Fatal(err)
		}
		if err := tx.Commit(); err != nil {
			t.Fatal(err)
		}
		return cred.ID
	}
	credA := createCred("Primary CF", "token-a", true)
	credB := createCred("Secondary CF", "token-b", true)
	return db, creds, dns.New(db, creds, dns.Options{Enter: enter}), credA, credB
}

func ptr[T any](v T) *T { return &v }

func TestDNSAllEightTypesCRUDAndInlineProxy(t *testing.T) {
	fake := newFakeCloudflare()
	_, creds, svc, credA, _ := setupDNSService(t, fake, nil)

	cases := []struct {
		name  string
		input dns.CreateInput
		check func(t *testing.T, r dns.Record)
	}{
		{
			name:  "A root with proxied",
			input: dns.CreateInput{Type: "A", Name: "@", Content: "203.0.113.10", TTL: ptr(300), Proxied: ptr(true), Comment: "root web"},
			check: func(t *testing.T, r dns.Record) {
				if r.Name != "example.com" || r.Content != "203.0.113.10" || !r.Proxied || r.TTL != 1 {
					t.Fatalf("unexpected A record: %+v", r)
				}
			},
		},
		{
			name:  "AAAA subdomain",
			input: dns.CreateInput{Type: "AAAA", Name: "v6", Content: "2001:db8::1", TTL: ptr(120), Proxied: ptr(false)},
			check: func(t *testing.T, r dns.Record) {
				if r.Name != "v6.example.com" || r.Content != "2001:db8::1" || r.TTL != 120 {
					t.Fatalf("unexpected AAAA record: %+v", r)
				}
			},
		},
		{
			name:  "CNAME",
			input: dns.CreateInput{Type: "CNAME", Name: "www.example.com.", Content: "target.example.org.", Proxied: ptr(true)},
			check: func(t *testing.T, r dns.Record) {
				if r.Name != "www.example.com" || r.Content != "target.example.org" || !r.Proxied || r.TTL != 1 {
					t.Fatalf("unexpected CNAME record: %+v", r)
				}
			},
		},
		{
			name:  "TXT",
			input: dns.CreateInput{Type: "TXT", Name: "_dmarc", Content: "v=DMARC1; p=none", TTL: ptr(600)},
			check: func(t *testing.T, r dns.Record) {
				if r.Name != "_dmarc.example.com" || r.Content != "v=DMARC1; p=none" || r.TTL != 600 {
					t.Fatalf("unexpected TXT record: %+v", r)
				}
			},
		},
		{
			name:  "MX",
			input: dns.CreateInput{Type: "MX", Name: "@", Content: "mail.example.com", Priority: ptr(10), TTL: ptr(3600)},
			check: func(t *testing.T, r dns.Record) {
				if r.Priority == nil || *r.Priority != 10 || r.Content != "mail.example.com" {
					t.Fatalf("unexpected MX record: %+v", r)
				}
			},
		},
		{
			name:  "NS",
			input: dns.CreateInput{Type: "NS", Name: "sub", Content: "ns1.other.org"},
			check: func(t *testing.T, r dns.Record) {
				if r.Name != "sub.example.com" || r.Content != "ns1.other.org" {
					t.Fatalf("unexpected NS record: %+v", r)
				}
			},
		},
		{
			name:  "CAA",
			input: dns.CreateInput{Type: "CAA", Name: "@", Data: &dns.RecordDataInput{Flags: ptr(0), Tag: ptr("issue"), Value: ptr("letsencrypt.org")}},
			check: func(t *testing.T, r dns.Record) {
				caa, ok := r.Data.(*cloudflare.CAAData)
				if !ok || caa.Flags != 0 || caa.Tag != "issue" || caa.Value != "letsencrypt.org" {
					t.Fatalf("unexpected CAA record: %+v", r)
				}
			},
		},
		{
			name:  "SRV",
			input: dns.CreateInput{Type: "SRV", Name: "_sip._tcp", Data: &dns.RecordDataInput{Priority: ptr(10), Weight: ptr(5), Port: ptr(5060), Target: ptr("sip.example.com")}},
			check: func(t *testing.T, r dns.Record) {
				srv, ok := r.Data.(*cloudflare.SRVData)
				if !ok || srv.Priority != 10 || srv.Weight != 5 || srv.Port != 5060 || srv.Target != "sip.example.com" {
					t.Fatalf("unexpected SRV record: %+v", r)
				}
			},
		},
	}

	var firstA dns.Record
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rec, err := svc.CreateRecord(t.Context(), credA, "zone1", tc.input)
			if err != nil {
				t.Fatalf("create failed: %v", err)
			}
			tc.check(t, rec)
			if tc.input.Type == "A" {
				firstA = rec
			}
		})
	}

	// Confirm credential writable flag updated after write.
	cInfo, err := creds.Get(t.Context(), credA)
	if err != nil || !cInfo.Writable {
		t.Fatalf("expected credential writable=true, got %+v %v", cInfo, err)
	}

	// Inline proxied toggle off with expected_modified_on.
	toggled, err := svc.PatchRecord(t.Context(), credA, "zone1", firstA.ID, dns.PatchInput{
		Proxied:            ptr(false),
		ExpectedModifiedOn: firstA.ModifiedOn,
	})
	if err != nil || toggled.Proxied || toggled.Content != "203.0.113.10" {
		t.Fatalf("inline proxy toggle failed: %+v %v", toggled, err)
	}

	// Full edit & filtering.
	edited, err := svc.PatchRecord(t.Context(), credA, "zone1", firstA.ID, dns.PatchInput{
		Content: ptr("198.51.100.77"),
		TTL:     ptr(300),
		Comment: ptr("edited-web"),
	})
	if err != nil || edited.Content != "198.51.100.77" || edited.TTL != 300 || edited.Comment != "edited-web" {
		t.Fatalf("edit failed: %+v %v", edited, err)
	}

	res, err := svc.ListRecords(t.Context(), credA, "zone1", dns.ListFilter{Type: "A", Q: "edited-web"})
	if err != nil || len(res.Records) != 1 || res.Records[0].ID != firstA.ID || len(res.Zone.NameServers) != 2 {
		t.Fatalf("filtered list failed: %+v %v", res, err)
	}

	if err := svc.DeleteRecord(t.Context(), credA, "zone1", firstA.ID, *edited.ModifiedOn); err != nil {
		t.Fatalf("delete failed: %v", err)
	}
}

func TestDNSProtectionAndConflicts(t *testing.T) {
	fake := newFakeCloudflare()
	fake.records["zone1"]["rec_https"] = fakeRecord{
		ID: "rec_https", Type: "HTTPS", Name: "example.com", Content: "1 . alpn=h2", TTL: 300,
		CreatedOn: "2026-12-01T00:00:00Z", ModifiedOn: "2026-12-02T00:00:00Z",
	}
	fake.records["zone1"]["rec_acme_known"] = fakeRecord{
		ID: "rec_acme_known", Type: "TXT", Name: "_acme-challenge.example.com", Content: "token1", TTL: 60, Comment: "op-known",
		CreatedOn: "2026-12-01T00:00:00Z", ModifiedOn: "2026-12-02T00:00:00Z",
	}
	fake.records["zone1"]["rec_acme_unknown"] = fakeRecord{
		ID: "rec_acme_unknown", Type: "TXT", Name: "_acme-challenge.api.example.com", Content: "token2", TTL: 60, Comment: "op-unknown",
		CreatedOn: "2026-12-01T00:00:00Z", ModifiedOn: "2026-12-02T00:00:00Z",
	}
	fake.records["zone1"]["rec_a"] = fakeRecord{
		ID: "rec_a", Type: "A", Name: "app.example.com", Content: "1.1.1.1", TTL: 300, Proxiable: false,
		CreatedOn: "2026-12-01T00:00:00Z", ModifiedOn: "2026-12-02T00:00:00.765432Z",
	}

	db, _, svc, credA, credB := setupDNSService(t, fake, nil)

	// Insert active challenges (known record_id & unknown record_id) plus a completed challenge.
	_, err := db.ExecContext(t.Context(), `
		INSERT INTO certificate_runs(id,action,trigger,status,stage,created_at,updated_at) VALUES('run1','issue','manual','running','dns','2026-12-01T00:00:00Z','2026-12-01T00:00:00Z');
		INSERT INTO certificate_orders(id,run_id,environment,status,created_at,updated_at) VALUES('ord1','run1','production','pending','2026-12-01T00:00:00Z','2026-12-01T00:00:00Z');
		INSERT INTO certificate_challenges(id,order_id,credential_id,credential_revision,zone_id,txt_name,record_id,status,data_json,created_at,updated_at)
			VALUES('ch1','ord1',?,1,'zone1','_acme-challenge.example.com','rec_acme_known','pending','{"operation":"op-known"}','2026-12-01T00:00:00Z','2026-12-01T00:00:00Z');
		INSERT INTO certificate_challenges(id,order_id,credential_id,credential_revision,zone_id,txt_name,record_id,status,data_json,created_at,updated_at)
			VALUES('ch2','ord1',?,1,'zone1','_acme-challenge.api.example.com',NULL,'creating','{"operation":"op-unknown"}','2026-12-01T00:00:00Z','2026-12-01T00:00:00Z');
	`, credA, credA)
	if err != nil {
		t.Fatal(err)
	}

	list, err := svc.ListRecords(t.Context(), credA, "zone1", dns.ListFilter{})
	if err != nil {
		t.Fatal(err)
	}
	byID := map[string]dns.Record{}
	for _, r := range list.Records {
		byID[r.ID] = r
	}
	if byID["rec_https"].Editable || byID["rec_https"].Protected {
		t.Fatalf("HTTPS should be readonly and unprotected: %+v", byID["rec_https"])
	}
	if !byID["rec_acme_known"].Protected || byID["rec_acme_known"].Editable || byID["rec_acme_known"].ProtectedReason != dns.ProtectedReasonACMEChallenge {
		t.Fatalf("known ACME TXT should be protected: %+v", byID["rec_acme_known"])
	}
	if !byID["rec_acme_unknown"].Protected || byID["rec_acme_unknown"].Editable {
		t.Fatalf("unknown-id ACME TXT should be protected: %+v", byID["rec_acme_unknown"])
	}

	beforeWrites := fake.writeCalls

	// Cannot edit or delete unsupported type.
	assertAppErr(t, func() error {
		_, err := svc.PatchRecord(t.Context(), credA, "zone1", "rec_https", dns.PatchInput{Comment: ptr("x")})
		return err
	}(), 400, apperr.CodeValidationError)
	assertAppErr(t, svc.DeleteRecord(t.Context(), credA, "zone1", "rec_https", ""), 400, apperr.CodeValidationError)

	// Cannot edit or delete active ACME challenge TXT.
	assertAppErr(t, func() error {
		_, err := svc.PatchRecord(t.Context(), credA, "zone1", "rec_acme_known", dns.PatchInput{Content: ptr("hack")})
		return err
	}(), 409, apperr.CodeConflict)
	assertAppErr(t, svc.DeleteRecord(t.Context(), credA, "zone1", "rec_acme_unknown", ""), 409, apperr.CodeConflict)

	// Cannot enable proxied when proxiable=false.
	assertAppErr(t, func() error {
		_, err := svc.PatchRecord(t.Context(), credA, "zone1", "rec_a", dns.PatchInput{Proxied: ptr(true)})
		return err
	}(), 400, apperr.CodeValidationError)

	// A stale edit within the same second must not reach Cloudflare.
	if stamp := byID["rec_a"].ModifiedOn; stamp == nil || !strings.Contains(*stamp, ".765432") {
		t.Error("lost subsecond precision")
	}
	const stale = "2026-12-02T00:00:00.123456Z"
	_, err = svc.PatchRecord(t.Context(), credA, "zone1", "rec_a", dns.PatchInput{Comment: ptr("stale"), ExpectedModifiedOn: ptr(stale)})
	assertAppErr(t, err, 409, apperr.CodeConflict)
	assertAppErr(t, svc.DeleteRecord(t.Context(), credA, "zone1", "rec_a", stale), 409, apperr.CodeConflict)

	// Optimistic concurrency check.
	assertAppErr(t, func() error {
		_, err := svc.PatchRecord(t.Context(), credA, "zone1", "rec_a", dns.PatchInput{
			Comment:            ptr("stale"),
			ExpectedModifiedOn: ptr("2020-01-01T00:00:00Z"),
		})
		return err
	}(), 409, apperr.CodeConflict)

	// Cross-credential zone isolation.
	assertAppErr(t, func() error {
		_, err := svc.ListRecords(t.Context(), credB, "zone1", dns.ListFilter{})
		return err
	}(), 404, apperr.CodeNotFound)

	if fake.writeCalls != beforeWrites {
		t.Fatalf("expected zero upstream writes for rejected operations, got %d", fake.writeCalls-beforeWrites)
	}
}

func TestDNSUpdateGateAndErrorSecurity(t *testing.T) {
	fake := newFakeCloudflare()
	db, _, svcBusy, credA, _ := setupDNSService(t, fake, func() (func(), bool) { return nil, false })

	// Reads still work when update gate is closed; writes return 409 system_busy.
	if _, err := svcBusy.ListRecords(t.Context(), credA, "zone1", dns.ListFilter{}); err != nil {
		t.Fatalf("read should pass under update gate: %v", err)
	}
	assertAppErr(t, func() error {
		_, err := svcBusy.CreateRecord(t.Context(), credA, "zone1", dns.CreateInput{Type: "A", Name: "@", Content: "1.2.3.4"})
		return err
	}(), 409, apperr.CodeConflict)

	// Disabled credential must map to 502 CLOUDFLARE_API_FAILED (credential_denied), never 401.
	if _, err := db.ExecContext(t.Context(), `UPDATE cloudflare_credentials SET enabled=0 WHERE id=?`, credA); err != nil {
		t.Fatal(err)
	}
	err := func() error {
		_, e := svcBusy.ListRecords(t.Context(), credA, "zone1", dns.ListFilter{})
		return e
	}()
	assertAppErr(t, err, 502, apperr.CodeCloudflareAPIFailed)
	if strings.Contains(err.Error(), "token-a") {
		t.Fatalf("error leaked token: %v", err)
	}

	// Upstream 429 & 503 no blind retry.
	if _, err := db.ExecContext(t.Context(), `UPDATE cloudflare_credentials SET enabled=1 WHERE id=?`, credA); err != nil {
		t.Fatal(err)
	}
	_, _, svc, credA2, _ := setupDNSService(t, fake, nil)
	calls := 0
	fake.statusHook = func(r *http.Request) *http.Response {
		if r.Method == http.MethodPost {
			calls++
			res := jsonResp(429, map[string]any{"success": false, "errors": []map[string]any{{"code": 10000, "message": "secret-upstream-error token-a"}}})
			res.Header.Set("Retry-After", "45")
			return res
		}
		return nil
	}
	err = func() error {
		_, e := svc.CreateRecord(context.Background(), credA2, "zone1", dns.CreateInput{Type: "A", Name: "x", Content: "1.2.3.4"})
		return e
	}()
	assertAppErr(t, err, 429, apperr.CodeRateLimited)
	if calls != 1 || strings.Contains(err.Error(), "secret-upstream-error") || strings.Contains(err.Error(), "token-a") {
		t.Fatalf("unexpected retry or leak: calls=%d err=%v", calls, err)
	}
}

func assertAppErr(t *testing.T, err error, status int, code string) {
	t.Helper()
	var appErr *apperr.AppError
	if !errors.As(err, &appErr) {
		t.Fatalf("expected AppError(%d, %s), got %v", status, code, err)
	}
	if appErr.Status != status || appErr.Code != code {
		t.Fatalf("expected AppError(%d, %s), got (%d, %s, %v)", status, code, appErr.Status, appErr.Code, appErr.Details)
	}
}
