package api_test

import (
	"encoding/json"
	"maps"
	"reflect"
	"testing"
)

func TestM6FormerProjectRoutes(t *testing.T) {
	b := binaryFixture(t)
	for _, old := range []struct{ method, path string }{
		{"GET", "artifacts"}, {"POST", "artifacts"}, {"GET", "artifacts/old"}, {"DELETE", "artifacts/old"},
		{"GET", "servers/s/mapping-targets"}, {"DELETE", "servers/s/mapping-targets/old"},
		{"DELETE", "servers/s/mapping-targets/old/record"},
	} {
		if e := b.call(old.method, old.path, "", 404); e["code"] != "NOT_FOUND" || e["message"] != "endpoint not found" {
			t.Fatal(old, e)
		}
	}
}

func TestM6ProjectForms(t *testing.T) {
	type obj = map[string]any
	for _, tc := range []struct {
		kind, desired                string
		required, defaults, override obj
	}{
		{"binary", "stopped", obj{"executable": "bin/server"},
			obj{"args": []any{}, "working_dir": ".", "restart_policy": "on-failure"},
			obj{"args": []any{"a b", "$PORT"}, "run_user": "worker", "working_dir": "bin", "restart_policy": "always"}},
		{"systemd_service", "stopped", obj{"exec_start": "/bin/true"},
			obj{"working_dir": ".", "restart_policy": "on-failure"},
			obj{"exec_start": "/bin/false", "working_dir": "bin", "run_user": "worker", "restart_policy": "no"}},
		{"systemd_timer", "disabled", obj{"exec_start": "/bin/true", "schedule_type": "on_calendar", "schedule": "daily"},
			obj{"working_dir": ".", "persistent": true},
			obj{"schedule_type": "cron", "schedule": "0 8 * * *", "persistent": false, "working_dir": "bin", "run_user": "worker"}},
		{"docker_compose", "stopped", obj{"compose_file": "bin/server"}, obj{}, obj{}},
	} {
		t.Run(tc.kind, func(t *testing.T) {
			b := binaryFixture(t)
			b.add("two", "v2")
			encode := func(v obj) string {
				raw, err := json.Marshal(v)
				if err != nil {
					t.Fatal(err)
				}
				return string(raw)
			}
			base := obj{"name": "Demo", "server_id": "s", "slug": "demo", "template_name": "one", "type": tc.kind,
				"desired_state": tc.desired, "spec_json": tc.required}
			normalized := maps.Clone(tc.required)
			maps.Copy(normalized, tc.defaults)
			custom := maps.Clone(normalized)
			maps.Copy(custom, tc.override)
			// Each invalid field is tried alone with an otherwise valid payload.
			var invalid []obj
			for _, key := range []string{"spec", "env", "artifact_id", "artifact_version", "config_files", "data_mappings",
				"project_name", "version", "target_version", "validated_version", "compose_yaml", "script", "unknown"} {
				invalid = append(invalid, obj{key: "legacy"})
			}
			for _, key := range []string{"template_name", "name", "description", "desired_state", "spec_json", "env_json"} {
				invalid = append(invalid, obj{key: nil})
			}
			invalid = append(invalid, obj{"env_json": obj{"BAD": nil}}, obj{"spec_json": obj{}})
			for _, key := range []string{"artifact_id", "script", "config_files", "data_mappings", "unit_content", "compose_yaml", "pull_before_up",
				"dockerfile", "project_name", "executable", "args", "working_dir", "run_user", "restart_policy", "exec_start",
				"schedule", "schedule_type", "persistent", "compose_file", "unknown"} {
				if _, ok := custom[key]; ok {
					continue
				}
				spec := maps.Clone(tc.required)
				spec[key] = "legacy"
				invalid = append(invalid, obj{"spec_json": spec})
			}
			for _, bad := range invalid {
				payload := maps.Clone(base)
				maps.Copy(payload, bad)
				if e := b.call("POST", "workloads", encode(payload), 400); e["code"] != "VALIDATION_ERROR" {
					t.Fatal(bad, e)
				}
			}
			w := b.call("POST", "workloads", encode(base), 201)
			path := "workloads/" + w["id"].(string)
			check := func(got obj, rev int, template string, spec, env obj) {
				t.Helper()
				if got["config_revision"] != float64(rev) || got["template_name"] != template || got["desired_state"] != tc.desired ||
					!reflect.DeepEqual(got["spec_json"], spec) || !reflect.DeepEqual(got["env_json"], env) || got["remote_touched"] != false {
					t.Fatalf("revision %d, expected %s spec=%v env=%v, got %v", rev, template, spec, env, got)
				}
			}
			check(w, 1, "one", normalized, obj{})
			patch := func(fields obj) obj { return b.call("PATCH", path, encode(fields), 200) }
			old := obj{"VAR": "old", "OTHER": "value"}
			check(patch(obj{"spec_json": custom, "env_json": old}), 2, "one", custom, old)
			check(patch(obj{"name": "edited"}), 3, "one", custom, old)
			before := b.call("GET", path, "", 200)
			for _, bad := range append(invalid, obj{}, obj{"type": tc.kind}, obj{"server_id": "s"}, obj{"slug": "demo"}, obj{"template_name": "two"}) {
				if e := b.call("PATCH", path, encode(bad), 400); e["code"] != "VALIDATION_ERROR" {
					t.Fatal(bad, e)
				}
			}
			if after := b.call("GET", path, "", 200); !reflect.DeepEqual(before, after) {
				t.Fatal("rejected patches changed draft", after)
			}
			one := obj{"NEW": "only"}
			check(patch(obj{"env_json": one}), 4, "one", custom, one)
			check(patch(obj{"env_json": obj{}}), 5, "one", custom, obj{})
			check(patch(obj{"env_json": old}), 6, "one", custom, old)
			check(patch(obj{"template_name": "two", "spec_json": tc.required}), 7, "two", normalized, obj{})
			check(patch(obj{"template_name": "one", "spec_json": custom, "env_json": old}), 8, "one", custom, old)
			check(patch(obj{"template_name": "two", "spec_json": tc.required, "env_json": old}), 9, "two", normalized, old)
			for _, deployed := range []int{0, 9} {
				// Separate first-write interruption and an already published revision.
				if _, err := b.db.Exec("UPDATE workloads SET remote_touched=1,deployed_revision=? WHERE id=?", deployed, w["id"]); err != nil {
					t.Fatal(err)
				}
				blocked := b.call("PATCH", path, encode(obj{"template_name": "one", "spec_json": custom}), 409)
				if blocked["details"].(obj)["reason"] != "template_bound" {
					t.Fatal(blocked)
				}
				for _, key := range []string{"server_id", "slug", "type"} {
					b.call("PATCH", path, encode(obj{key: base[key]}), 400)
				}
				saved := patch(obj{"description": "new", "env_json": one, "spec_json": custom})
				if saved["template_name"] != "two" || !reflect.DeepEqual(saved["env_json"], one) || !reflect.DeepEqual(saved["spec_json"], custom) || saved["remote_touched"] != true {
					t.Fatal(saved)
				}
			}
			var tasks int
			if err := b.db.QueryRow("SELECT count(*) FROM tasks").Scan(&tasks); err != nil || tasks != 0 {
				t.Fatal("saving triggered a task", tasks, err)
			}
		})
	}
}
