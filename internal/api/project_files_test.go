package api_test

import (
	"encoding/json"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

const projectFiles = "project-templates/one/file"

func editBody(path, content, token string) string {
	b, _ := json.Marshal(map[string]string{"path": path, "content": content, "edit_token": token})
	return string(b)
}

func TestProjectFileEditing(t *testing.T) {
	b := binaryFixture(t)
	dir := filepath.Join(b.root, "one")
	write := func(path, content string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(dir, path), []byte(content), 0750); err != nil {
			t.Fatal(err)
		}
	}
	const path = "bin/设置 & +#.env"
	write(path, "first\r\n")
	write(".stackpier-scan", "")
	before, _ := os.Stat(filepath.Join(dir, path))
	req := httptest.NewRequest("GET", "/api/v1/"+projectFiles+"s", nil)
	req.Header.Set("Authorization", "Bearer key")
	w := httptest.NewRecorder()
	b.handler.ServeHTTP(w, req)
	var files struct{ Data []string }
	if w.Code != 200 || w.Header().Get("Cache-Control") != "no-store" || json.Unmarshal(w.Body.Bytes(), &files) != nil ||
		len(files.Data) != 2 || !slices.Contains(files.Data, path) || !slices.Contains(files.Data, "bin/server") {
		t.Fatalf("unexpected list: %d %v", w.Code, files.Data)
	}
	read := projectFiles + "?path=" + url.QueryEscape(path)
	file := b.call("GET", read, "", 200)
	if file["content"] != "first\r\n" || file["path"] != path || file["edit_token"] == "" {
		t.Fatal("wrong file")
	}
	token := file["edit_token"].(string)
	saved := b.call("PUT", projectFiles, editBody(path, "改动\r\n", token), 200)
	if saved["edit_token"] == token || saved["content"] != "改动\r\n" {
		t.Fatal("save did not refresh file")
	}
	err := b.call("PUT", projectFiles, editBody(path, "old tab", token), 409)
	if err["details"].(map[string]any)["reason"] != "file_changed" || b.call("GET", read, "", 200)["content"] != "改动\r\n" {
		t.Fatal("stale save")
	}
	b.call("PUT", projectFiles, editBody(path, "", saved["edit_token"].(string)), 200)
	after, e := os.Stat(filepath.Join(dir, path))
	if e != nil || after.Size() != 0 || after.Mode().Perm() != before.Mode().Perm() {
		t.Fatal("failed to clear file or preserve permissions")
	}
	server := b.call("GET", projectFiles+"?path=bin/server", "", 200)
	b.call("PUT", projectFiles, editBody("bin/server", "v2", server["edit_token"].(string)), 200)
	snapshots, _ := filepath.Glob(filepath.Join(dir, ".history", "*", "bin", "server"))
	if len(snapshots) != 1 {
		t.Fatal("unexpected registration")
	}
	if contents, e := os.ReadFile(snapshots[0]); e != nil || string(contents) != "v1" {
		t.Fatal("snapshot changed")
	}
	if _, e := os.Stat(filepath.Join(dir, ".stackpier-scan")); e != nil {
		t.Fatal(e)
	}
	id := b.call("POST", "project-templates/one/scan", "", 202)["operation_id"].(string)
	b.waitOperation("template-operations/" + id)
	snapshots, _ = filepath.Glob(filepath.Join(dir, ".history", "*", "bin", "server"))
	if len(snapshots) != 2 {
		t.Fatal("manual scan did not register changes")
	}
}

func TestProjectFileGuards(t *testing.T) {
	b := binaryFixture(t)
	dir := filepath.Join(b.root, "one")
	read := projectFiles + "?path=bin/server"
	for _, method := range []string{"GET", "PUT"} {
		w := httptest.NewRecorder()
		b.handler.ServeHTTP(w, httptest.NewRequest(method, "/api/v1/"+read, nil))
		if w.Code != 401 {
			t.Fatalf("unauthenticated %s: %d", method, w.Code)
		}
	}
	token := b.call("GET", read, "", 200)["edit_token"].(string)
	for _, path := range []string{"../other", "/etc/passwd", "bin\\server", "bin/../bin/server", "bin//server", ".history/1/bin/server", ".stackpier-lock", "bin/version.json", "bin", ""} {
		b.call("GET", projectFiles+"?path="+url.QueryEscape(path), "", 400)
		b.call("PUT", projectFiles, editBody(path, "bad", token), 400)
	}
	b.call("GET", read+"&path=bin/server", "", 400)
	b.call("GET", projectFiles+"?path=missing", "", 404)
	b.call("PUT", projectFiles, editBody("missing", "cannot create", token), 404)
	for _, body := range []string{
		`{"path":"bin/server","edit_token":"` + token + `"}`,
		`{"path":"bin/server","edit_token":"` + token + `","content":null}`,
		editBody("bin/server", "bad", ""),
		editBody("bin/server", "hello\x00", token),
		strings.Replace(editBody("bin/server", "bad", token), "bad", "\xff", 1),
	} {
		b.call("PUT", projectFiles, body, 400)
	}
	const limit = 256 << 10
	b.call("PUT", projectFiles, editBody("bin/server", strings.Repeat("a", limit+1), token), 413)
	for path, data := range map[string]string{".env": "v1", "binary": "\xff", "nul": "a\x00", "large": strings.Repeat("x", limit+1)} {
		if e := os.WriteFile(filepath.Join(dir, path), []byte(data), 0600); e != nil {
			t.Fatal(e)
		}
	}
	b.call("GET", projectFiles+"?path=binary", "", 400)
	b.call("GET", projectFiles+"?path=nul", "", 400)
	b.call("GET", projectFiles+"?path=large", "", 413)
	b.call("PUT", projectFiles, editBody(".env", "bad", token), 409)
	if e := os.Link(filepath.Join(dir, ".env"), filepath.Join(dir, "alias")); e != nil {
		t.Fatal(e)
	}
	b.call("GET", projectFiles+"?path=alias", "", 400)
	if e := os.WriteFile(filepath.Join(dir, ".stackpier-lock"), nil, 0600); e != nil {
		t.Fatal(e)
	}
	b.call("GET", read, "", 409)
	b.call("PUT", projectFiles, editBody("bin/server", "bad", token), 409)
	if v, e := os.ReadFile(filepath.Join(dir, "bin", "server")); e != nil || string(v) != "v1" {
		t.Fatal("guards failed")
	}
}
