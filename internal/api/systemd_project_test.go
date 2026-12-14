package api_test

import (
	"encoding/json"
	"testing"
)

func systemdDraft(kind, slug, state string, spec map[string]any) string {
	raw, _ := json.Marshal(map[string]any{"server_id": "s", "type": kind, "slug": slug, "name": "示例", "template_name": "one", "desired_state": state, "spec_json": spec})
	return string(raw)
}

func TestM6ServiceProject(t *testing.T) {
	b := binaryFixture(t)
	cmd := "/bin/sh ./start.sh"
	w := b.call("POST", "workloads", systemdDraft("systemd_service", "web", "stopped", map[string]any{"exec_start": cmd}), 201)
	spec := w["spec_json"].(map[string]any)
	if spec["exec_start"] != cmd || spec["working_dir"] != "." || spec["restart_policy"] != "on-failure" || len(spec) != 3 {
		t.Fatal(w)
	}
	path := "workloads/" + w["id"].(string)
	b.call("PATCH", path, `{"spec_json":{"exec_start":"/usr/bin/node app.js","working_dir":"bin","run_user":"app","restart_policy":"always"}}`, 200)
	for _, bad := range []string{`{"spec_json":{"exec_start":"+/bin/app"}}`, `{"spec_json":{"exec_start":"a\nUser=root"}}`, `{"spec_json":{"exec_start":"app","args":[]}}`, `{"spec_json":{"exec_start":"app","extra_unit_options":{}}}`, `{"spec_json":{"exec_start":"app","working_dir":"bin/server"}}`, `{"spec_json":{"exec_start":"app","schedule":"daily"}}`, `{"desired_state":"disabled"}`} {
		b.call("PATCH", path, bad, 400)
	}
	b.call("POST", path+"/actions/trigger", "", 400)
}

func TestM6TimerProject(t *testing.T) {
	b := binaryFixture(t)
	w := b.call("POST", "workloads", systemdDraft("systemd_timer", "nightly", "enabled", map[string]any{"exec_start": "/bin/date", "schedule_type": "cron", "schedule": "17 3 13 * mon"}), 201)
	spec := w["spec_json"].(map[string]any)
	if spec["working_dir"] != "." || spec["persistent"] != true || spec["schedule_type"] != "cron" || len(spec) != 5 {
		t.Fatal(spec)
	}
	path := "workloads/" + w["id"].(string)
	w = b.call("PATCH", path, `{"desired_state":"disabled","spec_json":{"exec_start":"/bin/sh ./job.sh","schedule_type":"on_calendar","schedule":"daily","persistent":false}}`, 200)
	if w["spec_json"].(map[string]any)["persistent"] != false || w["desired_state"] != "disabled" {
		t.Fatal(w)
	}
	for _, bad := range []string{
		`{"schedule_type":"cron","schedule":"0 * * * *","script_content":"date"}`,
		`{"exec_start":"date","schedule":"daily"}`,
		`{"exec_start":"date","schedule_type":"cron","schedule":"* * * *"}`,
		`{"exec_start":"date","schedule_type":"cron","schedule":"0\t0 * * *"}`,
		`{"exec_start":"date","schedule_type":"on_calendar","schedule":"daily\nUnit=other"}`,
		`{"exec_start":"date","schedule_type":"on_calendar","schedule":"daily","restart_policy":"always"}`,
		`{"exec_start":"date","schedule_type":"on_calendar","schedule":"daily","working_dir":"../bin"}`,
	} {
		b.call("PATCH", path, `{"spec_json":`+bad+"}", 400)
	}
	b.call("POST", path+"/actions/restart", "", 400)
	b.call("POST", path+"/actions/trigger", "", 409)
	if _, err := b.db.Exec("UPDATE workloads SET remote_touched=1,runtime_json=json_object('Incomplete',json('true')) WHERE id=?", w["id"]); err != nil {
		t.Fatal(err)
	}
	for _, action := range []string{"start", "trigger"} {
		result := b.call("POST", path+"/actions/"+action, "", 409)
		if result["details"].(map[string]any)["reason"] != "sync_incomplete" {
			t.Fatal(result)
		}
	}
}
