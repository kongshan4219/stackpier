package api_test

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"path"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/kongshan4219/stackpier/internal/api"
	"github.com/kongshan4219/stackpier/internal/config"
	"github.com/kongshan4219/stackpier/internal/remote"
	"github.com/kongshan4219/stackpier/internal/server"
	"github.com/kongshan4219/stackpier/internal/store"
	"github.com/kongshan4219/stackpier/internal/systemd"
)

type systemdHost struct {
	countingRemoteExecutor
	mu             sync.Mutex
	files          map[string]string
	fail           string
	commands       []string
	blockUnit      string
	gate           chan struct{}
	noisy          bool
	stopped        bool
	transportError string
}

func (m *systemdHost) Upload(ctx context.Context, target remote.Target, name string, r io.Reader) error {
	b, err := io.ReadAll(r)
	m.mu.Lock()
	defer m.mu.Unlock()
	m.files[path.Base(name)] = string(b)
	return err
}
func (m *systemdHost) Exec(ctx context.Context, target remote.Target, cmd string) (remote.CommandResult, error) {
	m.mu.Lock()
	if m.blockUnit != "" && strings.Contains(cmd, "systemctl restart") && strings.Contains(cmd, m.blockUnit) {
		gate := m.gate
		m.mu.Unlock()
		select {
		case <-gate:
		case <-ctx.Done():
			return remote.CommandResult{}, ctx.Err()
		}
		m.mu.Lock()
	}
	defer m.mu.Unlock()
	m.commands = append(m.commands, cmd)
	if target.HostKeyFingerprint == "" && target.OnHostKeyLearned != nil {
		if err := target.OnHostKeyLearned(ctx, "SHA256:fixture"); err != nil {
			return remote.CommandResult{}, err
		}
	}
	out := ""
	switch {
	case m.transportError != "" && strings.Contains(cmd, m.transportError):
		return remote.CommandResult{}, &remote.AuthError{Message: "login s3cr3t secret-four fixture-pass " + workloadAPIKey}
	case m.fail != "" && strings.Contains(cmd, m.fail):
		return remote.CommandResult{ExitCode: 1, Stderr: "s3cr3t " + workloadAPIKey + " secret-four"}, nil
	case strings.Contains(cmd, "CAP_SYSTEMD"):
		out = "UID=0\nCAP_SYSTEMD=true\nCAP_SUDO=true"
		if target.UseSudo {
			out = "UID=1000\nCAP_SYSTEMD=true\nCAP_SUDO=true"
		}
	case strings.Contains(cmd, "sha256sum"):
		out = fmt.Sprintf("%x  artifact", sha256.Sum256([]byte(m.files["artifact"])))
	case strings.Contains(cmd, "systemctl stop"):
		m.stopped = true
	case strings.Contains(cmd, "systemctl start") || strings.Contains(cmd, "systemctl restart"):
		m.stopped = false
	case strings.Contains(cmd, "systemctl show"):
		out = "LoadState=loaded\nActiveState=active\nSubState=running"
		if m.stopped {
			out = "LoadState=loaded\nActiveState=inactive\nSubState=dead"
		}
	case m.noisy && strings.Contains(cmd, "daemon-reload"):
		out = strings.Repeat("x", 530000) + " s3cr3t secret-four fixture-pass " + workloadAPIKey + " end-of-output"
	case strings.Contains(cmd, "journalctl"):
		out = "journal: s3cr3t secret-four fixture-pass " + workloadAPIKey
	}
	return remote.CommandResult{Stdout: out}, nil
}

