package api_test

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/kongshan4219/stackpier/internal/monitor"
	"github.com/kongshan4219/stackpier/internal/server"
)

func (b *binaryAPI) waitOperation(path string) map[string]any {
	b.t.Helper()
	for range 500 {
		out := b.call("GET", path, "", 200)
		if out["status"] != "running" && out["status"] != "pending" {
			return out
		}
		time.Sleep(10 * time.Millisecond)
	}
	b.t.Fatal("operation timed out")
	return nil
}

func TestRenameProjectWithDraft(t *testing.T) {
	b := binaryFixture(t)
	const path = "project-templates/one"
	w := b.call("POST", "workloads", binaryDraft, 201)
	id, ok := w["template_id"].(string)
	if !ok || id == "" {
		t.Fatalf("missing template id: %v", w["template_id"])
	}
	for _, body := range []string{
		`{"template_name":"../bad"}`, `{"template_name":""}`, `{"template_name":"one"}`,
		`{"template_name":null}`, `{"template_name":"other","auto_scan":true}`,
		`{"template_name":"other","auto_scan":null}`, `{"template_name":null,"auto_scan":true}`,
	} {
		b.call("PATCH", path, body, 400)
	}
	b.call("PATCH", path, `{"template_name":"new","template_id":"another"}`, 409)
	b.call("PATCH", path, `{"template_name":"new"}`, 409)
	body := `{"template_name":"订单 服务","template_id":"` + id + `"}`
	got := b.call("PATCH", path, body, 200)
	if got["template_id"] != id || got["template_name"] != "订单 服务" || got["latest_version"] != w["latest_version"] {
		t.Fatal(got)
	}
	if _, err := os.Stat(filepath.Join(b.root, "one")); !os.IsNotExist(err) {
		t.Fatal(err)
	}
	w2 := b.call("GET", "workloads/"+w["id"].(string), "", 200)
	if w2["template_name"] != "订单 服务" || w2["template_id"] != id || w2["config_revision"] != w["config_revision"] {
		t.Fatal(w2)
	}
	b.call("PATCH", path, body, 404)
	b.add("one", "unrelated")
	b.call("PATCH", path, `{"template_name":"new","template_id":"`+id+`"}`, 409)
	b.call("POST", "workloads", strings.Replace(binaryDraft, `"slug":"test"`, `"slug":"second","template_id":"`+id+`"`, 1), 409)
}

func TestM6CleanupNoDeployment(t *testing.T) {
	b := binaryFixture(t)
	b.add("one", "v2")
	b.call("POST", "workloads", binaryDraft, 201)
	op := b.call("POST", "project-templates/one/cleanup", "", 202)
	out := b.waitOperation("template-operations/" + op["operation_id"].(string))
	if out["status"] != "deferred" || out["cleanup_before_version"] != nil || out["total"] != nil || out["reason"] == nil {
		t.Fatal(out)
	}
}
func (b *binaryAPI) confirmation(destroyed bool) string {
	p := b.call("POST", "servers/s/delete-preview", "", 200)
	token, ok := p["delete_token"].(string)
	if !ok || token == "" {
		b.t.Fatal(p)
	}
	raw, _ := json.Marshal(map[string]any{"confirm_server_name": "fixture", "delete_token": token, "confirm_original_server_destroyed": destroyed})
	return string(raw)
}
func TestM6ServerConfirmation(t *testing.T) {
	b := binaryFixture(t)
	old := []string{b.confirmation(false), b.confirmation(true)}
	b.call("POST", "workloads", binaryDraft, 201)
	for _, body := range old {
		out := b.call("DELETE", "servers/s", body, 409)
		details, _ := out["details"].(map[string]any)
		if out["code"] != "CONFLICT" || details["reason"] != "preview_stale" || details["action"] != "preview_again" {
			t.Fatalf("stale confirmation: %v", out)
		}
	}
	var operations int
	if err := b.db.QueryRow("SELECT count(*) FROM server_deletions").Scan(&operations); err != nil || operations != 0 {
		t.Fatalf("stale preview created operations: %d, %v", operations, err)
	}
	b.call("DELETE", "servers/s", "", 400)
	b.call("DELETE", "servers/s?force_local=true", b.confirmation(false), 400)
	op := b.call("DELETE", "servers/s", b.confirmation(false), 202)
	out := b.waitOperation("server-deletions/" + op["operation_id"].(string))
	if len(out) != 2 || out["status"] != "succeeded" || out["result"] != "no_remote_work" {
		t.Fatal(out)
	}
	b.call("GET", "servers/s", "", 404)
	b.call("POST", "project-templates/one/delete-preview", "", 200)
}

