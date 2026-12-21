package api_test

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/kongshan4219/stackpier/internal/api"
	"github.com/kongshan4219/stackpier/internal/config"
	"github.com/kongshan4219/stackpier/internal/remote"
	"github.com/kongshan4219/stackpier/internal/server"
	"github.com/kongshan4219/stackpier/internal/store"
	"github.com/kongshan4219/stackpier/internal/systemd"
)

type binaryHost struct {
	fs *fakeLinuxFS
}

func (h *binaryHost) ensureFS() *fakeLinuxFS {
	if h.fs == nil {
		h.fs = newFakeLinuxFS()
	}
	return h.fs
}

type fixturePipes struct {
	io.Reader
	io.Writer
}

func (*binaryHost) ExecDuplex(_ context.Context, _ remote.Target, _ string, exchange func(io.ReadWriter) error) error {
	return exchange(fixturePipes{strings.NewReader(`{"exists":false,"entries":[],"unit_state":"absent"}`), new(bytes.Buffer)})
}

func (h *binaryHost) Exec(ctx context.Context, target remote.Target, cmd string) (remote.CommandResult, error) {
	return h.ensureFS().exec(cmd)
}
func (*binaryHost) FetchHostKey(context.Context, remote.Target) (string, error) { return "", nil }

type binaryAPI struct {
	t       *testing.T
	db      *sql.DB
	rt      *systemd.Runtime
	handler http.Handler
	root    string
}

func binaryFixture(t *testing.T) *binaryAPI {
	t.Helper()
	return projectFixtureWithHost(t, &binaryHost{}, config.Config{})
}

