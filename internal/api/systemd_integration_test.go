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
	"regexp"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/kongshan4219/stackpier/internal/api"
	"github.com/kongshan4219/stackpier/internal/apperr"
	"github.com/kongshan4219/stackpier/internal/config"
	"github.com/kongshan4219/stackpier/internal/remote"
	"github.com/kongshan4219/stackpier/internal/server"
	"github.com/kongshan4219/stackpier/internal/store"
	"github.com/kongshan4219/stackpier/internal/systemd"
)

var fixtureUnit = regexp.MustCompile(`stackpier-[a-z0-9-]+\.service`)

type systemdHost struct {
	countingRemoteExecutor
	mu              sync.Mutex
	files           map[string]string
	installed       map[string]bool
	echo            string
	fail            string
	commands        []string
	blockUnit       string
	gate            chan struct{}
	entered         chan struct{}
	noisy           bool
	stopped         bool
	transportError  string
	beforeShow      func(context.Context) (remote.CommandResult, error)
	missingDeadline bool
}

func (m *systemdHost) Upload(ctx context.Context, target remote.Target, name string, r io.Reader) error {
	b, err := io.ReadAll(r)
	m.mu.Lock()
	defer m.mu.Unlock()
	_, bounded := ctx.Deadline()
	m.missingDeadline = m.missingDeadline || !bounded
	m.files[name] = string(b)
	return err
}
func (m *systemdHost) Exec(ctx context.Context, target remote.Target, cmd string) (remote.CommandResult, error) {
	m.mu.Lock()
	if m.beforeShow != nil && strings.Contains(cmd, "-p ActiveState") {
		f := m.beforeShow
		m.beforeShow = nil
		m.mu.Unlock()
		return f(ctx)
	}
	if m.blockUnit != "" && strings.Contains(cmd, "systemctl restart") && strings.Contains(cmd, m.blockUnit) {
		gate := m.gate
		if m.entered != nil {
			close(m.entered)
			m.entered = nil
		}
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
	unit := fixtureUnit.FindString(cmd)
	key := target.ServerID + "/" + unit
	switch {
	case m.transportError != "" && strings.Contains(cmd, m.transportError):
		return remote.CommandResult{}, &remote.AuthError{Message: "login s3cr3t secret-four fixture-pass " + workloadAPIKey}
	case m.fail != "" && strings.Contains(cmd, m.fail):
		return remote.CommandResult{ExitCode: 1, Stderr: "s3cr3t " + workloadAPIKey + " secret-four " + m.echo}, nil
	case strings.Contains(cmd, "STACKPIER_CHECK_DIR_ABSENT"):
		out = "STACKPIER_DIR_ABSENT"
	case strings.Contains(cmd, "STACKPIER_CHECK_DIR_EMPTY"):
		out = "STACKPIER_DIR_EMPTY"
	case strings.Contains(cmd, "CAP_SYSTEMD"):
		out = "UID=0\nCAP_SYSTEMD=true\nCAP_SUDO=true"
		if target.UseSudo {
			out = "UID=1000\nCAP_SYSTEMD=true\nCAP_SUDO=true"
		}
	case strings.Contains(cmd, "sha256sum"):
		name := strings.Trim(strings.TrimSpace(strings.Split(cmd, "sha256sum -- ")[1]), "'")
		out = fmt.Sprintf("%x  artifact", sha256.Sum256([]byte(m.files[name])))
	case unit != "" && strings.Contains(cmd, "install -m 0644"):
		m.installed[key] = true
	case unit != "" && strings.Contains(cmd, "rm -f --") && strings.Contains(cmd, "/etc/systemd/system/"):
		delete(m.installed, key)
	case strings.Contains(cmd, "systemctl stop"):
		m.stopped = true
		out = m.echo
	case strings.Contains(cmd, "systemctl start") || strings.Contains(cmd, "systemctl restart"):
		m.stopped = false
	case strings.Contains(cmd, "-p FragmentPath"):
		if !m.installed[key] {
			return remote.CommandResult{ExitCode: 4, Stdout: "Id=" + unit + "\nFragmentPath=\nLoadState=not-found"}, nil
		}
		out = "Id=" + unit + "\nFragmentPath=/etc/systemd/system/" + unit + "\nLoadState=loaded"
		if strings.Contains(cmd, "-p ActiveState") {
			if m.stopped {
				out += "\nActiveState=inactive\nSubState=dead"
			} else {
				out += "\nActiveState=active\nSubState=running"
			}
		}
	case strings.Contains(cmd, "systemctl show"):
		out = "LoadState=loaded\nActiveState=active\nSubState=running"
		if m.stopped {
			out = "LoadState=loaded\nActiveState=inactive\nSubState=dead"
		}
	case m.noisy && strings.Contains(cmd, "daemon-reload"):
		out = strings.Repeat("x", 530000) + " s3cr3t secret-four fixture-pass " + workloadAPIKey + " end-of-output"
	case strings.Contains(cmd, "journalctl"):
		out = "journal: s3cr3t secret-four fixture-pass " + workloadAPIKey + " " + m.echo
		if strings.Contains(cmd, "stackpier-app.service") {
			out += " secret-three"
		}
	}
	return remote.CommandResult{Stdout: out}, nil
}

func (m *systemdHost) checkUpload(t *testing.T, id, artifact, arg, token string) {
	t.Helper()
	m.mu.Lock()
	defer m.mu.Unlock()
	files := map[string]string{}
	for name, content := range m.files {
		if strings.HasPrefix(name, "/tmp/stackpier-stage-"+id+"-") {
			files[path.Base(name)] = content
		}
	}
	var args []string
	for _, line := range strings.Split(files["unit.service"], "\n") {
		if value, ok := strings.CutPrefix(line, "ExecStart="); ok {
			for value = strings.TrimSpace(value); value != ""; value = strings.TrimSpace(value) {
				var token string
				if strings.HasPrefix(value, `"`) {
					quoted, err := strconv.QuotedPrefix(value)
					if err != nil {
						t.Fatal("invalid quoted ExecStart argument")
					}
					token, err = strconv.Unquote(quoted)
					if err != nil {
						t.Fatal(err)
					}
					value = value[len(quoted):]
				} else {
					token, value, _ = strings.Cut(value, " ")
				}
				args = append(args, token)
			}
		}
	}
	env := map[string]string{}
	for _, line := range strings.Split(files["env"], "\n") {
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		key, raw, ok := strings.Cut(line, "=")
		v, err := strconv.Unquote(raw)
		if !ok || err != nil {
			t.Fatal("invalid environment assignment")
		}
		env[key] = v
	}
	if files["artifact"] != artifact || len(args) != 2 || args[0] != "/opt/stackpier/workloads/app/current" || args[1] != arg || len(env) != 1 || env["TOKEN"] != token || strings.Contains(files["unit.service"], token) {
		t.Errorf("task %s upload mismatch", id)
	}
	if m.missingDeadline {
		t.Errorf("upload missing deadline")
	}
}

func setupSystemd(t *testing.T) (*workloadTestEnv, *systemdHost, *systemd.Runtime) {
	t.Helper()
	dir := t.TempDir()
	db, err := store.OpenM5Fixture(context.Background(), filepath.Join(dir, "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	host := &systemdHost{files: map[string]string{}, installed: map[string]bool{}}
	repo := server.NewRepository(db)
	logBuf := &apiSyncBuffer{}
	logger := slog.New(slog.NewTextHandler(logBuf, nil))
	srv := server.NewService(repo, host, 30, 10, logger)
	runtime := systemd.NewM5Fixture(db, config.Config{DataDir: dir, MasterKey: workloadAPIKey, MaxArtifactSizeBytes: 1024, ProbeTimeoutSec: 10, TaskMaxConcurrency: 2}, repo, host, logger)
	if err := runtime.StartM5Fixture(context.Background()); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { runtime.Tasks.Stop(context.Background()) })
	handler := api.NewRouter(workloadAPIKey, logger, func(mux *http.ServeMux) {
		api.RegisterServerRoutes(mux, srv)
		api.RegisterM5FixtureRoutes(mux, runtime)
	})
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
	req("PATCH", "/api/v1/servers/"+server.ID, `{"port":2222}`, 409)
	req("POST", url+"/actions/remove", "", 409)
	req("PATCH", url, "{"+patch(b.ID, "arg four", "secret-four")+"}", 200)
	activeLogs := req("GET", url+"/logs", "", 200)
	if strings.Contains(fmt.Sprint(activeLogs), "secret-three") {
		t.Error("active snapshot journal leaked environment")
	}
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
	host.checkUpload(t, id, "binary A", "arg-three", "secret-three")
	if req("GET", "/api/v1/servers/"+server.ID, "", 200)["host_key_fingerprint"] != "SHA256:fixture" {
		t.Fatal("first-use host key missing")
	}
	checkDestination := func() {
		for _, body := range []string{`{"host":"other.example"}`, `{"port":2222}`, `{"managed_root":"/srv/new"}`} {
			req("PATCH", "/api/v1/servers/"+server.ID, body, 409)
		}
	}
	checkDestination()
	req("DELETE", artifactsURL+"/"+a.ID, "", 200)
	setFailure := func(s string) { host.mu.Lock(); host.fail = s; host.mu.Unlock() }
	req("PATCH", "/api/v1/servers/"+server.ID, `{"use_sudo":true,"username":"deployer"}`, 400)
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
	retry := enqueue(url, "deploy")
	done := wait(retry, "succeeded")
	host.checkUpload(t, retry, "binary B", "arg four", "secret-four")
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

	host.mu.Unlock()
	if !strings.Contains(commands, "install -m 0600") || strings.Contains(commands, "sudo -n ") || strings.Count(commands, "rm -rf -- '/tmp/stackpier-stage-") < 3 {
		t.Fatalf("revision 4 upload, sudo mode or cleanup missing: %s", commands)
	}
	assertRevision(4, false)
	if strings.Contains(fmt.Sprint(req("GET", url+"/logs", "", 200)), "secret-three") {
		t.Error("rotated secret in journal")
	}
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

func TestSystemdRemovePreservesServiceWhenDependencyIsMissing(t *testing.T) {
	e := setupM4APIEnv(t)
	srv := e.createServer(t, "fixture", "localhost", "root", false)
	w := e.createWorkload(t, fmt.Sprintf(`{"server_id":%q,"slug":"app","name":"app","type":"systemd_service","spec":{"exec_start":"/bin/true"}}`, srv.ID))
	run := func(action, status string) {
		t.Helper()
		job := e.enqueueAction(t, w.ID, action, "")
		e.waitTask(t, job.ID, status)
	}
	run("deploy", "succeeded")

	e.host.setFailure("systemctl disable --now -- 'stackpier-app.service'", "Failed to stop stackpier-app.service: Unit dependency.service not loaded.")
	run("remove", "failed")
	e.getWorkload(t, w.ID)
	for _, name := range []string{"/etc/systemd/system/stackpier-app.service", "/opt/stackpier/workloads/app/.env"} {
		if _, ok := e.host.installedFile(srv.ID, name); !ok {
			t.Fatalf("failed remove deleted %s", name)
		}
	}

	e.host.setFailure("", "")
	run("remove", "succeeded")
	if rec := doJSONRequest(t, e.handler, http.MethodGet, workloadsURL+"/"+w.ID, m4TestMasterKey, ""); rec.Code != http.StatusNotFound {
		t.Fatalf("GET workload after retry = %d, want 404", rec.Code)
	}
}

func TestPartialDeploymentAndRecreatedJournal(t *testing.T) {
	for _, force := range []bool{false, true} {
		t.Run(fmt.Sprintf("force=%t", force), func(t *testing.T) {
			e, host, r := setupSystemd(t)
			s := e.createServer(t, "partial", "localhost")
			create := func(serverID, token string) string {
				return decodeWorkloadData(t, doJSONRequest(t, e.handler, "POST", workloadsURL, workloadAPIKey, fmt.Sprintf(`{"server_id":%q,"slug":"again","name":"again","type":"systemd_service","spec":{"exec_start":"/bin/true"},"env":{"TOKEN":%q}}`, serverID, token)), 201).ID
			}
			old := create(s.ID, "journal-fixture-old")
			action := func(action, status string) {
				t.Helper()
				job, err := r.Operations.Enqueue(t.Context(), old, action, nil)
				if err != nil {
					t.Fatal(err)
				}
				deadline := time.Now().Add(5 * time.Second)
				for {
					v, err := r.Tasks.Get(t.Context(), job.ID)
					if err != nil {
						t.Fatal(err)
					}
					if v.Status == status {
						return
					}
					if v.Status == "failed" || v.Status == "succeeded" || time.Now().After(deadline) {
						t.Fatalf("%s status=%s", action, v.Status)
					}
					time.Sleep(time.Millisecond)
				}
			}
			fail := func(cmd string) { host.mu.Lock(); host.fail = cmd; host.mu.Unlock() }
			fail("daemon-reload")
			action("deploy", "failed")
			fail("disable --now")
			action("remove", "failed")
			fail("")
			w, err := r.Workloads.Get(t.Context(), old)
			if err != nil || w.DeployedRevision != 0 {
				t.Fatalf("revision=%d err=%v", w.DeployedRevision, err)
			}
			patch := func(port int) int {
				return doJSONRequest(t, e.handler, "PATCH", "/api/v1/servers/"+s.ID, workloadAPIKey, fmt.Sprintf(`{"port":%d}`, port)).Code
			}
			if code := patch(2222); code != 409 {
				t.Errorf("partial deploy destination patch=%d", code)
			}
			url := workloadsURL + "/" + old
			if force {
				if code := doJSONRequest(t, e.handler, "DELETE", url+"?force_local=true", workloadAPIKey, "").Code; code != 200 {
					t.Fatal(code)
				}
			} else {
				if code := doJSONRequest(t, e.handler, "DELETE", url, workloadAPIKey, "").Code; code != 409 {
					t.Fatalf("direct delete=%d", code)
				}
				action("remove", "succeeded")
			}
			if code := patch(2222); code != 200 {
				t.Fatal(code)
			}
			host.mu.Lock()
			host.echo = "journal-fixture-old"
			host.mu.Unlock()
			other := e.createServer(t, "other", "example.org")
			for _, sid := range []string{s.ID, other.ID} {
				id := create(sid, "new-token")
				logs, err := r.Operations.Logs(t.Context(), id, 10)
				if err != nil || strings.Contains(logs, "journal-fixture-old") != (sid != s.ID) {
					t.Errorf("wrong journal redaction for server %s err=%v", sid, err)
				}
			}
		})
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
	host.mu.Lock()
	host.installed[s.ID+"/stackpier-witness.service"] = true
	host.mu.Unlock()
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

func TestDraftSaveSSHFailureAndFirstUseTrust(t *testing.T) {
	e, host, _ := setupSystemd(t)
	srv := e.createServer(t, "fixture", "localhost")
	body := fmt.Sprintf(`{"server_id":%q,"slug":"draft","name":"Draft","type":"systemd_service","spec":{"exec_start":"/bin/true"}}`, srv.ID)
	failCheck := func(fail bool) {
		host.mu.Lock()
		defer host.mu.Unlock()
		host.transportError = ""
		if fail {
			host.transportError = "STACKPIER_CHECK_DIR_ABSENT"
		}
	}
	assertAuthFailure := func(rec *httptest.ResponseRecorder) {
		t.Helper()
		decodeAPIError(t, rec, http.StatusBadGateway, apperr.CodeSSHAuthFailed)
		if strings.Contains(rec.Body.String(), workloadAPIKey) || strings.Contains(rec.Body.String(), "s3cr3t") {
			t.Fatal("draft check exposed credentials")
		}
	}
	failCheck(true)
	assertAuthFailure(doJSONRequest(t, e.handler, http.MethodPost, workloadsURL, workloadAPIKey, body))
	var fingerprint string
	if err := e.db.QueryRow(`SELECT host_key_fingerprint FROM servers WHERE id=?`, srv.ID).Scan(&fingerprint); err != nil || fingerprint != "SHA256:fixture" {
		t.Fatalf("first-use fingerprint = %q, error = %v", fingerprint, err)
	}
	failCheck(false)
	w := decodeWorkloadData(t, doJSONRequest(t, e.handler, http.MethodPost, workloadsURL, workloadAPIKey, body), http.StatusCreated)
	failCheck(true)
	assertAuthFailure(doJSONRequest(t, e.handler, http.MethodPatch, workloadsURL+"/"+w.ID, workloadAPIKey, `{"name":"changed"}`))
	got := decodeWorkloadData(t, doJSONRequest(t, e.handler, http.MethodGet, workloadsURL+"/"+w.ID, workloadAPIKey, ""), http.StatusOK)
	if got.Name != w.Name || got.ConfigRevision != w.ConfigRevision {
		t.Fatalf("draft after SSH failure = %+v", got)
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
	if len(host.commands) != 1 || !strings.Contains(host.commands[0], "STACKPIER_CHECK_DIR_ABSENT") || len(host.files) != 0 {
		t.Fatal("invalid namespace reached remote")
	}
}

func TestEnvironmentHistoryAfterRestart(t *testing.T) {
	e, host, first := setupSystemd(t)
	ctx := t.Context()
	srv := e.createServer(t, "history", "localhost")
	w := decodeWorkloadData(t, doJSONRequest(t, e.handler, "POST", workloadsURL, workloadAPIKey, fmt.Sprintf(`{"server_id":%q,"slug":"history","name":"history","type":"systemd_service","spec":{"exec_start":"/bin/true"},"env":{"TOKEN":"previous-value"}}`, srv.ID)), 201)
	runAction := func(r *systemd.Runtime, action, want string) string {
		t.Helper()
		job, err := r.Operations.Enqueue(ctx, w.ID, action, nil)
		if err != nil {
			t.Fatal(err)
		}
		deadline := time.Now().Add(4 * time.Second)
		for time.Now().Before(deadline) {
			v, err := r.Tasks.Get(ctx, job.ID)
			if err != nil {
				t.Fatal(err)
			}
			if v.Status == want {
				return v.Output + v.ErrorMessage
			}
			if v.Status == "failed" || v.Status == "succeeded" {
				t.Fatalf("action %s: %s", action, v.Status)
			}
			time.Sleep(time.Millisecond)
		}
		t.Fatal("task did not finish")
		return ""
	}
	rotate := func(value string) {
		r := doJSONRequest(t, e.handler, "PATCH", workloadsURL+"/"+w.ID, workloadAPIKey, fmt.Sprintf(`{"env":{"TOKEN":%q}}`, value))
		if r.Code != 200 {
			t.Fatalf("patch: %d", r.Code)
		}
	}
	gate, entered := make(chan struct{}), make(chan struct{})
	release := sync.OnceFunc(func() { close(gate) })
	defer release()
	host.mu.Lock()
	host.blockUnit = "stackpier-history.service"
	host.gate = gate
	host.entered = entered
	host.echo = "marker previous-value"
	host.mu.Unlock()
	job, err := first.Operations.Enqueue(ctx, w.ID, "deploy", nil)
	if err != nil {
		t.Fatal(err)
	}
	select {
	case <-entered:
	case <-time.After(3 * time.Second):
		t.Fatal("deploy never reached restart")
	}
	rotate("failed-version-value")
	logs, err := first.Operations.Logs(ctx, w.ID, 10)
	if err != nil || strings.Contains(logs, "previous-value") || !strings.Contains(logs, "marker") {
		t.Fatal("running snapshot journal redaction failed")
	}
	release()
	deadline := time.Now().Add(3 * time.Second)
	for {
		v, err := first.Tasks.Get(ctx, job.ID)
		if err != nil {
			t.Fatal(err)
		}
		if v.Status == "succeeded" {
			break
		}
		if v.Status == "failed" || time.Now().After(deadline) {
			t.Fatal("first deploy failed")
		}
		time.Sleep(time.Millisecond)
	}
	host.mu.Lock()
	host.fail = "daemon-reload"
	host.mu.Unlock()
	runAction(first, "deploy", "failed")
	current, err := first.Workloads.Get(ctx, w.ID)
	if err != nil || current.DeployedRevision != 1 || current.ConfigRevision != 2 || !current.HasPendingChanges {
		t.Fatalf("failed redeploy: deployed=%d config=%d pending=%t err=%v", current.DeployedRevision, current.ConfigRevision, current.HasPendingChanges, err)
	}
	rotate("current-value")
	var count int
	if err := e.db.QueryRow(`SELECT count(*) FROM workload_env_history WHERE workload_id=? AND instr(sealed_values,'-value')=0`, w.ID).Scan(&count); err != nil || count != 2 {
		t.Fatalf("sealed revisions=%d err=%v", count, err)
	}
	if err := first.Tasks.Stop(ctx); err != nil {
		t.Fatal(err)
	}
	var file string
	var seq int
	var schema string
	if err := e.db.QueryRow(`PRAGMA database_list`).Scan(&seq, &schema, &file); err != nil {
		t.Fatal(err)
	}
	db, err := store.OpenM5Fixture(ctx, file)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	r := systemd.NewM5Fixture(db, config.Config{DataDir: filepath.Dir(file), MasterKey: "rotated-api-key", ProbeTimeoutSec: 2}, server.NewRepository(db), host, nil)
	if err := r.StartM5Fixture(ctx); err != nil {
		t.Fatal(err)
	}
	defer r.Tasks.Stop(ctx)
	host.mu.Lock()
	host.fail = ""
	host.echo = "marker previous-value failed-version-value current-value"
	host.mu.Unlock()
	check := func(out string) {
		t.Helper()
		if !strings.Contains(out, "marker") || strings.Contains(out, "-value") {
			t.Fatal("missing marker or unredacted historical environment")
		}
	}
	logs, err = r.Operations.Logs(ctx, w.ID, 10)
	if err != nil {
		t.Fatal(err)
	}
	check(logs)
	check(runAction(r, "stop", "succeeded"))
	host.mu.Lock()
	host.fail = "systemctl stop"
	host.mu.Unlock()
	check(runAction(r, "stop", "failed"))
	// A blocked control command must also observe worker shutdown before its remote deadline.
	entered = make(chan struct{})
	gate = make(chan struct{})
	defer close(gate)
	host.mu.Lock()
	host.entered = entered
	host.gate = gate
	host.fail = ""
	host.mu.Unlock()
	blocked, err := r.Operations.Enqueue(ctx, w.ID, "restart", nil)
	if err != nil {
		t.Fatal(err)
	}
	select {
	case <-entered:
	case <-time.After(3 * time.Second):
		t.Fatal("restart did not reach remote")
	}
	stopCtx, cancel := context.WithCancel(ctx)
	cancel()
	stopped := make(chan error, 1)
	go func() { stopped <- r.Tasks.Stop(stopCtx) }()
	select {
	case <-stopped:
	case <-time.After(3 * time.Second):
		t.Fatal("remote command did not observe shutdown")
	}
	result, err := r.Tasks.Get(ctx, blocked.ID)
	if err != nil || result.Status != "failed" {
		t.Fatalf("cancelled task status=%s err=%v", result.Status, err)
	}
}

func TestConcurrentSync(t *testing.T) {
	e, host, r := setupSystemd(t)
	s := e.createServer(t, "sync", "localhost")
	w := decodeWorkloadData(t, doJSONRequest(t, e.handler, "POST", workloadsURL, workloadAPIKey, fmt.Sprintf(`{"server_id":%q,"slug":"svc","name":"svc","type":"systemd_service","spec":{"exec_start":"/bin/true"}}`, s.ID)), 201)
	entered, release := make(chan struct{}), make(chan struct{})
	host.mu.Lock()
	host.installed[s.ID+"/stackpier-svc.service"] = true
	host.beforeShow = func(ctx context.Context) (remote.CommandResult, error) {
		close(entered)
		select {
		case <-release:
		case <-ctx.Done():
			return remote.CommandResult{}, ctx.Err()
		}
		return remote.CommandResult{Stdout: "Id=stackpier-svc.service\nFragmentPath=/etc/systemd/system/stackpier-svc.service\nLoadState=loaded\nActiveState=inactive\nSubState=dead"}, nil
	}
	host.mu.Unlock()
	done := make(chan error, 1)
	go func() { _, err := r.Operations.Sync(context.Background(), w.ID); done <- err }()
	select {
	case <-entered:
	case <-time.After(3 * time.Second):
		t.Fatal("first sync did not reach state query")
	}
	_, err := r.Operations.Sync(context.Background(), w.ID)
	close(release)
	if err != nil {
		t.Fatal(err)
	}
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	v, err := r.Workloads.Get(context.Background(), w.ID)
	if err != nil || v.ObservedState != "running" {
		t.Fatalf("state=%s err=%v", v.ObservedState, err)
	}
}

func TestSystemdActionRoute(t *testing.T) {
	e, _, _ := setupSystemd(t)
	rec := doJSONRequest(t, e.handler, "POST", workloadsURL+"/missing/actions/deploy", workloadAPIKey, "")
	if rec.Code != 404 || !strings.Contains(rec.Body.String(), "workload") {
		t.Fatalf("action route: %d %s", rec.Code, rec.Body)
	}
}
