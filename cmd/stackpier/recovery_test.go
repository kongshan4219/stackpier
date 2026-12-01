package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/kongshan4219/stackpier/internal/config"
	"github.com/kongshan4219/stackpier/internal/store"
)

func TestDuplicateStorage(t *testing.T) {
	if configPath := os.Getenv("STACKPIER_TEST_CONTENDER"); configPath != "" {
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		err := run(ctx, runOptions{configPath: configPath, listenAddrOverride: "127.0.0.1:0", onListen: func(string) { cancel() }}, nil)
		if err == nil || !strings.Contains(err.Error(), "storage in use") {
			t.Fatalf("contender: %v", err)
		}
		return
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	configPath := filepath.Join(t.TempDir(), "config.json")
	cfg, _, err := config.LoadOrCreate(configPath)
	if err != nil {
		t.Fatal(err)
	}
	_, exited := startRunForTest(t, ctx, runOptions{configPath: configPath, listenAddrOverride: "127.0.0.1:0"}, nil)
	defer func() {
		cancel()
		if err := waitRunExit(t, exited); err != nil {
			t.Error(err)
		}
	}()
	db, err := store.Open(ctx, cfg.DBPath)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err = db.Exec(`INSERT INTO servers(id,name,host,username,auth_type,ssh_secret,monitor_enabled,created_at,updated_at) VALUES('s','fixture','localhost','root','password','fixture',0,'now','now'); INSERT INTO tasks(id,server_id,action,status,created_at) VALUES('live','s','deploy','running','now')`); err != nil {
		t.Fatal(err)
	}
	upload := filepath.Join(cfg.DataDir, "artifacts", ".tmp-live")
	if err = os.MkdirAll(filepath.Dir(upload), 0700); err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(upload, []byte("partial"), 0600); err != nil {
		t.Fatal(err)
	}
	for _, shared := range []string{"db", "data"} {
		t.Run(shared, func(t *testing.T) {
			c := cfg
			dir := t.TempDir()
			if shared == "db" {
				c.DataDir = dir
			} else {
				c.DBPath = filepath.Join(dir, "other.db")
			}
			b, err := json.Marshal(c)
			if err != nil {
				t.Fatal(err)
			}
			p := filepath.Join(dir, "other.json")
			if err = os.WriteFile(p, b, 0600); err != nil {
				t.Fatal(err)
			}
			cmd := exec.Command(os.Args[0], "-test.run=^TestDuplicateStorage$")
			cmd.Env = append(os.Environ(), "STACKPIER_TEST_CONTENDER="+p)
			if out, err := cmd.CombinedOutput(); err != nil {
				t.Errorf("%s", out)
			}
			var status string
			if err = db.QueryRow(`SELECT status FROM tasks WHERE id='live'`).Scan(&status); err != nil || status != "running" {
				t.Errorf("status=%s err=%v", status, err)
			}
			if _, err = os.Stat(upload); err != nil {
				t.Error(err)
			}
		})
	}
}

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