func projectFixtureWithHost(t *testing.T, host remote.Executor, cfg config.Config) *binaryAPI {
	t.Helper()
	dir := t.TempDir()
	db, err := store.Open(t.Context(), filepath.Join(dir, "data.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	_, err = db.Exec(`INSERT INTO servers(id,name,host,username,auth_type,ssh_secret,created_at,updated_at) VALUES('s','fixture','example.test','root','password','test','','')`)
	if err != nil {
		t.Fatal(err)
	}
	cfg.DataDir, cfg.MasterKey, cfg.ProbeTimeoutSec = dir, "key", 5
	rt := systemd.New(db, cfg, server.NewRepository(db), host, nil)
	if err = rt.Start(t.Context()); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { rt.Tasks.Stop(context.Background()); rt.Deletions.Close(); rt.Projects.Close() })
	h := api.NewRouter("key", nil, func(m *http.ServeMux) {
		api.RegisterServerRoutes(m, server.NewService(server.NewRepository(db), host, 60, 5, nil))
		api.RegisterSystemdRoutes(m, rt)
	})
	b := &binaryAPI{t, db, rt, h, filepath.Join(dir, "artifacts")}
	b.add("one", "v1")
	return b
}
func (b *binaryAPI) templatePath(name string) string {
	var idDir string
	if err := b.db.QueryRow("SELECT template_id FROM project_templates WHERE template_name=?", name).Scan(&idDir); err != nil {
		idDir = name
	}
	return filepath.Join(b.root, idDir)
}
func (b *binaryAPI) add(name, data string) {
	dir := filepath.Join(b.templatePath(name), "bin")
	if err := os.MkdirAll(dir, 0755); err != nil {
		b.t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "server"), []byte(data), 0644); err != nil {
		b.t.Fatal(err)
	}
	ctx := b.t.Context()
	id, err := b.rt.Projects.Scan(ctx, name)
	if err != nil {
		b.t.Fatal(err)
	}
	for deadline := time.Now().Add(30 * time.Second); time.Now().Before(deadline); {
		result, err := b.rt.Projects.Operation(ctx, id)
		if err != nil {
			b.t.Fatal(err)
		}
		if result.Status != "running" && result.Status != "pending" {
			if result.Status != "completed" || result.Counts["registered"] != 1 {
				b.t.Fatalf("scan %s %s failed: %+v", name, data, result)
			}
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	b.t.Fatalf("scan %s timed out: %s", name, id)
}
func (b *binaryAPI) call(method, path, body string, status int) map[string]any {
	b.t.Helper()
	req := httptest.NewRequest(method, "/api/v1/"+path, strings.NewReader(body))
	req.Header.Set("Authorization", "Bearer key")
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	b.handler.ServeHTTP(w, req)
	if w.Code != status {
		b.t.Fatalf("%s %s: got %d, want %d: %s", method, path, w.Code, status, w.Body)
	}
	var r map[string]map[string]any
	if err := json.Unmarshal(w.Body.Bytes(), &r); err != nil {
		b.t.Fatal(err)
	}
	if status >= 400 {
		return r["error"]
	}
	return r["data"]
}

const binaryDraft = `{"server_id":"s","type":"binary","name":"服务","slug":"test","template_name":"one","desired_state":"running","spec_json":{"executable":"bin/server","args":["two words","$PORT"]},"env_json":{"TOKEN":"private"}}`

func TestM6AdmissionPinsVersionAndConfig(t *testing.T) {
	b := binaryFixture(t)
	b.rt.Tasks.Pause()
	w := b.call("POST", "workloads", binaryDraft, 201)
	id := w["id"].(string)
	p := "workloads/" + id
	token := func() string {
		preview := b.call("POST", p+"/deploy-preview", "", 200)
		if preview["deploy_token"] == nil || len(preview["sync_versions"].([]any)) != 1 {
			t.Fatal(preview)
		}
		return `{"deploy_token":"` + preview["deploy_token"].(string) + `"}`
	}
	outdated := token()
	b.add("one", "v2")
	b.call("POST", p+"/actions/deploy", outdated, 409)
	first := token()
	b.call("PATCH", p, `{"name":"edited"}`, 200)
	b.call("POST", p+"/actions/deploy", first, 409)
	b.call("POST", p+"/actions/deploy", `{"target_version":1}`, 400)
	body := token()
	taskID := b.call("POST", p+"/actions/deploy", body, 202)["task_id"].(string)
	if errCode := b.call("POST", p+"/actions/stop", "", 409)["code"]; errCode != "WORKLOAD_BUSY" {
		t.Fatal(errCode)
	}
	b.call("DELETE", p, "", 409)
	b.call("PATCH", p, `{"env_json":{"TOKEN":"new-value"}}`, 200)
	b.add("one", "v3")
	var refs int
	var fixed string
	if err := b.db.QueryRow("SELECT count(*) FROM task_version_refs WHERE task_id=?", taskID).Scan(&refs); err != nil || refs != 1 {
		t.Fatal(refs, err)
	}
	if err := b.db.QueryRow("SELECT input_json FROM task_executions WHERE task_id=?", taskID).Scan(&fixed); err != nil || !strings.Contains(fixed, "private") || strings.Contains(fixed, "new-value") {
		t.Fatal("input was not pinned", err)
	}
	detail := b.call("GET", "tasks/"+taskID, "", 200)
	raw, _ := json.Marshal(detail)
	if detail["config_revision"] != float64(2) || detail["target_version"] == nil || strings.Contains(string(raw), "private") {
		t.Fatal(detail)
	}
	if _, err := b.db.Exec("UPDATE tasks SET status='running' WHERE id=?", taskID); err != nil {
		t.Fatal(err)
	}
	if _, err := b.db.Exec("UPDATE workloads SET remote_touched=1,runtime_json=json_object('StepTask',?,'Incomplete',json('true')) WHERE id=?", taskID, id); err != nil {
		t.Fatal(err)
	}
	// Fail after the recovery hold was inserted but before the task hold
	// can be released. Reopening the task must see the original transaction.
	if _, err := b.db.Exec(`CREATE TRIGGER interrupt_handoff BEFORE DELETE ON task_version_refs
 WHEN EXISTS(SELECT 1 FROM recovery_version_refs WHERE version=OLD.version)
 BEGIN SELECT RAISE(ABORT,'interrupt handoff'); END`); err != nil {
		t.Fatal(err)
	}
	if err := b.rt.Operations.Recover(t.Context()); err == nil {
		t.Fatal("expected handoff to fail")
	}
	var intact bool
	if err := b.db.QueryRow(`SELECT status='running' AND
 (SELECT count(*) FROM task_version_refs WHERE task_id=tasks.id)=1 AND
 NOT EXISTS(SELECT 1 FROM recovery_version_refs) AND
 EXISTS(SELECT 1 FROM task_executions WHERE task_id=tasks.id)
 FROM tasks WHERE id=?`, taskID).Scan(&intact); err != nil || !intact {
		t.Fatal("partial recovery was committed", err)
	}
	if _, err := b.db.Exec("DROP TRIGGER interrupt_handoff"); err != nil {
		t.Fatal(err)
	}
	if err := b.rt.Operations.Recover(t.Context()); err != nil {
		t.Fatal(err)
	}
	if err := b.db.QueryRow("SELECT count(*) FROM recovery_version_refs WHERE workload_id=?", id).Scan(&refs); err != nil || refs != 1 {
		t.Fatal(refs, err)
	}
	b.call("POST", p+"/actions/restart", "", 409)
	b.call("DELETE", p, "", 409)
	if err := b.db.QueryRow("SELECT count(*) FROM task_version_refs").Scan(&refs); err != nil || refs != 0 {
		t.Fatal(refs, err)
	}
}

func TestAdmissionRefusesVersionClaimedForCleanup(t *testing.T) {
	b := binaryFixture(t)
	b.rt.Tasks.Pause()
	path := "workloads/" + b.call("POST", "workloads", binaryDraft, 201)["id"].(string)
	p := b.call("POST", path+"/deploy-preview", "", 200)
	body := `{"deploy_token":"` + p["deploy_token"].(string) + `"}`
	// Simulate a reservation winning the race after the last remote
	// preview but before task binding. Even the task insert must roll back.
	for _, state := range []string{"planned", "incomplete"} {
		if _, err := b.db.Exec(`CREATE TRIGGER claim_snapshot AFTER INSERT ON tasks
 BEGIN UPDATE template_versions SET state='` + state + `' WHERE template_id=(SELECT template_id FROM project_templates WHERE template_name='one'); END`); err != nil {
			t.Fatal(err)
		}
		out := b.call("POST", path+"/actions/deploy", body, 409)
		if out["details"].(map[string]any)["reason"] != "preview_stale" {
			t.Fatal(out)
		}
		var rolledBack bool
		if err := b.db.QueryRow(`SELECT NOT EXISTS(SELECT 1 FROM tasks)
 AND NOT EXISTS(SELECT 1 FROM task_version_refs) AND NOT EXISTS(SELECT 1 FROM task_executions)
 AND (SELECT state FROM template_versions)='complete'`).Scan(&rolledBack); err != nil || !rolledBack {
			t.Fatal("partially bound task", err)
		}
		if _, err := b.db.Exec("DROP TRIGGER claim_snapshot"); err != nil {
			t.Fatal(err)
		}
	}
	b.call("POST", path+"/actions/deploy", body, 202)
}
func TestM6BinaryDraft(t *testing.T) {
	b := binaryFixture(t)
	w := b.call("POST", "workloads", binaryDraft, 201)
	if w["validated_version"] == nil || w["spec"] != nil || w["env"] != nil || w["spec_json"].(map[string]any)["working_dir"] != "." {
		t.Fatal(w)
	}
	path := "workloads/" + w["id"].(string)
	b.call("POST", "workloads", binaryDraft, 409)
	for _, bad := range []string{`{}`, `{"slug":"new"}`, `{"name":null}`, `{"spec":{}}`, `{"env_json":{"K":null}}`, `{"spec_json":{"executable":"bin"}}`, `{"spec_json":{"executable":"bin/server","artifact_id":"x"}}`, `{"spec_json":{"executable":"../x"}}`, `{"spec_json":{"executable":"bin/server","args":[null]}}`} {
		b.call("PATCH", path, bad, 400)
	}
	b.add("two", "v2")
	b.call("PATCH", path, `{"template_name":"two"}`, 400)
	update := b.call("PATCH", path, `{"template_name":"two","spec_json":{"executable":"bin/server"}}`, 200)
	if update["config_revision"] != float64(2) || len(update["env_json"].(map[string]any)) != 0 {
		t.Fatal(update)
	}
	b.call("DELETE", path+"?force_local=false", "", 400)
	b.call("DELETE", path, "", 200)
	b.call("GET", path, "", 404)
}
