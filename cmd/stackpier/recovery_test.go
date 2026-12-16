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

	"github.com/kongshan4219/stackpier/internal/artifact"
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

func TestRunVerifiesCompleteRestoredDatabase(t *testing.T) {
	configPath := filepath.Join(t.TempDir(), "config.json")
	cfg, _, err := config.LoadOrCreate(configPath)
	if err != nil {
		t.Fatal(err)
	}
	if err = os.MkdirAll(filepath.Join(cfg.ArtifactDir, "demo"), 0700); err != nil {
		t.Fatal(err)
	}
	db, err := store.Open(t.Context(), cfg.DBPath)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	startAndStop := func() {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		_, exited := startRunForTest(t, ctx, runOptions{configPath: configPath, listenAddrOverride: "127.0.0.1:0"}, nil)
		cancel()
		if err := waitRunExit(t, exited); err != nil {
			t.Fatal(err)
		}
	}
	startAndStop()
	backup := filepath.Join(t.TempDir(), "backup.db")
	if _, err = db.Exec("VACUUM INTO ?", backup); err != nil {
		t.Fatal(err)
	}
	if err = db.Close(); err != nil {
		t.Fatal(err)
	}
	if err = os.Rename(backup, cfg.DBPath); err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(filepath.Join(cfg.DataDir, ".stackpier-restored"), []byte("fixture"), 0600); err != nil {
		t.Fatal(err)
	}
	startAndStop()
	db, err = store.Open(t.Context(), cfg.DBPath)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	var verified bool
	if err = db.QueryRow("SELECT deployment_relations_verified FROM project_templates WHERE template_name='demo'").Scan(&verified); err != nil || !verified {
		t.Fatalf("complete recovered database still restricted: %v %v", verified, err)
	}
}

