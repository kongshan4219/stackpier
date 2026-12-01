package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/kongshan4219/stackpier/internal/config"
	"github.com/kongshan4219/stackpier/internal/store"
)

func TestRunRecoversAndCleansBeforeServing(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	dir := t.TempDir()
	configPath := filepath.Join(dir, "config.json")
	cfg, _, err := config.LoadOrCreate(configPath)
	if err != nil {
		t.Fatal(err)
	}
	artifacts := filepath.Join(cfg.DataDir, "artifacts")
	if err := os.MkdirAll(artifacts, 0700); err != nil {
		t.Fatal(err)
	}
	orphan := filepath.Join(artifacts, ".tmp-interrupted")
	if err := os.WriteFile(orphan, []byte("partial"), 0600); err != nil {
		t.Fatal(err)
	}
	db, err := store.Open(ctx, cfg.DBPath)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	const now = "2026-12-01T00:00:00+08:00"
	_, err = db.Exec(`INSERT INTO servers(id,name,host,username,auth_type,ssh_secret,monitor_enabled,created_at,updated_at) VALUES('s','fixture','localhost','root','password','fixture',0,?,?)`, now, now)
	if err != nil {
		t.Fatal(err)
	}
	for i, status := range []string{"pending", "running"} {
		id := fmt.Sprint(i)
		_, err = db.Exec(`INSERT INTO workloads(id,server_id,slug,name,type,spec_json,desired_state,observed_state,created_at,updated_at) VALUES(?,'s',?,'fixture','systemd_service','{}','running','deploying',?,?)`, id, "w"+id, now, now)
		if err != nil {
			t.Fatal(err)
		}
		_, err = db.Exec(`INSERT INTO tasks(id,server_id,workload_id,action,status,created_at) VALUES(?,'s',?,'deploy',?,?)`, id, id, status, now)
		if err != nil {
			t.Fatal(err)
		}
		_, err = db.Exec(`INSERT INTO task_executions(task_id,workload_id,input_json,created_at) VALUES(?,?,'{}',?)`, id, id, now)
		if err != nil {
			t.Fatal(err)
		}
	}
	addr, exited := startRunForTest(t, ctx, runOptions{configPath: configPath, listenAddrOverride: "127.0.0.1:0"}, nil)
	defer func() {
		cancel()
		if err := waitRunExit(t, exited); err != nil {
			t.Error(err)
		}
	}()
	client := &http.Client{Timeout: 3 * time.Second}
	for _, id := range []string{"0", "1"} {
		code, _, body := doHTTPRequest(t, client, "GET", "http://"+addr+"/api/v1/tasks/"+id, cfg.MasterKey)
		var response struct {
			Data struct {
				Status     string
				Code       string  `json:"error_code"`
				FinishedAt *string `json:"finished_at"`
			}
		}
		if err := json.Unmarshal(body, &response); err != nil || code != 200 || response.Data.Code != "TASK_INTERRUPTED" || response.Data.Status != "failed" || response.Data.FinishedAt == nil {
			t.Fatalf("recovery %s: %d %s", id, code, body)
		}
	}
	var left int
	if err := db.QueryRow(`SELECT (SELECT COUNT(*) FROM task_executions)+(SELECT COUNT(*) FROM workloads WHERE observed_state='deploying')`).Scan(&left); err != nil || left != 0 {
		t.Fatalf("recovery leftovers=%d err=%v", left, err)
	}
	if _, err := os.Stat(orphan); !os.IsNotExist(err) {
		t.Fatalf("orphan stat=%v", err)
	}
}
