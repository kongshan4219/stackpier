package api_test

import (
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/kongshan4219/stackpier/internal/api"
	"github.com/kongshan4219/stackpier/internal/backup"
	"github.com/kongshan4219/stackpier/internal/config"
	"github.com/kongshan4219/stackpier/internal/workload/driver"
)

// The old server, workload and template do not exist in the management DB.
// Only a replica in a separate directory still has data and deployment bytes.
func TestLibraryRestoreFromReplicaWithDeletedSource(t *testing.T) {
	ctx := t.Context()
	host := &exportHost{deadlineHost: deadlineHost{site: driver.Site{Unit: "absent"}, deadline: map[string]time.Time{}, attempts: map[string]int{}}}
	b := projectFixtureWithHost(t, host, config.Config{TaskMaxConcurrency: 1})
	root := filepath.Dir(b.root)
	cfg := config.Config{DataDir: root, WorkloadBackupDir: filepath.Join(root, "primary"), BackupLimits: config.DefaultBackupLimits(),
		BackupDestinations: []config.BackupDestination{{ID: "other", Kind: "directory", Path: filepath.Join(root, "other"), MinFreeBytes: 1}}}
	cfg.BackupLimits.MinFreeBytes = 1
	for _, path := range []string{cfg.WorkloadBackupDir, cfg.BackupDestinations[0].Path} {
		if err := os.Mkdir(path, 0700); err != nil {
			t.Fatal(err)
		}
	}
	l, err := backup.OpenLibrary(ctx, b.db, cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	b.rt.Operations.SetBackupLibrary(l)
	b.handler = api.NewRouter("key", nil, func(m *http.ServeMux) {
		api.RegisterSystemdRoutes(m, b.rt)
		api.RegisterBackupWorkloadRoutes(m, b.rt, l)
	})
	newServer := uuid.NewString()
	if _, err = b.db.Exec("UPDATE servers SET id=?,host_key_fingerprint='fixture' WHERE id='s'", newServer); err != nil {
		t.Fatal(err)
	}
	record := backup.Record{AttemptID: uuid.NewString(), BatchID: uuid.NewString(), PlanID: uuid.NewString(), ServerID: uuid.NewString(), WorkloadID: uuid.NewString(), TemplateID: uuid.NewString(), TemplateName: "deleted-template", Version: 9, DeployedRevision: 7, ContentMode: "disaster", MethodID: "copy", FormatID: "app", FormatVersion: 1}
	values := map[string]string{
		"data/value":                     "fixture",
		"template/stackpier-backup.json": backupDraftDefinition,
		"template/bin/server":            "application",
		"config.json":                    `{"type":"binary","spec_json":{"executable":"bin/server","args":[]},"env_json":{"TOKEN":"saved-value"},"desired_state":"running"}`,
	}
	file := func(path string) backup.Entry {
		v := values[path]
		return backup.Entry{Type: "file", Path: path, Size: int64(len(v)), Mode: 0644, SHA256: fmt.Sprintf("%x", sha256.Sum256([]byte(v)))}
	}
	data := []backup.Entry{{Type: "directory", Path: "data", Mode: 0700}, file("data/value")}
	deployment := []backup.Entry{file("config.json"), {Path: "template/bin", Type: "directory", Mode: 0755}, file("template/bin/server"), file("template/stackpier-backup.json")}
	saved, err := l.Save(ctx, record, data, deployment, func(section string, index int, w io.Writer) error {
		files := data
		if section == "deployment" {
			files = deployment
		}
		_, e := io.WriteString(w, values[files[index].Path])
		return e
	})
	if err != nil {
		t.Fatal(err)
	}
	a, err := l.Archive(ctx, record.PlanID, record.BatchID, backup.Rule{ID: uuid.NewString(), MemberIDs: []string{"old"}, Compression: "gzip"}, map[string]string{"old": saved.ID})
	if err != nil {
		t.Fatal(err)
	}
	replica, err := l.Copy(ctx, a.ID, "other")
	if err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{saved.Objects[0].Path, a.Path} {
		dir := filepath.Join(cfg.WorkloadBackupDir, path)
		if err = os.Rename(dir, dir+"-offline"); err != nil {
			t.Fatal(err)
		}
	}
	await := func(id, status string) backup.Operation {
		t.Helper()
		for until := time.Now().Add(12 * time.Second); time.Now().Before(until); {
			result, e := l.Operation(ctx, id)
			if e != nil {
				t.Fatal(e)
			}
			if result.Status == status {
				return result
			}
			if result.Status != "queued" && result.Status != "running" {
				t.Fatal(result)
			}
			time.Sleep(10 * time.Millisecond)
		}
		t.Fatal("timed out waiting for operation")
		return backup.Operation{}
	}
	op, err := l.Verify(ctx, saved.ID)
	if err != nil {
		t.Fatal(err)
	}
	await(op, "failed")
	reader, err := l.Open(ctx, saved.ID)
	if err != nil {
		t.Fatal(err)
	}
	if reader.Object.ID != replica.ID || reader.Record.Status != "available" {
		t.Fatal("did not select surviving replica")
	}
	if err = reader.Close(); err != nil {
		t.Fatal(err)
	}
	path := "workload-backups/" + saved.ID
	preview := b.call("POST", path+"/template-preview", `{"template_name":"restored-only"}`, 200)
	request := b.call("POST", path+"/recover-template", fmt.Sprintf(`{"template_name":"restored-only","confirm_token":"%v"}`, preview["confirm_token"]), 202)
	recovered := await(request["operation_id"].(string), "succeeded").ResultID
	if recovered == "" || recovered == record.TemplateID {
		t.Fatal("reused deleted template identity")
	}
	var version int64
	if err = b.db.QueryRow("SELECT latest_version FROM project_templates WHERE template_id=?", recovered).Scan(&version); err != nil {
		t.Fatal(err)
	}
	route := "project-templates/" + recovered
	def := b.call("GET", fmt.Sprintf("%s/versions/%d/backup-definition", route, version), "", 200)
	if def["enabled"] != false || def["valid"] != true {
		t.Fatal("recovered template skipped review")
	}
	approval := map[string]any{"version": version, "revision": 0, "digest": def["digest"]}
	raw, _ := json.Marshal(approval)
	approval["confirm_token"] = b.call("POST", route+"/backup-definition/preview", string(raw), 200)["confirm_token"]
	raw, _ = json.Marshal(approval)
	b.call("POST", route+"/backup-definition/enable", string(raw), 200)
	options := b.call("GET", path+"/restore-options", "", 200)
	if options["snapshot_available"] != false || len(options["candidates"].([]any)) != 1 {
		t.Fatal(options)
	}
	draft := fmt.Sprintf(`{"server_id":"%s","type":"binary","template_id":"%s","slug":"restored","name":"restored","desired_state":"running","config_source":"disaster","initial_backup":{"backup_id":"%s","target_version":%d,"restore_profile_id":"app"}}`, newServer, recovered, saved.ID, version)
	created := b.call("POST", "workloads", draft, 201)
	if created["id"] == record.WorkloadID || created["env_json"].(map[string]any)["TOKEN"] != "saved-value" {
		t.Fatal("incorrect target identity or saved configuration")
	}
	target := "workloads/" + created["id"].(string)
	release := b.call("POST", target+"/deploy-preview", "", 200)
	if release["restore"] == nil || release["deploy_token"] == nil {
		t.Fatal(release)
	}
	accepted := b.call("POST", target+"/actions/deploy", fmt.Sprintf(`{"deploy_token":"%v"}`, release["deploy_token"]), 202)
	b.waitBackupTask(accepted["task_id"].(string), "succeeded")
	if status := b.call("GET", target+"/restore", "", 200); status["phase"] != "consumed" || host.writes.Load() != 1 {
		t.Fatalf("phase=%v writes=%d", status["phase"], host.writes.Load())
	}
}