func TestRunRecoversTasksAndPreservesLegacyFiles(t *testing.T) {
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
	if err = os.WriteFile(filepath.Join(cfg.DataDir, ".stackpier-restored"), []byte("fixture"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err = db.Exec("INSERT INTO project_templates(template_name,template_id) VALUES('example','e32f12ba-348a-40dd-a21a-b9a26d871e59')"); err != nil {
		t.Fatal(err)
	}
	for i, status := range []string{"pending", "running"} {
		id := fmt.Sprint(i)
		_, err = db.Exec(`INSERT INTO workloads(id,template_id,server_id,slug,name,type,spec_json,desired_state,observed_state,created_at,updated_at) VALUES(?,'e32f12ba-348a-40dd-a21a-b9a26d871e59','s',?,'fixture','systemd_service','{}','running','deploying',?,?)`, id, "w"+id, now, now)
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
	var verified bool
	if e := db.QueryRow("SELECT deployment_relations_verified FROM project_templates WHERE template_name='example'").Scan(&verified); e != nil || verified {
		t.Fatalf("restored history is trusted: %v %v", verified, e)
	}
	code, _, body := doHTTPRequest(t, client, "GET", "http://"+addr+"/api/v1/workloads/0", cfg.MasterKey)
	if code != 200 || !strings.Contains(string(body), `"template_name":"example"`) || strings.Contains(string(body), "data_mappings") {
		t.Fatalf("unexpected project response %d %s", code, body)
	}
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
	if content, err := os.ReadFile(orphan); err != nil || string(content) != "partial" {
		t.Fatalf("orphan stat=%v", err)
	}
}

func TestSnapshotVsTemplateRename(t *testing.T) {
	for _, rename := range []bool{false, true} {
		t.Run(fmt.Sprintf("rename_%v", rename), func(t *testing.T) {
			check := func(e error) {
				t.Helper()
				if e != nil {
					t.Fatal(e)
				}
			}
			cfgfile := filepath.Join(t.TempDir(), "config.json")
			cfg, _, err := config.LoadOrCreate(cfgfile)
			check(err)
			demo := filepath.Join(cfg.ArtifactDir, "demo")
			check(os.MkdirAll(demo, 0700))
			check(os.WriteFile(filepath.Join(demo, "app"), []byte("v1"), 0600))
			session := func(action func(string)) {
				ctx, cancel := context.WithCancel(t.Context())
				addr, exited := startRunForTest(t, ctx, runOptions{configPath: cfgfile, listenAddrOverride: "127.0.0.1:0"}, nil)
				defer func() { cancel(); check(waitRunExit(t, exited)) }()
				action("http://" + addr + "/api/v1/project-templates")
			}
			client := &http.Client{Timeout: 5 * time.Second}
			call := func(method, url, req string) []byte {
				n, _, b := doHTTPJSONRequest(t, client, method, url, cfg.MasterKey, req)
				if n/100 != 2 {
					t.Fatalf("%d %s", n, b)
				}
				return b
			}
			list := func(url string) []artifact.Project {
				var v struct{ Data []artifact.Project }
				check(json.Unmarshal(call("GET", url, ""), &v))
				return v.Data
			}
			id := ""
			session(func(url string) {
				call("POST", url+"/demo/scan", "")
				for i := 0; i < 200; i++ {
					x := list(url)
					if len(x) == 1 && x[0].Latest != nil {
						id = x[0].ID
						break
					}
					time.Sleep(15 * time.Millisecond)
				}
				if id == "" {
					t.Fatal("no registered version")
				}
			})
			bkp := filepath.Join(filepath.Dir(cfg.DBPath), "prior.db")
			db, err := store.Open(t.Context(), cfg.DBPath)
			check(err)
			_, err = db.Exec("VACUUM INTO ?", bkp)
			check(err)
			check(db.Close())
			session(func(url string) {
				if rename {
					call("PATCH", url+"/demo", fmt.Sprintf("{\"template_id\":%q,\"template_name\":\"orders\"}", id))
				}
				x := list(url)
				if len(x) != 1 || x[0].ID != id || x[0].Missing || x[0].Problem != "" {
					t.Fatal(x)
				}
			})
			check(os.Rename(bkp, cfg.DBPath))
			check(os.WriteFile(filepath.Join(cfg.DataDir, ".stackpier-restored"), []byte("fixture"), 0600))
			for i := 0; i < 2; i++ {
				session(func(url string) {
					x := list(url)
					for _, p := range x {
						t.Logf("boot=%d name=%s originalID=%v missing=%v problem=%q verified=%v", i+1, p.Name, p.ID == id, p.Missing, p.Problem, p.Verified)
					}
					if len(x) != 1 || x[0].ID != id || x[0].Missing || x[0].Problem != "" || x[0].Latest == nil || !x[0].Verified || rename && x[0].Name != "orders" {
						t.Errorf("expected one usable template with the original UUID after restore")
					}
				})
			}
		})
	}
}

func TestCrossVersionInstallDefersDirectoryMove(t *testing.T) {
	for _, restored := range []bool{false, true} {
		t.Run(fmt.Sprintf("restore_%t", restored), func(t *testing.T) {
			checkDeferredMigration(t, restored)
		})
	}
}

func checkDeferredMigration(t *testing.T, restored bool) {
	dir := t.TempDir()
	configPath := filepath.Join(dir, "config.json")
	cfg, _, err := config.LoadOrCreate(configPath)
	if err != nil {
		t.Fatal(err)
	}
	old := filepath.Join(cfg.ArtifactDir, "orders")
	if err = os.MkdirAll(old, 0700); err != nil {
		t.Fatal(err)
	}
	pending := filepath.Join(dir, ".pending-upgrade")
	if restored {
		if err = os.MkdirAll(cfg.DataDir, 0700); err != nil {
			t.Fatal(err)
		}
		if err = os.WriteFile(filepath.Join(cfg.DataDir, ".stackpier-restored"), []byte("fixture"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	if err = os.WriteFile(pending, []byte("backup-v0.5.0-01234567\nboot\nupdater\n"), 0600); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	addr, exit := startRunForTest(t, ctx, runOptions{configPath: configPath, listenAddrOverride: "127.0.0.1:0"}, nil)
	defer func() {
		cancel()
		if e := waitRunExit(t, exit); e != nil {
			t.Error(e)
		}
	}()
	if _, err = os.Stat(old); err != nil {
		t.Fatalf("old installation could no longer recover: %v", err)
	}
	client := &http.Client{Timeout: time.Second}
	url := "http://" + addr + "/api/v1/"
	if code, _, _ := doHTTPRequest(t, client, "GET", url+"health", cfg.MasterKey); code != 200 {
		t.Fatal(code)
	}
	if code, _, _ := doHTTPRequest(t, client, "GET", url+"project-templates", cfg.MasterKey); code != 503 {
		t.Fatal(code)
	}
	if code, _, _ := doHTTPRequest(t, client, "GET", url+"certificate-settings", cfg.MasterKey); code != 503 {
		t.Fatal(code)
	}
	for _, name := range []string{"cert", ".certificate.key"} {
		if _, e := os.Lstat(filepath.Join(cfg.DataDir, name)); !os.IsNotExist(e) {
			t.Fatalf("installer probe initialized %s: %v", name, e)
		}
	}
	if err = os.Remove(pending); err != nil {
		t.Fatal(err)
	}
	for range 120 {
		code, _, data := doHTTPRequest(t, client, "GET", url+"project-templates", cfg.MasterKey)
		if code == 200 {
			var v struct{ Data []artifact.Project }
			if json.Unmarshal(data, &v) != nil || len(v.Data) != 1 || v.Data[0].Name != "orders" || v.Data[0].ID == "" {
				t.Fatal(string(data))
			}
			if _, err = os.Stat(filepath.Join(cfg.ArtifactDir, v.Data[0].ID, ".history", "template.json")); err != nil {
				t.Fatal(err)
			}
			return
		}
		time.Sleep(25 * time.Millisecond)
	}
	t.Fatal("did not finish directory migration")
}