func TestM6LateMonitorWritesAfterDeletion(t *testing.T) {
	b := binaryFixture(t)
	ctx := t.Context()
	hosts, samples := server.NewRepository(b.db), monitor.NewRepository(b.db)
	old, err := hosts.GetByID(ctx, "s")
	if err != nil {
		t.Fatal(err)
	}
	const at = "2026-12-13T10:00:00+08:00"
	sample := monitor.MetricSample{ServerID: old.ID, CollectedAt: at}
	if _, err := samples.InsertSample(ctx, sample); err != nil {
		t.Fatal(err)
	}
	op := b.call("DELETE", "servers/s", b.confirmation(false), 202)
	if result := b.waitOperation("server-deletions/" + op["operation_id"].(string)); result["status"] != "succeeded" {
		t.Fatal(result)
	}
	// Deliver the original endpoint's observations after its address has been reused.
	replacement := b.call("POST", "servers", `{"name":"replacement","host":"example.test","username":"root","auth_type":"password","ssh_secret":"new","monitor_enabled":false}`, 201)
	path := "servers/" + replacement["id"].(string)
	before := b.call("GET", path, "", 200)
	if err := hosts.MarkOnlineForEndpoint(ctx, old.ID, old.Host, old.Port, at, at); !errors.Is(err, server.ErrNotFound) {
		t.Fatal(err)
	}
	if err := hosts.MarkOfflineForEndpoint(ctx, old.ID, old.Host, old.Port, "late error", at); !errors.Is(err, server.ErrNotFound) {
		t.Fatal(err)
	}
	if _, err := samples.InsertSample(ctx, sample); err == nil {
		t.Fatal("accepted sample for deleted server")
	}
	b.call("GET", "servers/s", "", 404)
	if after := b.call("GET", path, "", 200); !reflect.DeepEqual(after, before) {
		t.Fatal("late writes changed replacement server")
	}
	var n int
	if err := b.db.QueryRow("SELECT count(*) FROM metric_samples").Scan(&n); err != nil || n != 0 {
		t.Fatal(n, err)
	}
}

func TestM6ServerRenameInvalidatesConfirmation(t *testing.T) {
	b := binaryFixture(t)
	old := []string{b.confirmation(false), b.confirmation(true)}
	for _, body := range old {
		out := b.call("DELETE", "servers/s", strings.Replace(body, "fixture", "typo", 1), 400)
		if out["details"].(map[string]any)["reason"] != "name_mismatch" {
			t.Fatal(out)
		}
	}
	b.call("PATCH", "servers/s", `{"name":"changed"}`, 200)
	for _, body := range old {
		out := b.call("DELETE", "servers/s", body, 409)
		details := out["details"].(map[string]any)
		if out["code"] != "CONFLICT" || details["reason"] != "preview_stale" || details["action"] != "preview_again" {
			t.Fatal(out)
		}
	}
	var n int
	if err := b.db.QueryRow("SELECT count(*) FROM server_deletions").Scan(&n); err != nil || n != 0 {
		t.Fatal(n, err)
	}
}

func TestM6ServerBusyPreview(t *testing.T) {
	for _, kind := range []string{"observation", "operation"} {
		t.Run(kind, func(t *testing.T) {
			b := binaryFixture(t)
			repo := server.NewRepository(b.db)
			acquire := repo.Observe
			if kind == "operation" {
				acquire = repo.AcquireOperation
			}
			old := b.confirmation(false)
			func() {
				release, err := acquire(t.Context(), "s")
				if err != nil {
					t.Fatal(err)
				}
				defer release()
				p := b.call("POST", "servers/s/delete-preview", "", 200)
				blockers := p["blockers"].([]any)
				if _, issued := p["delete_token"]; issued || len(blockers) != 1 {
					t.Fatalf("busy preview issued=%t, blockers=%v", issued, blockers)
				}
				if block := blockers[0].(map[string]any); block["reason"] != "server_busy" || block["message"] == "" {
					t.Fatal(block)
				}
				// An idle preview cannot bypass a later observation or operation.
				out := b.call("DELETE", "servers/s", old, 409)
				if out["details"].(map[string]any)["reason"] != "server_busy" {
					t.Fatal(out)
				}
			}()
			op := b.call("DELETE", "servers/s", b.confirmation(false), 202)
			if out := b.waitOperation("server-deletions/" + op["operation_id"].(string)); out["result"] != "no_remote_work" {
				t.Fatal(out)
			}
		})
	}
}

func TestUUIDTemplateDirectory(t *testing.T) {
	b := binaryFixture(t)
	w := b.call("POST", "workloads", binaryDraft, 201)
	id := w["template_id"].(string)
	file := filepath.Join(b.root, id, "bin", "server")
	before, err := os.Stat(file)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = b.db.Exec("UPDATE workloads SET remote_touched=1;UPDATE servers SET status='offline'"); err != nil {
		t.Fatal(err)
	}
	b.call("PATCH", "project-templates/"+id, `{"template_name":"改名"}`, 200)
	after, err := os.Stat(file)
	if err != nil || !os.SameFile(before, after) {
		t.Fatalf("moved: %v", err)
	}
	got := b.call("GET", "workloads/"+w["id"].(string), "", 200)
	if got["template_name"] != "改名" || got["template_id"] != id || got["config_revision"] != w["config_revision"] {
		t.Fatal(got)
	}
	draft := strings.ReplaceAll(strings.ReplaceAll(binaryDraft, `"slug":"test"`, `"slug":"copy"`), `"template_name":"one"`, `"template_id":"`+id+`"`)
	b.call("POST", "workloads", draft, 201)
}
