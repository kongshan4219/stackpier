package api_test

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/kongshan4219/stackpier/internal/backup"
	"github.com/kongshan4219/stackpier/internal/config"
	"github.com/kongshan4219/stackpier/internal/workload/driver"
)

func (b *binaryAPI) waitBackupTask(id, status string) {
	b.t.Helper()
	for range 400 {
		detail := b.call("GET", "tasks/"+id, "", 200)
		if detail["status"] == status {
			return
		}
		if detail["status"] == "failed" || detail["status"] == "succeeded" {
			b.t.Fatal(detail)
		}
		time.Sleep(10 * time.Millisecond)
	}
	b.t.Fatal("task timed out")
}

func TestDeployPreviewReportsChangedApprovals(t *testing.T) {
	host := &deadlineHost{site: driver.Site{Unit: "absent"}, deadline: map[string]time.Time{}, attempts: map[string]int{}}
	b := projectFixtureWithHost(t, host, config.Config{TaskMaxConcurrency: 1})
	b.registerBackupAPI()
	if _, err := b.db.Exec("UPDATE servers SET host_key_fingerprint='fixture' WHERE id='s'"); err != nil {
		t.Fatal(err)
	}
	for name, data := range map[string]string{backup.BackupScriptFile: "#!/bin/sh\necho first\n"} {
		if err := os.WriteFile(filepath.Join(b.templatePath("one"), name), []byte(data), 0644); err != nil {
			t.Fatal(err)
		}
	}
	b.add("one", "v2")
	w := b.call("POST", "workloads", binaryDraft, 201)
	tplID := w["template_id"].(string)
	ver := int64(w["validated_version"].(float64))
	b.enableAndApproveTemplate(t, tplID, ver, "root", false, []string{"TOKEN"})

	wid := w["id"].(string)
	path := "workloads/" + wid
	preview := b.call("POST", path+"/deploy-preview", "", 200)
	id := b.call("POST", path+"/actions/deploy", fmt.Sprintf(`{"deploy_token":"%v"}`, preview["deploy_token"]), 202)["task_id"].(string)
	b.waitBackupTask(id, "succeeded")

	source, err := b.rt.Operations.PlannedSource(t.Context(), wid)
	if err != nil {
		t.Fatal(err)
	}
	member, _ := json.Marshal(backup.Member{WorkloadID: wid, Source: source})
	if _, err = b.db.Exec(`INSERT INTO backup_plans(id,revision,name,enabled,plan_json,cursor,created_at) VALUES('p',1,'nightly',1,'{}','','');
		INSERT INTO backup_members(plan_id,member_id,workload_id,member_json) VALUES('p','m',?,?)`, wid, string(member)); err != nil {
		t.Fatal(err)
	}
	b.call("PATCH", path, `{"env_json":{"TOKEN":"rotated"}}`, 200)
	b.add("one", "v3")
	// Approve v3 so the plan sees an approved target with matching security config? Wait:
	// new version changes template_version digest so backup_impact MUST report approval_required until approved.
	preview = b.call("POST", path+"/deploy-preview", "", 200)
	impact, ok := preview["backup_impact"].(map[string]any)
	if !ok || impact["affected_plans"] != float64(1) || preview["deploy_token"] == nil {
		t.Fatal("expected backup_impact on new unapproved version:", preview)
	}
	plan := impact["plans"].([]any)[0].(map[string]any)
	if plan["name"] != "nightly" || plan["reason"] != "approval_required" {
		t.Fatal(plan)
	}
	id = b.call("POST", path+"/actions/deploy", fmt.Sprintf(`{"deploy_token":"%v"}`, preview["deploy_token"]), 202)["task_id"].(string)
	b.waitBackupTask(id, "succeeded")
}

func TestBackupOptionsReflectTemplateApprovalAndLimits(t *testing.T) {
	host := &deadlineHost{site: driver.Site{Unit: "absent"}, deadline: map[string]time.Time{}, attempts: map[string]int{}}
	b := projectFixtureWithHost(t, host, config.Config{TaskMaxConcurrency: 1})
	b.registerBackupAPI()
	if _, err := b.db.Exec("UPDATE servers SET host_key_fingerprint='fixture' WHERE id='s'"); err != nil {
		t.Fatal(err)
	}
	writeV2Scripts(t, b.templatePath("one"), false)
	b.add("one", "v2")
	w := b.call("POST", "workloads", binaryDraft, 201)
	wid := w["id"].(string)
	tplID := w["template_id"].(string)
	ver := int64(w["validated_version"].(float64))
	path := "workloads/" + wid

	// Deploy before approving template.
	preview := b.call("POST", path+"/deploy-preview", "", 200)
	id := b.call("POST", path+"/actions/deploy", fmt.Sprintf(`{"deploy_token":"%v"}`, preview["deploy_token"]), 202)["task_id"].(string)
	b.waitBackupTask(id, "succeeded")

	opts := b.call("GET", path+"/backup-options", "", 200)
	if opts["supported"] != false {
		t.Fatalf("expected unsupported before template config+approval: %v", opts)
	}

	checkApproval := func(reason string) {
		t.Helper()
		options := b.call("GET", path+"/backup-options", "", 200)
		if options["reason"] != reason {
			t.Errorf("options reason=%v, want %s", options["reason"], reason)
		}
		view := b.call("POST", path+"/backup-preview", "{}", 200)
		blockers := view["blockers"].([]any)
		if len(blockers) == 0 || blockers[0].(map[string]any)["reason"] != reason || view["confirm_token"] != nil {
			t.Errorf("expected blocker %s, got %v", reason, blockers)
		}
		failure := b.call("POST", path+"/backups", "{}", 409)
		if failure["code"] != "CONFLICT" || failure["details"].(map[string]any)["reason"] != reason {
			t.Errorf("expected %s, got %v", reason, failure)
		}
	}
	b.call("PUT", "project-templates/"+tplID+"/backup-config", `{"revision":0,"enabled":true,"run_as":"root","env_names":[],"timeout_sec":300,"max_bytes":1048576}`, 200)
	checkApproval("approval_required")
	b.enableAndApproveTemplate(t, tplID, ver, "root", false, nil)
	opts = b.call("GET", path+"/backup-options", "", 200)
	if opts["supported"] != true || opts["source"] == nil {
		t.Fatalf("expected supported after approval: %v", opts)
	}
	// Changing run_as invalidates approval and disables backup-options until re-approved.
	b.call("PUT", "project-templates/"+tplID+"/backup-config", `{"revision":2,"enabled":true,"run_as":"nobody","env_names":[],"timeout_sec":300,"max_bytes":1048576}`, 200)
	opts = b.call("GET", path+"/backup-options", "", 200)
	if opts["supported"] != false {
		t.Fatalf("expected unsupported after run_as change: %v", opts)
	}
	checkApproval("approval_stale")
	approval := opts["approval"].(map[string]any)
	if approval["status"] != "stale" {
		t.Fatalf("expected stale approval status: %v", approval)
	}
}
