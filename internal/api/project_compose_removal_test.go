package api_test

import (
	"fmt"
	"slices"
	"testing"

	"github.com/kongshan4219/stackpier/internal/config"
)

// Exercise systemd.New's registered M6 HTTP routes and real worker, not
// NewM5Fixture. Only SSH is simulated by composeBackupHost.
func TestM6ComposeRemovalPreservesVolumes(t *testing.T) {
	for _, mode := range []string{"keep_data", "full", "server", "inventory_failure"} {
		t.Run(mode, func(t *testing.T) {
			h := &composeBackupHost{}
			b := projectFixtureWithHost(t, h, config.Config{TaskMaxConcurrency: 1})
			if _, err := b.db.Exec("UPDATE servers SET host_key_fingerprint='fixture' WHERE id='s'"); err != nil {
				t.Fatal(err)
			}
			b.add("one", "services:\n  api:\n    image: test\n")
			w := b.call("POST", "workloads", systemdDraft("docker_compose", "web", "running", map[string]any{"compose_file": "bin/server"}), 201)
			p := "workloads/" + w["id"].(string)
			preview := b.call("POST", p+"/deploy-preview", "", 200)
			id := b.call("POST", p+"/actions/deploy", fmt.Sprintf(`{"deploy_token":"%v"}`, preview["deploy_token"]), 202)["task_id"].(string)
			b.waitBackupTask(id, "succeeded")
			if mode == "server" {
				op := b.call("DELETE", "servers/s", b.confirmation(false), 202)
				r := b.waitOperation("server-deletions/" + op["operation_id"].(string))
				if r["status"] != "succeeded" {
					t.Fatal(r)
				}
				b.call("GET", "servers/s", "", 404)
			} else {
				removeMode := mode
				want := "succeeded"
				if mode == "inventory_failure" {
					h.mu.Lock()
					h.removalFault = true
					h.mu.Unlock()
					removeMode = "full"
					want = "failed"
				}
				id := b.call("POST", p+"/actions/remove", fmt.Sprintf(`{"remove_mode":%q}`, removeMode), 202)["task_id"].(string)
				b.waitBackupTask(id, want)
				if mode == "full" {
					b.call("GET", p, "", 404)
				} else {
					got := b.call("GET", p, "", 200)
					if mode == "keep_data" && got["uninstalled"] != true {
						t.Fatal(got)
					}
					if mode == "inventory_failure" {
						d := b.call("GET", "tasks/"+id, "", 200)
						if d["error_details"].(map[string]any)["reason"] != "directory_references_unconfirmed" {
							t.Fatal(d)
						}
						h.mu.Lock()
						h.removalFault = false
						h.mu.Unlock()
						retry := b.call("POST", p+"/actions/remove", `{"remove_mode":"full"}`, 202)["task_id"].(string)
						b.waitBackupTask(retry, "succeeded")
						b.call("GET", p, "", 404)
					}
				}
			}
			h.mu.Lock()
			defer h.mu.Unlock()
			wantDown := 1
			if mode == "inventory_failure" {
				wantDown = 2
			}
			if len(h.downs) != wantDown {
				t.Fatalf("expected %d down commands: %v", wantDown, h.downs)
			}
			for _, args := range h.downs {
				if slices.Contains(args, "-v") || slices.Contains(args, "--volumes") {
					t.Fatalf("invalid down command: %v", args)
				}
			}
		})
	}
}
