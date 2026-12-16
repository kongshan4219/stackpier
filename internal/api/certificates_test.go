package api

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/json"
	"fmt"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/kongshan4219/stackpier/internal/certificate"
	"github.com/kongshan4219/stackpier/internal/certificate/issuance/issuancetest"
	"github.com/kongshan4219/stackpier/internal/store"
)

type certificateAPI struct {
	t   *testing.T
	api http.Handler
}

func (a certificateAPI) send(method, path, key string, body any, want int) []byte {
	a.t.Helper()
	raw, _ := json.Marshal(body)
	if body == nil {
		raw = nil
	}
	req := httptest.NewRequest(method, "/api/v1/"+path, bytes.NewReader(raw))
	if want != 401 {
		req.Header.Set("Authorization", "Bearer fixture")
	}
	if key != "" {
		req.Header.Set("Idempotency-Key", key)
	}
	w := httptest.NewRecorder()
	a.api.ServeHTTP(w, req)
	if strings.Contains(w.Body.String(), "PRIVATE KEY") || strings.Contains(w.Body.String(), "api_token") || strings.Contains(w.Body.String(), "first-secret") {
		a.t.Fatalf("%s leaked credentials", path)
	}
	if w.Code != want {
		a.t.Fatalf("%s %s: %d (expected %d): %s", method, path, w.Code, want, w.Body.String())
	}
	if want != 401 && w.Header().Get("Cache-Control") != "no-store" {
		a.t.Fatal("cacheable response")
	}
	if w.Header().Get("Content-Type") == "application/x-pem-file" {
		if w.Header().Get("Content-Disposition") != `attachment; filename="fullchain.pem"` {
			a.t.Fatal("unexpected download name")
		}
		return w.Body.Bytes()
	}
	var result struct {
		Data json.RawMessage `json:"data"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &result); err != nil {
		a.t.Fatal(err)
	}
	return result.Data
}

type certObject = map[string]any

func TestUpdateExcludesLocalCertificateOperations(t *testing.T) {
	root := t.TempDir()
	db, err := store.Open(t.Context(), filepath.Join(root, "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	u := NewSystemUpdates(db, root)
	for _, step := range []struct {
		query string
		busy  bool
	}{
		{"INSERT INTO certificate_runs(id,action,trigger,status,stage,created_at,updated_at) VALUES('r','issue','manual','pending','order','','')", true},
		{"UPDATE certificate_runs SET status='running'", true},
		{"UPDATE certificate_runs SET status='needs_review'", false},
		{"INSERT INTO certificate_file_operations(id,run_id,certificate_id,action,stage,data_json,created_at,updated_at) VALUES('f','r','c','publish','ready','{}','','')", true},
		{"UPDATE certificate_file_operations SET stage='done'", false},
	} {
		if _, err = db.Exec(step.query); err != nil {
			t.Fatal(err)
		}
		if err = u.checkIdle(t.Context()); (err != nil) != step.busy {
			t.Fatalf("idle after %s: %v", step.query, err)
		}
	}
}

func (a certificateAPI) call(method, path string, body any, want int) certObject {
	a.t.Helper()
	var obj certObject
	raw := a.send(method, path, uuid.NewString(), body, want)
	if want < 400 {
		if e := json.Unmarshal(raw, &obj); e != nil {
			a.t.Fatal(e)
		}
	}
	return obj
}

func (a certificateAPI) wait(id any, status string) certObject {
	a.t.Helper()
	end := time.Now().Add(30 * time.Second)
	for time.Now().Before(end) {
		run := a.call("GET", fmt.Sprint("certificate-runs/", id), nil, 200)
		switch run["status"] {
		case "pending", "running":
			time.Sleep(20 * time.Millisecond)
		case status:
			return run
		default:
			a.t.Fatalf("run expected %s: %+v", status, run)
		}
	}
	a.t.Fatalf("timeout: %v", id)
	return nil
}

func (a certificateAPI) confirmed(path string, in certObject, want int) certObject {
	a.t.Helper()
	in = maps.Clone(in)
	preview := a.call("POST", path+"/preview", in, 200)
	if preview["confirm_token"] == nil {
		a.t.Fatalf("blocked: %v", preview)
	}
	in["confirm_token"] = preview["confirm_token"]
	if strings.HasSuffix(path, "/delete") && !strings.Contains(path, "/versions/") {
		in["confirm_directory_name"] = preview["scope"].(certObject)["directory_name"]
	}
	return a.call("POST", path, in, want)
}

func TestCertificateHTTPFlow(t *testing.T) {
	root := t.TempDir()
	db, err := store.Open(t.Context(), filepath.Join(root, "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	p := issuancetest.New(t)
	s := certificate.New(db, root, certificate.Options{Roots: p.Roots, Issuance: p.Options()})
	if err = s.Initialize(); err != nil {
		t.Fatal(err)
	}
	u := NewSystemUpdates(db, root)
	a := certificateAPI{t, NewManagementRouter(db, "fixture", nil, func(m *http.ServeMux) { RegisterCertificateRoutes(m, s) }, u)}
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})
	defer func() { cancel(); <-done }()
	go func() { s.Run(ctx); close(done) }()
	for _, path := range []string{"certificates", "certificate-runs", "cloudflare/credentials", "certificate-accounts", "certificate-settings", "certificates/a/versions/b/fullchain"} {
		a.send("GET", path, "", nil, 401)
	}
	a.send("POST", "cloudflare/credentials", "", certObject{"name": "x", "api_token": "first-secret"}, 400)
	a.call("POST", "cloudflare/credentials", certObject{"name": "x", "api_token": strings.Repeat("x", 1<<20)}, 413)
	a.call("POST", "certificates/import/preview", certObject{"name": "x", "fullchain_pem": "bad", "private_key_pem": "bad"}, 422)
	a.call("POST", "certificates/preview", certObject{"name": "x", "first-secret": "bad"}, 400)
	a.call("GET", "certificates/x/versions/y/fullchain", nil, 404)
	a.call("GET", "certificates?limit=201", nil, 400)
	a.call("PUT", "certificate-settings", certObject{"revision": 1, "check_time": "03:00", "webhook_ids": []string{"unknown"}}, 400)
	c := a.call("POST", "cloudflare/credentials", certObject{"name": "cloud", "api_token": "first"}, 201)
	c2 := a.call("POST", "cloudflare/credentials", certObject{"name": "other", "api_token": "second"}, 201)
	cp := "cloudflare/credentials/" + c["id"].(string)
	a.call("POST", cp+"/verify", certObject{"revision": c["revision"]}, 200)
	a.send("GET", cp+"/zones", "", nil, 200)
	terms := a.call("GET", "certificate-accounts/terms?environment=production", nil, 200)
	q := a.call("POST", "certificate-accounts", certObject{"name": "fixture", "email": "test@example.org", "environment": "production", "terms_url": terms["terms_url"]}, 202)
	a.wait(q["run_id"], "succeeded")
	in := certObject{"name": "site", "primary_domain": "EXAMPLE.org.", "additional_domains": []string{"*.example.org", "other.org"}, "account_id": q["resource_id"], "default_credential_id": c["id"], "dns_bindings": []certObject{{"zone_id": "zone2", "credential_id": c2["id"]}}}
	preview := a.call("POST", "certificates/preview", in, 200)
	if p.Calls["/new-order"] != 0 || p.Writes != 0 || len(preview["scope"].(certObject)["dns_bindings"].([]any)) != 2 {
		t.Fatal("preview side effect or incomplete bindings")
	}
	if runtime.GOOS != "linux" {
		if preview["confirm_token"] != nil {
			t.Fatal("unavailable atomic publication ignored")
		}
		a.call("POST", "certificates", in, 503)
		return
	}
	in["confirm_token"] = preview["confirm_token"]
	in["name"] = "other"
	a.call("POST", "certificates", in, 409)
	in["name"] = "site"
	key := uuid.NewString()
	raw := a.send("POST", "certificates", key, in, 202)
	if replay := a.send("POST", "certificates", key, in, 202); !bytes.Equal(raw, replay) {
		t.Fatal("replay changed receipt")
	}
	var accepted certificate.Request
	if e := json.Unmarshal(raw, &accepted); e != nil {
		t.Fatal(e)
	}
	a.wait(*accepted.RunID, "succeeded")
	path := "certificates/" + *accepted.ResourceID
	item := a.call("GET", path, nil, 200)
	if item["directory_state"] != "consistent" || item["revision"] != float64(1) {
		t.Fatalf("item %+v", item)
	}
	original := item["current_version_id"].(string)
	link := path + "/versions/" + original
	public := a.send("GET", link+"/fullchain", "", nil, 200)
	priv, e := os.ReadFile(item["paths"].(certObject)["private_key"].(string))
	if e != nil {
		t.Fatal(e)
	}
	if _, e = tls.X509KeyPair(public, priv); e != nil {
		t.Fatal(e)
	}
	a.call("DELETE", cp+"?revision=1", nil, 409)
	imp := certObject{"fullchain_pem": string(public), "private_key_pem": string(priv), "name": "copy", "directory_name": "copy"}
	other := a.confirmed("certificates/import", imp, 202)
	a.wait(other["run_id"], "succeeded")
	otherPath := "certificates/" + other["resource_id"].(string)
	a.call("GET", otherPath+"/versions/"+original+"/fullchain", nil, 404)
	delete(imp, "name")
	delete(imp, "directory_name")
	imp["revision"] = 1
	a.wait(a.confirmed(otherPath+"/import", imp, 202)["run_id"], "skipped")
	a.call("POST", link+"/delete", certObject{"revision": 1}, 409)
	p.DenyDelete = true
	renewed := a.wait(a.confirmed(path+"/renew", certObject{"revision": 1}, 202)["run_id"], "succeeded")
	if renewed["cleanup_state"] != "pending" || renewed["after_version_id"] == original {
		t.Fatalf("published with pending cleanup: %+v", renewed)
	}
	a.call("POST", path+"/delete", certObject{"revision": 1}, 409)
	p.DenyDelete = false
	retry := a.call("POST", "certificate-runs/"+renewed["id"].(string)+"/retry", certObject{"revision": renewed["revision"], "stage": "cleanup"}, 202)
	clean := a.wait(retry["run_id"], "succeeded")
	if clean["cleanup_state"] != "completed" || len(p.Records) != 0 || p.Calls["/new-order"] != 2 {
		t.Fatalf("independent cleanup: %+v", clean)
	}
	if v := a.call("GET", path, nil, 200); v["needs_attention"] != false || v["current_version_id"] != renewed["after_version_id"] {
		t.Fatalf("stale cleanup or version: %+v", v)
	}
	a.wait(a.confirmed(path+"/restore", certObject{"revision": 1, "version_id": original}, 202)["run_id"], "succeeded")
	restored := a.call("GET", path, nil, 200)
	if restored["current_version_id"] != original || restored["auto_renew"] != false {
		t.Fatal("restore failed")
	}
	a.wait(a.confirmed(path+"/delete", certObject{"revision": restored["revision"]}, 202)["run_id"], "succeeded")
	a.call("GET", path, nil, 404)
	if p.Calls["/new-order"] != 2 {
		t.Fatal("unexpected order count")
	}
	if err := u.checkIdle(t.Context()); err != nil {
		t.Fatal(err)
	}
}