func setupSystemd(t *testing.T) (*workloadTestEnv, *systemdHost, *systemd.Runtime) {
	t.Helper()
	dir := t.TempDir()
	db, err := store.Open(context.Background(), filepath.Join(dir, "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	host := &systemdHost{files: map[string]string{}}
	repo := server.NewRepository(db)
	logBuf := &apiSyncBuffer{}
	logger := slog.New(slog.NewTextHandler(logBuf, nil))
	srv := server.NewService(repo, host, 30, 10, logger)
	runtime := systemd.New(db, config.Config{DataDir: dir, MasterKey: workloadAPIKey, MaxArtifactSizeBytes: 1024, ProbeTimeoutSec: 10, TaskMaxConcurrency: 2}, repo, host, logger)
	if err := runtime.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { runtime.Tasks.Stop(context.Background()) })
	handler := api.NewRouter(workloadAPIKey, logger, func(mux *http.ServeMux) { api.RegisterServerRoutes(mux, srv); api.RegisterSystemdRoutes(mux, runtime) })
	httpServer := httptest.NewServer(handler)
	t.Cleanup(httpServer.Close)
	endpoint, err := url.Parse(httpServer.URL)
	if err != nil {
		t.Fatal(err)
	}
	return &workloadTestEnv{handler: httputil.NewSingleHostReverseProxy(endpoint), db: db, logs: logBuf}, host, runtime
}

func TestSystemdHTTP(t *testing.T) {
	e, host, runtime := setupSystemd(t)
	server := e.createServer(t, "fixture", "localhost")
	if r := postArtifactWithKey(t, e.handler, workloadAPIKey, strings.Repeat("x", 1025)); r.Code != 413 || !strings.Contains(r.Body.String(), "PAYLOAD_TOO_LARGE") {
		t.Fatalf("oversize artifact: %d %s", r.Code, r.Body)
	}
	a := e.uploadArtifact(t, "binary A")
	b := e.uploadArtifact(t, "binary B")
	req := func(method, url, body string, status int) map[string]any {
		t.Helper()
		r := doJSONRequest(t, e.handler, method, url, workloadAPIKey, body)
		if r.Code != status {
			t.Fatalf("%s %s got %d %s, want %d", method, url, r.Code, r.Body, status)
		}
		var resp struct{ Data map[string]any }
		if status < 300 {
			if err := json.Unmarshal(r.Body.Bytes(), &resp); err != nil {
				t.Fatal(err)
			}
		}
		return resp.Data
	}
	patch := func(artifact, arg, env string) string {
		return fmt.Sprintf(`"spec_json":{"artifact_id":%q,"args":[%q]},"env_json":{"TOKEN":%q}`, artifact, arg, env)
	}
	w := req("POST", workloadsURL, fmt.Sprintf(`{"server_id":%q,"slug":"app","name":"app","type":"binary",%s}`, server.ID, patch(a.ID, "initial", "one")), 201)
	url := workloadsURL + "/" + w["id"].(string)
	req("PATCH", url, `{"env":{},"env_json":{"TOKEN":"conflict"}}`, 400)
	req("PATCH", url, `{"spec":{},"spec_json":{}}`, 400)
	req("PATCH", url, `{"name":"second"}`, 200)
	req("PATCH", url, "{"+patch(a.ID, "arg-three", "secret-three")+"}", 200)
	enqueue := func(url, action string) string {
		return req("POST", url+"/actions/"+action, "", 202)["task_id"].(string)
	}
	taskURL := "/api/v1/tasks/"
	wait := func(id, status string) map[string]any {
		t.Helper()
		deadline := time.Now().Add(5 * time.Second)
		for {
			v := req("GET", taskURL+id, "", 200)
			if v["status"] == status {
				return v
			}
			if v["status"] == "failed" || v["status"] == "succeeded" || time.Now().After(deadline) {
				t.Fatalf("wanted %s, task=%v", status, v)
			}
			time.Sleep(time.Millisecond)
		}
	}
	pause, resume := runtime.Tasks.Pause, runtime.Tasks.Resume
	pause()
	id := enqueue(url, "deploy")
	wait(id, "pending")
	req("POST", url+"/actions/remove", "", 409)
	req("PATCH", url, "{"+patch(b.ID, "arg-four", "secret-four")+"}", 200)
	other := req("POST", workloadsURL, fmt.Sprintf(`{"server_id":%q,"slug":"other","name":"other","type":"binary",%s}`, server.ID, patch(a.ID, "other", "other-env")), 201)
	blocked := doJSONRequest(t, e.handler, "DELETE", artifactsURL+"/"+a.ID, workloadAPIKey, "")
	if blocked.Code != 409 || !strings.Contains(blocked.Body.String(), "ARTIFACT_IN_USE") || !strings.Contains(blocked.Body.String(), w["id"].(string)) || !strings.Contains(blocked.Body.String(), other["id"].(string)) {
		t.Fatalf("delete queued artifact: %d %s", blocked.Code, blocked.Body)
	}
	req("DELETE", workloadsURL+"/"+other["id"].(string), "", 200)
	blocked = doJSONRequest(t, e.handler, "DELETE", artifactsURL+"/"+a.ID, workloadAPIKey, "")
	if blocked.Code != 409 || !strings.Contains(blocked.Body.String(), "ARTIFACT_IN_USE") {
		t.Fatalf("active snapshot alone did not protect A: %s", blocked.Body)
	}
	resume()
	wait(id, "succeeded")
	assertRevision := func(deployed float64, pending bool) {
		t.Helper()
		v := req("GET", url, "", 200)
		if v["config_revision"] != float64(4) || v["deployed_revision"] != deployed || v["has_pending_changes"] != pending || v["env_json"] == nil || v["spec_json"] == nil {
			t.Fatalf("workload=%v", v)
		}
	}
	assertRevision(3, true)
	host.mu.Lock()
	uploaded := host.files["artifact"] == "binary A" && strings.Contains(host.files["unit.service"], "arg-three") && strings.Contains(host.files["env"], "secret-three")
	host.mu.Unlock()
	if req("GET", "/api/v1/servers/"+server.ID, "", 200)["host_key_fingerprint"] != "SHA256:fixture" {
		t.Fatal("first-use host key missing")
	}
	if !uploaded {
		t.Fatal("remote uploads did not contain revision 3")
	}
	req("DELETE", artifactsURL+"/"+a.ID, "", 200)
	setFailure := func(s string) { host.mu.Lock(); host.fail = s; host.mu.Unlock() }
	req("PATCH", "/api/v1/servers/"+server.ID, `{"use_sudo":true,"username":"deployer"}`, 200)
	if _, err := e.db.Exec(`UPDATE servers SET ssh_passphrase='fixture-pass' WHERE id=?`, server.ID); err != nil {
		t.Fatal(err)
	}
	host.mu.Lock()
	host.transportError = "sha256sum"
	host.mu.Unlock()
	failed := wait(enqueue(url, "deploy"), "failed")
	if failed["error_code"] != "SSH_AUTH_FAILED" || !strings.Contains(failed["error_message"].(string), "[REDACTED]") {
		t.Fatalf("failed task error=%v", failed["error_code"])
	}
	for _, secret := range []string{"s3cr3t", workloadAPIKey, "secret-four", "fixture-pass"} {
		if strings.Contains(fmt.Sprint(failed), secret) {
			t.Fatal("task leaked secret")
		}
	}
	assertRevision(3, true)
	host.mu.Lock()
	host.transportError = ""
	host.noisy = true
	host.mu.Unlock()
	done := wait(enqueue(url, "deploy"), "succeeded")
	out := done["output"].(string)
	if len(out) > 512*1024 || !strings.Contains(out, "end-of-output") || done["started_at"] == nil || done["finished_at"] == nil {
		t.Fatal("task output tail or timestamps missing")
	}
	for _, secret := range []string{workloadAPIKey, "secret-four", "s3cr3t", "fixture-pass"} {
		if strings.Contains(out, secret) {
			t.Fatal("unredacted output")
		}
	}
	host.mu.Lock()
	commands := strings.Join(host.commands, "\n")
	host.noisy = false
	remoteB := host.files["artifact"] == "binary B" && strings.Contains(host.files["unit.service"], "arg-four") && !strings.Contains(host.files["unit.service"], "secret-four") && strings.Contains(host.files["env"], "secret-four")
	host.mu.Unlock()
	if !remoteB || !strings.Contains(commands, "sudo -n install -m 0600") || strings.Count(commands, "rm -rf -- '/tmp/stackpier-stage-") < 3 {
		t.Fatalf("revision 4 upload, sudo mode or cleanup missing: %s", commands)
	}
	assertRevision(4, false)
	service := req("POST", workloadsURL, fmt.Sprintf(`{"server_id":%q,"slug":"svc","name":"svc","type":"systemd_service","spec":{"exec_start":"/bin/true"},"env":{"TOKEN":"secret-four"}}`, server.ID), 201)
	svcURL := workloadsURL + "/" + service["id"].(string)
	req("POST", svcURL+"/actions/start", "", 400)
	host.mu.Lock()
	host.gate = make(chan struct{})
	host.blockUnit = "stackpier-app.service"
	gate := host.gate
	host.mu.Unlock()
	release := sync.OnceFunc(func() { close(gate) })
	defer release()
	running := enqueue(url, "restart")
	wait(running, "running")
	busy := doJSONRequest(t, e.handler, "POST", url+"/actions/stop", workloadAPIKey, "")
	if busy.Code != 409 || !strings.Contains(busy.Body.String(), running) || !strings.Contains(busy.Body.String(), "WORKLOAD_BUSY") {
		t.Fatalf("busy: %s", busy.Body)
	}
	wait(enqueue(svcURL, "deploy"), "succeeded")
	list := doJSONRequest(t, e.handler, "GET", "/api/v1/tasks?status=running", workloadAPIKey, "")
	if list.Code != 200 || !strings.Contains(list.Body.String(), running) {
		t.Fatalf("concurrent running task absent: %s", list.Body)
	}
	release()
	wait(running, "succeeded")
	for _, u := range []string{url, svcURL} {
		for _, action := range []string{"stop", "start", "restart"} {
			wait(enqueue(u, action), "succeeded")
			expected := "running"
			if action == "stop" {
				expected = "stopped"
			}
			if got := req("GET", u, "", 200)["observed_state"]; got != expected {
				t.Fatalf("after %s state=%v", action, got)
			}
		}
		req("POST", u+"/actions/trigger", "", 400)
		req("POST", u+"/sync", "", 200)
		for _, q := range []string{"0", "", "2001", "bad", "2&lines=3"} {
			req("GET", u+"/logs?lines="+q, "", 400)
		}
		req("GET", u+"/logs?lines=2000", "", 200)
		logs := req("GET", u+"/logs", "", 200)
		if logs["lines"] != float64(200) || strings.Contains(fmt.Sprint(logs), "secret-four") || strings.Contains(fmt.Sprint(logs), "fixture-pass") || strings.Contains(fmt.Sprint(logs), workloadAPIKey) || strings.Contains(fmt.Sprint(logs), "s3cr3t") || !strings.Contains(fmt.Sprint(logs), "journal") {
			t.Fatalf("logs=%v", logs)
		}
		for method, suffix := range map[string]string{"POST": "/sync", "GET": "/logs"} {
			host.mu.Lock()
			host.transportError = "journalctl"
			if method == "POST" {
				host.transportError = "systemctl show"
			}
			host.mu.Unlock()
			r := doJSONRequest(t, e.handler, method, u+suffix, workloadAPIKey, "")
			if r.Code != 502 || !strings.Contains(r.Body.String(), "SSH_AUTH_FAILED") {
				t.Fatalf("%s %s", suffix, r.Body)
			}
			for _, v := range []string{workloadAPIKey, "fixture-pass", "secret-four", "s3cr3t"} {
				if strings.Contains(r.Body.String(), v) {
					t.Fatal("operation error leaked a secret")
				}
			}
		}
		host.mu.Lock()
		host.transportError = ""
		host.mu.Unlock()
		req("DELETE", u, "", 409)
		setFailure("disable --now")
		wait(enqueue(u, "remove"), "failed")
		req("GET", u, "", 200)
		setFailure("")
		history := wait(enqueue(u, "remove"), "succeeded")
		slug, name := "app", "second"
		if u == svcURL {
			slug, name = "svc", "svc"
		}
		payload := history["payload_json"].(map[string]any)
		if history["workload_id"] != nil || payload["workload_slug"] != slug || payload["workload_name"] != name || history["payload"].(map[string]any)["workload_name"] != name {
			t.Fatalf("history=%v", history)
		}
		req("GET", u, "", 404)
	}
	for _, v := range []string{workloadAPIKey, "fixture-pass", "secret-four", "secret-three", "s3cr3t"} {
		if strings.Contains(e.logs.String(), v) {
			t.Fatal("runtime log leaked a secret")
		}
	}
	for _, route := range []struct{ method, path string }{{"GET", url + "/logs"}, {"POST", url + "/sync"}, {"POST", url + "/actions/deploy"}, {"GET", taskURL + id}, {"GET", workloadsURL}, {"GET", artifactsURL}} {
		r := doJSONRequest(t, e.handler, route.method, route.path, "", "")
		if r.Code != 401 {
			t.Fatalf("auth %s=%d", route.path, r.Code)
		}
	}
}

func TestSystemdRefreshOnCompletion(t *testing.T) {
	e, host, runtime := setupSystemd(t)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { defer close(done); runtime.RunRefresh(ctx) }()
	defer func() { cancel(); <-done }()
	s := e.createServer(t, "fixture", "localhost")
	create := func(slug string) string {
		r := doJSONRequest(t, e.handler, "POST", workloadsURL, workloadAPIKey, fmt.Sprintf(`{"server_id":%q,"type":"systemd_service","slug":%q,"name":%q,"spec":{"exec_start":"/bin/true"}}`, s.ID, slug, slug))
		return workloadsURL + "/" + decodeWorkloadData(t, r, 201).ID
	}
	witness := create("witness")
	subject := create("subject")
	r := doJSONRequest(t, e.handler, "POST", subject+"/actions/deploy", workloadAPIKey, "")
	if r.Code != 202 {
		t.Fatalf("action: %s", r.Body)
	}
	deadline := time.Now().Add(3 * time.Second)
	for {
		v := decodeWorkloadData(t, doJSONRequest(t, e.handler, "GET", witness, workloadAPIKey, ""), 200)
		if v.LastSyncedAt != nil && v.ObservedState == "running" {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("completion did not refresh witness workload")
		}
		time.Sleep(5 * time.Millisecond)
	}
	cancel()
	<-done
	if _, err := e.db.Exec(`UPDATE servers SET status='offline'`); err != nil {
		t.Fatal(err)
	}
	host.mu.Lock()
	before := len(host.commands)
	host.mu.Unlock()
	v := decodeWorkloadData(t, doJSONRequest(t, e.handler, "POST", witness+"/sync", workloadAPIKey, ""), 200)
	host.mu.Lock()
	defer host.mu.Unlock()
	if v.ObservedState != "server_offline" || len(host.commands) != before {
		t.Fatal("offline sync called remote or lost offline state")
	}
}

func TestSystemdNamespaceRejection(t *testing.T) {
	e, host, _ := setupSystemd(t)
	s := e.createServer(t, "fixture", "localhost")
	r := doJSONRequest(t, e.handler, "POST", workloadsURL, workloadAPIKey, fmt.Sprintf(`{"server_id":%q,"slug":"svc","name":"svc","type":"systemd_service","spec":{"exec_start":"/bin/true"}}`, s.ID))
	w := decodeWorkloadData(t, r, 201)
	if _, err := e.db.Exec(`UPDATE servers SET managed_root='/' WHERE id=?`, s.ID); err != nil {
		t.Fatal(err)
	}
	u := workloadsURL + "/" + w.ID
	r = doJSONRequest(t, e.handler, "POST", u+"/actions/remove", workloadAPIKey, "")
	var accepted struct{ Data struct{ ID string } }
	if err := json.Unmarshal(r.Body.Bytes(), &accepted); r.Code != 202 || err != nil {
		t.Fatalf("admission: %s", r.Body)
	}
	deadline := time.Now().Add(3 * time.Second)
	for {
		r = doJSONRequest(t, e.handler, "GET", "/api/v1/tasks/"+accepted.Data.ID, workloadAPIKey, "")
		if strings.Contains(r.Body.String(), `"error_code":"VALIDATION_ERROR"`) {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("invalid namespace task: %s", r.Body)
		}
		time.Sleep(time.Millisecond)
	}
	decodeWorkloadData(t, doJSONRequest(t, e.handler, "GET", u, workloadAPIKey, ""), 200)
	host.mu.Lock()
	defer host.mu.Unlock()
	if len(host.commands) != 0 || len(host.files) != 0 {
		t.Fatal("invalid namespace reached remote")
	}
}

func TestSystemdActionRoute(t *testing.T) {
	e, _, _ := setupSystemd(t)
	rec := doJSONRequest(t, e.handler, "POST", workloadsURL+"/missing/actions/deploy", workloadAPIKey, "")
	if rec.Code != 404 || !strings.Contains(rec.Body.String(), "workload") {
		t.Fatalf("action route: %d %s", rec.Code, rec.Body)
	}
}
