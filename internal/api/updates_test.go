package api

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/kongshan4219/stackpier/internal/config"
	"github.com/kongshan4219/stackpier/internal/store"
)

func TestSystemRestoreProtectsBackupGeneration(t *testing.T) {
	root := t.TempDir()
	dir := filepath.Join(root, "data")
	db, err := store.Open(t.Context(), filepath.Join(dir, "stackpier.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	for name, content := range map[string]string{"VERSION": "v0.7.1", "config.json": `{"master_key":"test"}`} {
		if err := os.WriteFile(filepath.Join(root, name), []byte(content), 0600); err != nil {
			t.Fatal(err)
		}
	}
	u := NewSystemUpdates(db, root)
	u.ready = func() bool { return true }
	legacy := strings.Repeat("a", 32)
	submitted := 0
	u.backups = func(ctx context.Context, req backupRequest) (backupReply, error) {
		if req.Action == "list" {
			return backupReply{Backups: []systemBackup{{ID: legacy, Version: "v0.6.1", CanRestore: true, CanDelete: true}, {ID: strings.Repeat("b", 32), Version: "v0.7.0", CanRestore: true}}}, nil
		}
		submitted++
		return backupReply{Operation: &updateOperation{Kind: "restore", Version: req.Version, Status: "backing_up"}}, nil
	}
	h := NewRouter("test", nil, nil, u)
	request := func(method, path, body string, status int) string {
		t.Helper()
		r := httptest.NewRequest(method, path, strings.NewReader(body))
		r.Header.Set("Authorization", "Bearer test")
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		if w.Code != status {
			t.Fatalf("HTTP %d: %s", w.Code, w.Body)
		}
		return w.Body.String()
	}
	restore := backupsPath + "/" + legacy + "/restore"
	const body = `{"version":"v0.6.1"}`
	request("POST", restore, body, 202)
	if err := (config.Config{DataDir: dir}).MarkBackupUsed("0bfeb99b-cba0-4bc2-bf1d-5c7f0080dc56"); err != nil {
		t.Fatal(err)
	}
	list := request("GET", backupsPath, "", 200)
	if !strings.Contains(list, `"reason":"backup_generation_unsupported"`) || !strings.Contains(list, `"backup_impact":`) ||
		!strings.Contains(list, `"can_delete":true,"can_restore":false`) || !strings.Contains(list, `"can_restore":true`) {
		t.Fatalf("unsafe or overly broad rollback restriction: %s", list)
	}
	if conflict := request("POST", restore, body, 409); !strings.Contains(conflict, "backup_generation_unsupported") || submitted != 1 {
		t.Fatalf("legacy restore reached updater: %d %s", submitted, conflict)
	}
}

type releaseTransport func(*http.Request) (*http.Response, error)

func (rt releaseTransport) RoundTrip(r *http.Request) (*http.Response, error) { return rt(r) }

func TestSystemUpdate(t *testing.T) {
	root := t.TempDir()
	db, err := store.Open(t.Context(), filepath.Join(root, "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	write := func(name, s string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(root, name), []byte(s), 0600); err != nil {
			t.Fatal(err)
		}
	}
	write("VERSION", "v0.9.1\n")
	u := NewSystemUpdates(db, root)
	release := `{"tag_name":"v0.10.0","published_at":"2026-12-01T00:00:00Z","body":"<script>alert(1)</script>","assets":[{"name":"stackpier-linux-amd64"},{"name":"SHA256SUMS"},{"name":"install.sh"}]}`
	upstream := release
	queries, submissions := 0, 0
	u.client.Transport = releaseTransport(func(r *http.Request) (*http.Response, error) {
		queries++
		if r.URL.String() != "https://api.github.com/repos/kongshan4219/stackpier/releases/latest" || r.Header.Get("Authorization") != "" {
			t.Fatal("unexpected release request")
		}
		return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(upstream))}, nil
	})
	u.ready = func() bool { return true }
	u.selfUpdate = func(context.Context) bool { return true }
	u.send = func(ctx context.Context, version string) (*updateOperation, error) {
		submissions++
		if version != "v0.10.0" {
			t.Fatal(version)
		}
		write("update-status.json", `{"version":"v0.10.0","status":"downloading"}`)
		return &updateOperation{Version: version, Status: "downloading"}, nil
	}
	h := NewRouter("test-key", nil, func(m *http.ServeMux) {
		m.HandleFunc("POST /other", func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(204) })
	}, u)
	request := func(method, path, body string, auth bool, status int) string {
		t.Helper()
		r := httptest.NewRequest(method, path, strings.NewReader(body))
		if auth {
			r.Header.Set("Authorization", "Bearer test-key")
		}
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		if w.Code != status {
			t.Fatalf("%s %s: got %d, expected %d: %s", method, path, w.Code, status, w.Body)
		}
		return w.Body.String()
	}
	const path = "/api/v1/system/update"
	const post = `{"version":"v0.10.0"}`
	request("GET", path, "", false, 401)
	request("GET", path+"/latest", "", false, 401)
	request("POST", path, post, false, 401)
	if queries != 0 {
		t.Fatal("unauthorized network request")
	}
	var reply struct {
		Data struct {
			Newer, Installable bool
			Version, Notes     string
		}
	}
	if json.Unmarshal([]byte(request("GET", path+"/latest", "", true, 200)), &reply) != nil || !reply.Data.Newer || !reply.Data.Installable || reply.Data.Version != "v0.10.0" || reply.Data.Notes != "<script>alert(1)</script>" {
		t.Fatal(reply)
	}
	for _, bad := range []string{`{"version":"v0.10.0","url":"file:///tmp"}`, `{"version":"v0.10.0-pre"}`, `{"version":"../v0.10.0"}`} {
		request("POST", path, bad, true, 400)
	}
	for _, bad := range []string{`{"version":"v0.9.1"}`, `{"version":"v0.8.0"}`, `{"version":"v9.0.0"}`} {
		request("POST", path, bad, true, 409)
	}
	for _, replacement := range []string{"", `{"name":"install.sh"},{"name":"install.sh"},`} {
		upstream = strings.Replace(release, `{"name":"SHA256SUMS"},{"name":"install.sh"}`, replacement+`{"name":"SHA256SUMS"}`, 1)
		if !strings.Contains(request("GET", path+"/latest", "", true, 200), `"installable":false`) {
			t.Fatal("missing or ambiguous installer accepted")
		}
		request("POST", path, post, true, 409)
	}
	upstream = strings.Replace(release, "SHA256SUMS", "something", 1)
	request("POST", path, post, true, 409)
	upstream = strings.Replace(release, "{", `{"prerelease":true,`, 1)
	request("GET", path+"/latest", "", true, 502)
	upstream = release
	if _, err := db.Exec("INSERT INTO template_operations VALUES('busy','running','{}')"); err != nil {
		t.Fatal(err)
	}
	request("POST", path, post, true, 409)
	if _, err := db.Exec("DELETE FROM template_operations"); err != nil {
		t.Fatal(err)
	}
	u.ready = func() bool { return false }
	request("POST", path, post, true, 503)
	u.ready = func() bool { return true }
	u.selfUpdate = func(context.Context) bool { return false }
	if body := request("GET", path, "", true, 200); !strings.Contains(body, `"enabled":true`) ||
		!strings.Contains(body, `"self_update":false`) || !strings.Contains(body, "安装脚本") {
		t.Fatal("legacy worker must retain backup access and show bootstrap instructions", body)
	}
	request("POST", path, post, true, 503)
	u.selfUpdate = func(context.Context) bool { return true }
	if !strings.Contains(request("GET", path, "", true, 200), `"self_update":true`) {
		t.Fatal("missing self-update capability")
	}
	// Admission must refuse an in-flight write even before its task is persisted.
	u.gate.RLock()
	request("POST", path, post, true, 409)
	u.gate.RUnlock()
	u.gate.Lock()
	request("POST", "/other", "", true, 409)
	request("GET", path, "", true, 200)
	u.gate.Unlock()
	request("POST", path, post, true, 202)
	request("POST", path, post, true, 409)
	request("POST", "/other", "", true, 409)
	if !strings.Contains(request("GET", path, "", true, 200), "downloading") || submissions != 1 {
		t.Fatal("lost update status or submitted twice")
	}
	write("update-status.json", `{"version":"v0.10.0","status":"rolled_back"}`)
	request("POST", "/other", "", true, 204)
	if !strings.Contains(request("GET", path, "", true, 200), "rolled_back") {
		t.Fatal("missing rollback status")
	}
	const backups = path + "/backups"
	const id = "abcd1234abcd1234abcd1234abcd1234"
	const selected = backups + "/" + id
	const restore = selected + "/restore"
	const target = `{"version":"v0.8.0"}`
	request("GET", backups, "", false, 401)
	request("DELETE", selected, "", false, 401)
	request("POST", restore, target, false, 401)
	request("POST", restore, `{"version":"v0.8.0","path":"other"}`, true, 400)
	request("DELETE", selected, "{}", true, 400)
	request("DELETE", backups+"/bogus", "", true, 400)
	request("GET", backups+"?path=x", "", true, 400)
	u.backups = func(_ context.Context, req backupRequest) (backupReply, error) {
		return backupReply{}, io.EOF // Worker predates backup management.
	}
	request("GET", backups, "", true, 503)
	var calls []string
	u.backups = func(_ context.Context, req backupRequest) (backupReply, error) {
		calls = append(calls, req.Action)
		if req.Action == "list" {
			return backupReply{Backups: []systemBackup{{ID: id, Version: "v0.8.0", CanRestore: true}, {ID: strings.Repeat("a", 32), Version: "v0.5.0", CanRestore: true, CanDelete: true}}}, nil
		}
		if req.ID != id {
			return backupReply{Error: "not_found"}, nil
		}
		if req.Action == "delete" {
			return backupReply{Deleted: id}, nil
		}
		if req.Version != "v0.8.0" {
			return backupReply{Error: "conflict"}, nil
		}
		write("update-status.json", `{"kind":"restore","version":"v0.8.0","status":"backing_up"}`)
		return backupReply{Operation: &updateOperation{Kind: "restore", Version: req.Version, Status: "backing_up"}}, nil
	}
	listBody := request("GET", backups, "", true, 200)
	request("POST", restore, `{"version":"v0.5.0"}`, true, 409)
	if !strings.Contains(listBody, `"can_restore":false`) || !strings.Contains(listBody, "v0.6.0") || !strings.Contains(listBody, `"can_restore":true`) {
		t.Fatal("missing backup")
	}
	u.gate.RLock()
	request("DELETE", selected, "", true, 409)
	request("POST", restore, target, true, 409)
	u.gate.RUnlock()
	request("DELETE", backups+"/"+strings.Repeat("f", 32), "", true, 404)
	request("POST", restore, post, true, 409)
	if _, err := db.Exec("INSERT INTO template_operations VALUES('busy','running','{}')"); err != nil {
		t.Fatal(err)
	}
	request("POST", restore, target, true, 409)
	if _, err := db.Exec("DELETE FROM template_operations"); err != nil {
		t.Fatal(err)
	}
	request("DELETE", selected, "", true, 200)
	request("POST", restore, target, true, 202)
	request("POST", restore, target, true, 409)
	request("DELETE", selected, "", true, 409)
	request("POST", path, post, true, 409)
	if !strings.Contains(request("GET", path, "", true, 200), `"kind":"restore"`) || strings.Join(calls, ",") != "list,delete,restore,delete,restore" {
		t.Fatal("unexpected backup operations", calls)
	}
	write("update-status.json", `{"status":"succeeded","kind":"restore"}`)
	for _, record := range []string{"broken", `{"status":"installing","pid":2147483647}`, `{"status":"recovery_required"}`} {
		write("update-status.json", record)
		if !strings.Contains(request("GET", path, "", true, 200), "recovery_required") {
			t.Fatal("interrupted operation did not require recovery")
		}
		request("POST", path, post, true, 409)
		request("POST", "/other", "", true, 409)
	}
}

func TestSystemUpdateVersions(t *testing.T) {
	for _, c := range []struct {
		from, to string
		want     bool
	}{
		{"v0.9.9", "v0.10.0", true},
		{"v1.0.0-pre", "v1.0.0", true},
		{"v1.0.1", "v1.0.0", false},
		{"v1.0.1", "v2.0.0-pre", false},
		{"unknown", "v1.0.0", false},
		{"v0.3.0", "v1.0.00", false},
	} {
		if got := newerRelease(c.from, c.to); got != c.want {
			t.Errorf("%s -> %s got %t, want %t", c.from, c.to, got, c.want)
		}
	}
}
