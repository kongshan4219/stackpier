package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/kongshan4219/stackpier/internal/config"
)

type projectClient struct {
	t         *testing.T
	addr, key string
}

func (p projectClient) request(method, path string, body any, want int) map[string]any {
	p.t.Helper()
	var input io.Reader
	mime := "application/json"
	if fn, ok := body.(func(*multipart.Writer)); ok {
		var b bytes.Buffer
		w := multipart.NewWriter(&b)
		fn(w)
		if err := w.Close(); err != nil {
			p.t.Fatal(err)
		}
		input = &b
		mime = w.FormDataContentType()
	} else if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			p.t.Fatal(err)
		}
		input = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(p.t.Context(), method, "http://"+p.addr+"/api/v1/"+path, input)
	if err != nil {
		p.t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer "+p.key)
	req.Header.Set("Content-Type", mime)
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		p.t.Fatal(err)
	}
	defer res.Body.Close()
	data, err := io.ReadAll(res.Body)
	if err != nil {
		p.t.Fatal(err)
	}
	if res.StatusCode != want {
		p.t.Fatalf("%s %s: status %d want %d: %s", method, path, res.StatusCode, want, data)
	}
	var result map[string]any
	if err = json.Unmarshal(data, &result); err != nil {
		p.t.Fatal(err)
	}
	return result
}
func (p projectClient) scan(name string) string {
	op := p.request("POST", "project-templates/"+name+"/scan", nil, 202)["data"].(map[string]any)
	for deadline := time.Now().Add(30 * time.Second); time.Now().Before(deadline); {
		r := p.request("GET", "template-operations/"+op["operation_id"].(string), nil, 200)["data"].(map[string]any)
		if r["status"] == "completed" {
			return r["items"].([]any)[0].(map[string]any)["result"].(string)
		}
		if r["status"] != "pending" && r["status"] != "running" {
			p.t.Fatalf("scan %s failed: %+v", name, r)
		}
		time.Sleep(20 * time.Millisecond)
	}
	p.t.Fatalf("scan %s timed out: %s", name, op["operation_id"])
	return ""
}
func TestM6ProjectLifecycle(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.json")
	if err := os.WriteFile(path, []byte(`{"master_key":"test","artifact_dir":"projects","max_artifact_size_bytes":1024}`), 0600); err != nil {
		t.Fatal(err)
	}
	cfg, _, err := config.LoadOrCreate(path)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	addr, done := startRunForTest(t, ctx, runOptions{configPath: path, listenAddrOverride: "127.0.0.1:0"}, nil)
	defer func() {
		cancel()
		if err := waitRunExit(t, done); err != nil {
			t.Error(err)
		}
	}()
	p := projectClient{t, addr, cfg.MasterKey}
	const base = "project-templates/"
	name := "示例"
	root := filepath.Join(dir, "projects", name)
	preview := func() map[string]any {
		return p.request("POST", base+"upload-preview", map[string]any{"template_name": name}, 200)["data"].(map[string]any)
	}
	token := preview()["upload_token"]
	upload := func(filename, content string, confirm bool, want int) map[string]any {
		return p.request("POST", base+"upload", func(w *multipart.Writer) {
			manifest := map[string]any{"template_name": name, "upload_token": token, "auto_scan": true, "entries": []any{
				map[string]any{"path": "目录", "type": "directory"},
				map[string]any{"path": "empty", "type": "directory"},
				map[string]any{"path": "目录/" + filename, "type": "file", "file_index": 0},
				map[string]any{"path": ".env", "type": "file", "file_index": 1},
			}}
			if confirm {
				manifest["confirm_overwrite"] = true
			}
			raw, _ := json.Marshal(manifest)
			w.WriteField("manifest", string(raw))
			w.CreateFormFile("file_1", ".env")
			f, _ := w.CreateFormFile("file_0", filename)
			io.WriteString(f, content)
		}, want)
	}
	for _, bad := range []string{"version.json", ".history", ".stackpier-scan", ".stackpier-lock", ".pruned"} {
		r := upload(bad, "no", false, 400)
		if r["error"].(map[string]any)["details"].(map[string]any)["reason"] != "reserved_name" {
			t.Fatal(r)
		}
	}
	upload("app", strings.Repeat("a", 1025), false, 413)
	if _, err := os.Stat(root); !os.IsNotExist(err) {
		t.Fatal("failed upload created a template")
	}
	uploaded := upload("app", "v1", false, 200)["data"].(map[string]any)
	root = filepath.Join(dir, "projects", uploaded["template_id"].(string))
	if uploaded["latest_version"] != nil {
		t.Fatal("upload registered automatically")
	}
	if preview()["requires_overwrite_confirmation"] != true {
		t.Fatal("no overwrite confirmation")
	}
	if got := p.scan(name); got != "registered" {
		t.Fatal(got)
	}
	if got := p.scan(name); got != "unchanged" {
		t.Fatal(got)
	}
	versions := func() []any { return p.request("GET", base+name+"/versions", nil, 200)["data"].([]any) }
	v := versions()[0].(map[string]any)["version"].(float64)
	snapshot := filepath.Join(root, ".history", fmt.Sprintf("%.0f", v))
	if st, e := os.Stat(filepath.Join(snapshot, "empty")); e != nil || !st.IsDir() {
		t.Fatal("missing empty dir")
	}
	details := p.request("GET", base+name+"/versions/"+fmt.Sprintf("%.0f", v), nil, 200)["data"].(map[string]any)
	if details["template_name"] != name || len(details["entries"].([]any)) != 4 {
		t.Fatal(details)
	}
	token = preview()["upload_token"]
	file := filepath.Join(root, "目录", "app")
	if err = os.WriteFile(file, []byte("v2"), 0644); err != nil {
		t.Fatal(err)
	}
	upload("app", "v3", false, 409)
	token = preview()["upload_token"]
	upload("app", "v3", false, 400)
	upload("app", "v3", true, 200)
	if b, _ := os.ReadFile(filepath.Join(snapshot, "目录", "app")); string(b) != "v1" {
		t.Fatal("snapshot changed")
	}
	if b, _ := os.ReadFile(file); string(b) != "v3" {
		t.Fatal("replacement missing")
	}
	if _, e := os.Stat(filepath.Join(root, ".stackpier-scan")); e != nil {
		t.Fatal(e)
	}
	if p.scan(name) != "registered" || len(versions()) != 2 {
		t.Fatal("new version missing")
	}
	p.request("PATCH", base+name, map[string]bool{"auto_scan": false}, 200)
	marker := filepath.Join(root, ".stackpier-lock")
	if err = os.WriteFile(marker, nil, 0600); err != nil {
		t.Fatal(err)
	}
	if preview()["upload_token"] != nil || p.scan(name) != "skipped" {
		t.Fatal("lock ignored")
	}
	if err = os.Remove(marker); err != nil {
		t.Fatal(err)
	}
	del := func() any {
		return p.request("POST", base+name+"/delete-preview", nil, 200)["data"].(map[string]any)["delete_token"]
	}
	dto := map[string]any{"delete_token": del(), "confirm_template_name": name}
	if err = os.WriteFile(file, []byte("v4"), 0644); err != nil {
		t.Fatal(err)
	}
	p.request("DELETE", base+name, dto, 409)
	dto["delete_token"] = del()
	p.request("DELETE", base+name, dto, 200)
	if _, err = os.Stat(root); !os.IsNotExist(err) {
		t.Fatal("delete failed")
	}
}
