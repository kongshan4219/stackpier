package workload_test

import (
	"context"
	"encoding/json"
	"regexp"
	"strings"
	"testing"

	"github.com/kongshan4219/stackpier/internal/remote"
	"github.com/kongshan4219/stackpier/internal/server"
	"github.com/kongshan4219/stackpier/internal/store"
	"github.com/kongshan4219/stackpier/internal/task"
	"github.com/kongshan4219/stackpier/internal/workload"
)

// Exercise the real worker's successful deployment transaction and control request,
// not an allow-list injected directly into a driver test.
func TestControlUsesCommittedAnonymousMounts(t *testing.T) {
	id, name := strings.Repeat("a", 64), strings.Repeat("b", 64)
	for _, kind := range []string{"image", "explicit", "named"} {
		model, items := historyV2, 0
		explicit := kind == "explicit"
		switch kind {
		case "explicit":
			model = strings.Replace(model, `"image":"example:v2"`, `"image":"example:v2","volumes":[{"type":"volume","target":"/cache","read_only":true}]`, 1)
		case "named":
			model = strings.NewReplacer("custom-shared", name, "/data", "/cache").Replace(historyV1)
			items = 1
		}
		t.Run(kind, func(t *testing.T) {
			h := newM4Harness(t, 1)
			seedM4Server(t, h.db, "fixture", server.StatusOnline)
			w, err := h.svc.Create(t.Context(), workload.CreateInput{ServerID: "fixture", Slug: "web", Name: "Web", Type: workload.TypeDockerCompose, Spec: composeHistorySpec(t, model)})
			if err != nil {
				t.Fatal(err)
			}
			f := &composeHistoryFixture{m4TestHarness: h, w: w}
			var original string
			f.remote.onSyncHook = func(_ context.Context, _ remote.Target, _ string) {
				f.remote.mu.Lock()
				defer f.remote.mu.Unlock()
				for _, c := range f.remote.commands {
					if !strings.Contains(c.Cmd, " up -d ") {
						continue
					}
					m := regexp.MustCompile(` -f '([^']+/resolved\.json)'`).FindStringSubmatch(c.Cmd)
					if len(m) != 2 {
						continue
					}
					raw, _ := json.Marshal(map[string]any{"ID": id, "Project": "stackpier-web", "WorkingDir": "/opt/stackpier/workloads/web", "ConfigFiles": m[1], "Service": "web", "OneOff": "False", "State": "exited", "AutoRemove": false, "VolumesFrom": nil, "Mounts": []map[string]any{{"Type": "volume", "Name": name, "Destination": "/cache", "RW": !explicit}}})
					original = string(raw)
					f.remote.containerList = id
					f.remote.containerInspect = original
					f.remote.onSyncHook = nil
					break
				}
			}
			deployID := f.deployConfirmed(t, model, 1, items)
			var count int
			err = h.db.QueryRow(`SELECT count(*) FROM compose_deployed_mounts m JOIN compose_deployed_containers c
				USING(workload_id,server_id,endpoint,engine_id,container_id) WHERE m.workload_id=? AND c.sample_task_id=?
				AND m.container_id=? AND m.destination='/cache' AND m.name=? AND m.read_only=?`, w.ID, deployID, id, name, explicit).Scan(&count)
			if err != nil || count != 1 {
				t.Fatalf("fixture didn't enroll the actual post-up attachment: count=%d err=%v", count, err)
			}
			for _, action := range []string{task.ActionStart, task.ActionRestart} {
				if done := f.action(t, action, nil); done.Status != task.StatusSucceeded {
					t.Fatalf("%s: %s: %s", action, done.Status, done.ErrorMessage)
				}
				var inspected, dispatched bool
				for _, cmd := range f.remote.commandsFor(w.ServerID) {
					if strings.Contains(cmd, "docker container inspect") && strings.HasSuffix(cmd, " -- '"+id+"'") {
						inspected = true
					}
					if strings.HasSuffix(cmd, " "+action) {
						dispatched = inspected
					}
				}
				if !dispatched {
					t.Fatalf("%s: did not inspect and act on the fixture", action)
				}
			}
			assertVeto := func(reason string) {
				t.Helper()
				done := f.action(t, task.ActionRestart, nil)
				if done.Status != task.StatusFailed || !strings.Contains(done.ErrorMessage, "cannot confirm") {
					t.Fatalf("%s: %s: %s", reason, done.Status, done.ErrorMessage)
				}
				for _, cmd := range f.remote.commandsFor(w.ServerID) {
					if strings.HasSuffix(cmd, " restart") {
						t.Fatalf("%s: dispatched restart", reason)
					}
				}
			}
			if kind == "named" {
				// Even a pinned ID and a 64-hex name cannot turn a declared external
				// into an image VOLUME if the published file loses its declaration.
				f.remote.mu.Lock()
				f.remote.publishedModel = historyV2
				f.remote.mu.Unlock()
				assertVeto("named volume is not anonymous")
				return
			}
			models := []string{
				`{"services":{"web":{"image":"app","tmpfs":["/cache:rw"]}}}`,
				`{"services":{"web":{"image":"app","configs":[{"source":"inline","target":"/cache"}]}},"configs":{"inline":{"content":"not a volume"}}}`,
				`{"services":{"web":{"image":"app","volumes":[{"type":"volume","source":"external","target":"/cache"}]}},"volumes":{"external":{"external":true,"name":"other"}}}`,
			}
			if explicit {
				models = append(models, strings.Replace(model, `"read_only":true`, `"read_only":false`, 1))
			}
			for _, drift := range models {
				f.remote.mu.Lock()
				f.remote.publishedModel = drift
				f.remote.mu.Unlock()
				assertVeto("conflicting published binding")
			}
			f.remote.mu.Lock()
			f.remote.publishedModel = model
			f.remote.mu.Unlock()
			other := strings.Repeat("c", 64)
			// Refresh/history for the same enrolled ID must not authorize a different source.
			scope := store.VolumeProject{WorkloadID: w.ID, ServerID: w.ServerID, Endpoint: "unix:///run/engine.sock", EngineID: "fixture"}
			if err := store.RecordVolumeMounts(t.Context(), h.db, scope, []store.VolumeMount{{ContainerID: id, Name: other, Destination: "/cache", ReadOnly: explicit}}, "2026-12-01T10:00:00+08:00"); err != nil {
				t.Fatal(err)
			}
			for _, tc := range []struct{ key, old, new string }{{"id", id, id[:12] + other[12:]}, {"name", name, other}, {"target", "/cache", "/elsewhere"}, {"kind", `"Type":"volume"`, `"Type":"bind"`}, {"auto-remove", `"AutoRemove":false`, `"AutoRemove":true`}, {"mode", `"RW":true`, `"RW":false`}} {
				if explicit && tc.key == "mode" {
					tc.old, tc.new = tc.new, tc.old
				}
				f.remote.mu.Lock()
				f.remote.containerInspect = strings.Replace(original, tc.old, tc.new, 1)
				f.remote.containerList = id
				if tc.key == "id" {
					f.remote.containerList = tc.new
				}
				f.remote.mu.Unlock()
				assertVeto(tc.key)
			}
		})
	}
}
