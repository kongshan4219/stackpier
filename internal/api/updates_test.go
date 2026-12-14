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

	"github.com/kongshan4219/stackpier/internal/store"
)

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
	release := `{"tag_name":"v0.10.0","published_at":"2026-12-01T00:00:00Z","body":"<script>alert(1)</script>","assets":[{"name":"stackpier-linux-amd64"},{"name":"SHA256SUMS"}]}`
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
