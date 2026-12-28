package main

import (
	"context"
	"net/http"
	"os"
	"path/filepath"
	"testing"

	"github.com/kongshan4219/stackpier/internal/config"
)

func TestM6RuntimeRoutes(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	path := filepath.Join(t.TempDir(), "config.json")
	if err := os.WriteFile(path, []byte(`{"master_key":"test","artifact_dir":"projects"}`), 0600); err != nil {
		t.Fatal(err)
	}
	cfg, _, err := config.LoadOrCreate(path)
	if err != nil {
		t.Fatal(err)
	}
	addr, done := startRunForTest(t, ctx, runOptions{configPath: path, listenAddrOverride: "127.0.0.1:0"}, nil)
	defer func() {
		cancel()
		if err := waitRunExit(t, done); err != nil {
			t.Error(err)
		}
	}()
	for endpoint, want := range map[string]int{"artifacts": 404, "servers/demo/mapping-targets": 404, "servers/demo/docker-volumes": 404, "project-templates": 200, "workloads": 200, "tasks": 200} {
		code, _, body := doHTTPRequest(t, http.DefaultClient, "GET", "http://"+addr+"/api/v1/"+endpoint, cfg.MasterKey)
		if code != want {
			t.Errorf("GET %s: %d %s", endpoint, code, body)
		}
	}
}
