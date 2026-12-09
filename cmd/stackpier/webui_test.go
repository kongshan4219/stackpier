//go:build webui

package main

import (
	"bytes"
	"io/fs"
	"net/http"
	"net/url"
	"os"
	"strings"
	"testing"
)

func testFrontend(t *testing.T, client *http.Client, baseURL string) {
	dist := os.DirFS("../../internal/webui/dist")
	index, err := fs.ReadFile(dist, "index.html")
	if err != nil {
		t.Fatal(err)
	}
	status, ct, body := doHTTPRequest(t, client, http.MethodGet, baseURL+"/", "")
	if status != http.StatusOK || !strings.HasPrefix(ct, "text/html") || !bytes.Equal(body, index) {
		t.Fatalf("GET / = %d %s (%d bytes), want embedded index.html", status, ct, len(body))
	}
	status, ct, body = doHTTPRequest(t, client, http.MethodHead, baseURL+"/", "")
	if status != http.StatusOK || !strings.HasPrefix(ct, "text/html") || len(body) != 0 {
		t.Fatalf("HEAD / = %d %s (%d bytes)", status, ct, len(body))
	}

	// Compare the entire staged Vite output, including assets with build-specific names.
	err = fs.WalkDir(dist, ".", func(name string, entry fs.DirEntry, err error) error {
		if err != nil || name == "." || name == "api" || strings.HasPrefix(name, "api/") {
			return err
		}
		path := (&url.URL{Path: "/" + name}).EscapedPath()
		if entry.IsDir() {
			for _, suffix := range []string{"", "/"} {
				status, _, _ := doHTTPRequest(t, client, http.MethodGet, baseURL+path+suffix, "")
				if status != http.StatusNotFound {
					t.Errorf("GET %s%s = %d, want 404", path, suffix, status)
				}
			}
			return nil
		}
		want, err := fs.ReadFile(dist, name)
		if err != nil {
			return err
		}
		status, ct, body := doHTTPRequest(t, client, http.MethodGet, baseURL+path, "")
		switch {
		case strings.HasSuffix(name, ".js") && !strings.Contains(ct, "javascript"):
			t.Errorf("GET %s Content-Type = %q, want JavaScript", path, ct)
		case strings.HasSuffix(name, ".css") && !strings.HasPrefix(ct, "text/css"):
			t.Errorf("GET %s Content-Type = %q, want CSS", path, ct)
		}
		if status != http.StatusOK || !bytes.Equal(body, want) {
			t.Errorf("GET %s = %d (%d bytes), want staged file (%d bytes)", path, status, len(body), len(want))
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{"/assets/missing.js", "/servers/missing", "/apiary"} {
		status, ct, _ := doHTTPRequest(t, client, http.MethodGet, baseURL+path, "")
		if status != http.StatusNotFound || strings.HasPrefix(ct, "text/html") {
			t.Errorf("GET %s = %d %s, want non-HTML 404", path, status, ct)
		}
	}
	status, _, _ = doHTTPRequest(t, client, http.MethodPost, baseURL+"/", "")
	if status != http.StatusMethodNotAllowed {
		t.Errorf("POST / = %d, want 405", status)
	}
}
