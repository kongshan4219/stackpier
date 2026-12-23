package api_test

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/kongshan4219/stackpier/internal/api"
	"github.com/kongshan4219/stackpier/internal/backup"
	"github.com/kongshan4219/stackpier/internal/config"
	"github.com/kongshan4219/stackpier/internal/workload/driver"
)

func writeV2Scripts(t *testing.T, dir string, withRestore bool) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(dir, backup.BackupScriptFile), []byte("#!/bin/sh\necho ok > \"$STACKPIER_BACKUP_DIR/data.txt\"\n"), 0644); err != nil {
		t.Fatal(err)
	}
	if withRestore {
		if err := os.WriteFile(filepath.Join(dir, backup.RestoreScriptFile), []byte("#!/bin/sh\ncp \"$STACKPIER_BACKUP_DIR/data.txt\" \"$STACKPIER_PROJECT_DIR/data.txt\"\n"), 0644); err != nil {
			t.Fatal(err)
		}
	}
}

func (b *binaryAPI) enableAndApproveTemplate(t *testing.T, templateID string, version int64, runAs string, containerAccess bool, envNames []string) map[string]any {
	t.Helper()
	base := "project-templates/" + templateID
	cur := b.call("GET", base+"/backup-config", "", 200)
	curCfg := cur["config"].(map[string]any)
	rev := int(curCfg["revision"].(float64))
	if envNames == nil {
		envNames = []string{}
	}
	putBody, _ := json.Marshal(map[string]any{
		"revision":         rev,
		"enabled":          true,
		"run_as":           runAs,
		"requires_running": false,
		"container_access": containerAccess,
		"env_names":        envNames,
		"timeout_sec":      300,
		"max_bytes":        10 << 20,
	})
	b.call("PUT", base+"/backup-config", string(putBody), 200)
	preview := b.call("POST", fmt.Sprintf("%s/versions/%d/backup-approval/preview", base, version), "{}", 200)
	if preview["confirm_token"] == nil {
		t.Fatalf("expected confirm_token in approval preview: %v", preview)
	}
	return b.call("POST", fmt.Sprintf("%s/versions/%d/backup-approval", base, version), fmt.Sprintf(`{"confirm_token":"%v"}`, preview["confirm_token"]), 200)
}

func TestBackupUnknownClaimBlocksWorkloadActions(t *testing.T) {
	b := binaryFixture(t)
	b.rt.Tasks.Pause()
	w := b.call("POST", "workloads", binaryDraft, 201)
	id := w["id"].(string)
	if _, err := b.db.Exec(`INSERT INTO backup_claims(workload_id,operation_id,server_id,reason,exporting) VALUES(?,'op1','s','export',1)`, id); err != nil {
		t.Fatal(err)
	}
	path := "workloads/" + id
	token := b.call("POST", path+"/deploy-preview", "", 200)["deploy_token"]
	err := b.call("POST", path+"/actions/deploy", fmt.Sprintf(`{"deploy_token":"%v"}`, token), 409)
	if err["code"] != "WORKLOAD_BUSY" {
		t.Fatal(err)
	}
	b.call("PATCH", path, `{"name":"edited"}`, 409)
	b.call("DELETE", path, "", 409)
	b.call("POST", path+"/actions/backup", "{}", 400)
}

func TestRestoreDraftUsesHistoricalSnapshotAndPinsChain(t *testing.T) {
	b := binaryFixture(t)
	lib := b.registerBackupAPI()
	b.rt.Tasks.Pause()
	var template string
	var v int64
	writeV2Scripts(t, b.templatePath("one"), true)
	b.add("one", "v2")
	if err := b.db.QueryRow("SELECT template_id,latest_version FROM project_templates WHERE template_name='one'").Scan(&template, &v); err != nil {
		t.Fatal(err)
	}
	b.add("one", "v3")
	b.enableAndApproveTemplate(t, template, v, "root", false, nil)
	sum := sha256.Sum256([]byte("payload"))
	saved, err := lib.Save(t.Context(), backup.Record{
		AttemptID: uuid.NewString(), BatchID: uuid.NewString(),
		WorkloadID: uuid.NewString(), ServerID: uuid.NewString(),
		TemplateID: template, Version: v,
	}, []backup.Entry{{Type: "file", Path: "data.txt", Size: 7, SHA256: fmt.Sprintf("%x", sum)}}, func(_ string, _ int, w io.Writer) error {
		_, e := io.WriteString(w, "payload")
		return e
	})
	if err != nil {
		t.Fatal(err)
	}
	backupID := saved.ID
	// Invalid extract_subdir values must be rejected.
	for _, bad := range []string{"../escape", "/abs", "a/../b"} {
		badBody := fmt.Sprintf(`%s,"initial_backup":{"backup_id":"%s","target_version":%d,"restore_mode":"extract","extract_subdir":"%s"}}`, strings.TrimSuffix(binaryDraft, "}"), backupID, v, bad)
		b.call("POST", "workloads", badBody, 400)
	}
	// Conflict with existing template top-level path must be rejected.
	conflictBody := fmt.Sprintf(`%s,"initial_backup":{"backup_id":"%s","target_version":%d,"restore_mode":"extract","extract_subdir":"bin"}}`, strings.TrimSuffix(binaryDraft, "}"), backupID, v)
	b.call("POST", "workloads", conflictBody, 409)

	body := fmt.Sprintf(`%s,"initial_backup":{"backup_id":"%s","target_version":%d,"restore_mode":"script"}}`, strings.TrimSuffix(binaryDraft, "}"), backupID, v)
	w := b.call("POST", "workloads", body, 201)
	if w["validated_version"] != float64(v) {
		t.Fatal(w)
	}
	path := "workloads/" + w["id"].(string)
	countRefs := func(want int) {
		t.Helper()
		var refs int
		if err := b.db.QueryRow("SELECT count(*) FROM backup_refs WHERE holder_kind='restore' AND template_id=? AND version>=?", template, v).Scan(&refs); err != nil || refs != want {
			t.Fatal(refs, want, err)
		}
	}
	countRefs(2)
	b.add("two", "v1")
	b.add("two", "v2")
	b.call("PATCH", path, `{"template_name":"two","spec_json":{"executable":"bin/server"}}`, 409)
	countRefs(2)
	p := b.call("POST", path+"/deploy-preview", "", 200)
	if p["target_version"] != float64(v) || p["restore"] == nil || p["deploy_token"] == nil {
		t.Fatal(p)
	}
	expires, err := time.Parse(time.RFC3339, fmt.Sprint(p["expires_at"]))
	if err != nil || time.Until(expires) < 9*time.Minute || time.Until(expires) > 10*time.Minute {
		t.Fatal("restore preview expiry", expires, err)
	}
	hash, _, _ := strings.Cut(p["deploy_token"].(string), ".")
	b.call("POST", path+"/actions/deploy", fmt.Sprintf(`{"deploy_token":"%s.1.fake"}`, hash), 409)
	if _, err := b.db.Exec("UPDATE backup_restores SET phase='abandoned' WHERE workload_id=?", w["id"]); err != nil {
		t.Fatal(err)
	}
	abandoned := b.call("POST", path+"/deploy-preview", "", 200)
	if abandoned["deploy_token"] != nil || len(abandoned["conflicts"].([]any)) == 0 {
		t.Fatal("deployable abandoned restore", abandoned)
	}
	b.call("POST", path+"/actions/deploy", fmt.Sprintf(`{"deploy_token":"%v"}`, p["deploy_token"]), 409)
	b.call("PATCH", path, `{"clear_initial_backup":true}`, 409)
	if _, err := b.db.Exec("UPDATE backup_restores SET phase='bound' WHERE workload_id=?", w["id"]); err != nil {
		t.Fatal(err)
	}
	b.call("PATCH", path, `{"clear_initial_backup":true}`, 200)
	countRefs(0)
	b.call("POST", path+"/actions/deploy", fmt.Sprintf(`{"deploy_token":"%v"}`, p["deploy_token"]), 409)
	b.call("PATCH", path, fmt.Sprintf(`{"initial_backup":{"backup_id":"%s","target_version":%d,"restore_mode":"extract","extract_subdir":"restore-data"}}`, backupID, v), 200)
	p = b.call("POST", path+"/deploy-preview", "", 200)
	b.call("POST", path+"/actions/deploy", fmt.Sprintf(`{"deploy_token":"%v"}`, p["deploy_token"]), 202)
	b.call("PATCH", path, `{"clear_initial_backup":true}`, 409)
	countRefs(2)
}

func TestTemplateDeletionReportsBackupImpact(t *testing.T) {
	b := binaryFixture(t)
	var id string
	var version int64
	if err := b.db.QueryRow("SELECT template_id,latest_version FROM project_templates WHERE template_name='one'").Scan(&id, &version); err != nil {
		t.Fatal(err)
	}
	path := "project-templates/" + id
	before := b.call("POST", path+"/delete-preview", "", 200)
	if _, err := b.db.Exec(`INSERT INTO workload_backups(id,source_kind,template_id,version,saved_at,manifest_digest,archive_digest,entry_count,size_bytes,status,metadata_json) VALUES('b1','import',?,?,'',?,?,1,123,'available','{}')`, id, version, strings.Repeat("a", 64), strings.Repeat("a", 64)); err != nil {
		t.Fatal(err)
	}
	after := b.call("POST", path+"/delete-preview", "", 200)
	if after["backup_impact"] == nil || after["delete_token"] == before["delete_token"] {
		t.Fatal(after)
	}
	b.call("DELETE", path, fmt.Sprintf(`{"confirm_template_name":"one","delete_token":"%s"}`, before["delete_token"]), 409)
	cleanup := b.call("POST", path+"/cleanup-preview", "", 200)
	if cleanup["backup_impact"] == nil || cleanup["requires_confirmation"] != true || cleanup["confirm_token"] == nil {
		t.Fatal(cleanup)
	}
	b.call("POST", path+"/cleanup", "", 409)
	b.add("one", "v2")
	b.call("POST", path+"/cleanup", fmt.Sprintf(`{"confirm_token":"%s"}`, cleanup["confirm_token"]), 409)
	cleanup = b.call("POST", path+"/cleanup-preview", "", 200)
	if _, err := b.db.Exec("UPDATE workload_backups SET id='b2' WHERE id='b1'"); err != nil {
		t.Fatal(err)
	}
	b.call("POST", path+"/cleanup", fmt.Sprintf(`{"confirm_token":"%s"}`, cleanup["confirm_token"]), 409)
	cleanup = b.call("POST", path+"/cleanup-preview", "", 200)
	b.call("POST", path+"/cleanup", fmt.Sprintf(`{"confirm_token":"%s"}`, cleanup["confirm_token"]), 202)
}

func TestBackupPublicationUsesDeployedInputs(t *testing.T) {
	host := &deadlineHost{site: driver.Site{Unit: "absent"}, deadline: map[string]time.Time{}, attempts: map[string]int{}}
	b := projectFixtureWithHost(t, host, config.Config{TaskMaxConcurrency: 1})
	writeV2Scripts(t, b.templatePath("one"), false)
	b.add("one", "v2")
	w := b.call("POST", "workloads", binaryDraft, 201)
	if _, err := b.db.Exec(`INSERT INTO backup_template_configs(template_id,revision,enabled,run_as,requires_running,container_access,env_names_json,timeout_sec,max_bytes,updated_at) VALUES(?,1,1,'root',0,0,'[]',600,1048576,'')`, w["template_id"]); err != nil {
		t.Fatal(err)
	}
	path := "workloads/" + w["id"].(string)
	preview := b.call("POST", path+"/deploy-preview", "", 200)
	id := b.call("POST", path+"/actions/deploy", fmt.Sprintf(`{"deploy_token":"%v"}`, preview["deploy_token"]), 202)["task_id"].(string)
	for i := 0; i < 300; i++ {
		task := b.call("GET", "tasks/"+id, "", 200)
		if task["status"] == "succeeded" {
			break
		}
		if task["status"] == "failed" || i == 299 {
			t.Fatal(task)
		}
		time.Sleep(10 * time.Millisecond)
	}
	b.call("PATCH", path, `{"env_json":{"TOKEN":"edited"}}`, 200)
	var env string
	if err := b.db.QueryRow("SELECT env_json FROM backup_publications WHERE task_id=? AND revision=1", id).Scan(&env); err != nil || !strings.Contains(env, "private") || strings.Contains(env, "edited") {
		t.Fatal(err)
	}
}

func (b *binaryAPI) registerBackupAPI() *backup.Library {
	b.t.Helper()
	root := filepath.Dir(b.root)
	cfg := config.Config{DataDir: root, WorkloadBackupDir: filepath.Join(root, "lib"), BackupLimits: config.DefaultBackupLimits()}
	cfg.BackupLimits.MinFreeBytes = 1
	if err := os.Mkdir(cfg.WorkloadBackupDir, 0700); err != nil {
		b.t.Fatal(err)
	}
	l, err := backup.OpenLibrary(b.t.Context(), b.db, cfg)
	if err != nil {
		b.t.Fatal(err)
	}
	b.t.Cleanup(func() { l.Close() })
	l.SetTemplates(b.rt.Projects)
	b.rt.Operations.SetBackupLibrary(l)
	b.handler = api.NewRouter("key", nil, func(m *http.ServeMux) {
		api.RegisterSystemdRoutes(m, b.rt)
		api.RegisterBackupWorkloadRoutes(m, b.rt, l)
		api.RegisterBackupLibraryRoutes(m, l)
		api.RegisterBackupPlanRoutes(m, backup.NewController(b.db, l, cfg, b.rt.Operations))
	})
	return l
}

func TestM7EmptyBackupResponse(t *testing.T) {
	b := binaryFixture(t)
	lib := b.registerBackupAPI()
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	if err := tar.NewWriter(gz).Close(); err != nil {
		t.Fatal(err)
	}
	if err := gz.Close(); err != nil {
		t.Fatal(err)
	}
	rec := backup.Record{AttemptID: uuid.NewString(), BatchID: uuid.NewString(), WorkloadID: uuid.NewString(), ServerID: uuid.NewString(), TemplateID: uuid.NewString(), Version: 1}
	_, err := lib.SaveFromArchive(t.Context(), rec, fmt.Sprintf("%x", sha256.Sum256(buf.Bytes())), int64(buf.Len()), 0, 1<<20, func(w io.Writer) error {
		_, e := w.Write(buf.Bytes())
		return e
	})
	out := httptest.NewRecorder()
	api.WriteError(out, err)
	var response struct {
		Error struct {
			Code    string
			Details struct{ Reason string }
		}
	}
	if err := json.Unmarshal(out.Body.Bytes(), &response); err != nil || out.Code != 422 || response.Error.Code != "BACKUP_INCOMPATIBLE" || response.Error.Details.Reason != "empty_backup" {
		t.Fatalf("unexpected response: %d %s", out.Code, out.Body)
	}

	// Asynchronous exports expose the same reason on the batch member and attempt.
	reason := response.Error.Details.Reason
	itemID := uuid.NewString()
	if _, err := b.db.Exec(`INSERT INTO backup_batches(id,plan_revision,trigger,status,snapshot_json,created_at) VALUES(?,1,'manual','failed','{}','')`, rec.BatchID); err != nil {
		t.Fatal(err)
	}
	if _, err := b.db.Exec(`INSERT INTO backup_items(id,batch_id,member_id,workload_id,server_id,status,source_json,reason) VALUES(?,?,'m',?,?,'failed','{}',?)`, itemID, rec.BatchID, rec.WorkloadID, rec.ServerID, reason); err != nil {
		t.Fatal(err)
	}
	if _, err := b.db.Exec(`INSERT INTO backup_attempts(id,item_id,seq,created_at,updated_at,run_json,stage,reason) VALUES(?,?,1,'','','{}','failed',?)`, rec.AttemptID, itemID, reason); err != nil {
		t.Fatal(err)
	}
	batch := b.call("GET", "backup-batches/"+rec.BatchID, "", 200)
	item := batch["items"].([]any)[0].(map[string]any)
	attempt := item["attempts"].([]any)[0].(map[string]any)
	if item["reason"] != reason || attempt["reason"] != reason {
		t.Fatal(batch)
	}
}

func TestM7TemplateBackupConfigAndApproval(t *testing.T) {
	b := binaryFixture(t)
	b.registerBackupAPI()
	writeV2Scripts(t, b.templatePath("one"), true)
	b.add("one", "v2")
	var id string
	var version int64
	if err := b.db.QueryRow("SELECT template_id,latest_version FROM project_templates WHERE template_name='one'").Scan(&id, &version); err != nil {
		t.Fatal(err)
	}
	base := "project-templates/" + id

	// Initial GET returns defaults and unavailable/required status for versions.
	view := b.call("GET", base+"/backup-config", "", 200)
	cfg := view["config"].(map[string]any)
	if cfg["enabled"] != false || cfg["run_as"] != "root" {
		t.Fatalf("unexpected defaults: %v", cfg)
	}

	// Forbidden env names must be rejected with 400 env_forbidden.
	for _, badEnv := range []string{"LD_PRELOAD", "STACKPIER_TOKEN", "PATH", "PYTHONHOME"} {
		res := b.call("PUT", base+"/backup-config", fmt.Sprintf(`{"revision":0,"enabled":true,"run_as":"root","env_names":["%s"],"timeout_sec":300,"max_bytes":1048576}`, badEnv), 400)
		details, _ := res["details"].(map[string]any)
		if details["reason"] != "env_forbidden" {
			t.Fatalf("%s: expected env_forbidden, got %v", badEnv, res)
		}
	}

	// Exceeding global timeout_sec limit must fail with 400.
	b.call("PUT", base+"/backup-config", `{"revision":0,"enabled":true,"run_as":"root","env_names":[],"timeout_sec":99999999,"max_bytes":1048576}`, 400)

	// Valid save increments revision to 1.
	saved := b.call("PUT", base+"/backup-config", `{"revision":0,"enabled":true,"run_as":"root","requires_running":false,"container_access":false,"env_names":["APP_TOKEN"],"timeout_sec":300,"max_bytes":1048576}`, 200)
	if saved["revision"] != float64(1) {
		t.Fatalf("expected revision 1, got %v", saved)
	}
	// Stale revision must fail with 409.
	b.call("PUT", base+"/backup-config", `{"revision":0,"enabled":true,"run_as":"root","env_names":["APP_TOKEN"],"timeout_sec":300,"max_bytes":1048576}`, 409)

	// Preview must not write backup store usage marker until explicit approval.
	preview := b.call("POST", fmt.Sprintf("%s/versions/%d/backup-approval/preview", base, version), "{}", 200)
	if preview["confirm_token"] == nil {
		t.Fatal(preview)
	}
	appCfg := config.Config{DataDir: filepath.Dir(b.root)}
	if marker, _ := appCfg.BackupStoreID(); marker != "" {
		t.Fatal("preview marked backup used")
	}
	rec := b.call("POST", fmt.Sprintf("%s/versions/%d/backup-approval", base, version), fmt.Sprintf(`{"confirm_token":"%v"}`, preview["confirm_token"]), 200)
	if rec["has_backup_script"] != true || rec["has_restore_script"] != true {
		t.Fatal(rec)
	}
	if marker, _ := appCfg.BackupStoreID(); marker == "" {
		t.Fatal("missing backup usage marker after approval")
	}

	// Re-using consumed/stale token fails with 409.
	b.call("POST", fmt.Sprintf("%s/versions/%d/backup-approval", base, version), fmt.Sprintf(`{"confirm_token":"%v"}`, preview["confirm_token"]), 409)

	// Operational tuning (timeout_sec, max_bytes, requires_running) MUST NOT trigger re-approval.
	b.call("PUT", base+"/backup-config", `{"revision":1,"enabled":true,"run_as":"root","requires_running":true,"container_access":false,"env_names":["APP_TOKEN"],"timeout_sec":600,"max_bytes":2097152}`, 200)
	view = b.call("GET", base+"/backup-config", "", 200)
	findVer := func(v int64) map[string]any {
		for _, item := range view["versions"].([]any) {
			m := item.(map[string]any)
			if int64(m["template_version"].(float64)) == v {
				return m
			}
		}
		t.Fatalf("version %d not found in %v", v, view["versions"])
		return nil
	}
	if st := findVer(version); st["status"] != "approved" {
		t.Fatalf("operational tuning invalidated approval: %v", st)
	}

	// Security config change (run_as, container_access, env_names) MUST trigger stale with exact reasons.
	b.call("PUT", base+"/backup-config", `{"revision":2,"enabled":true,"run_as":"appuser","requires_running":true,"container_access":true,"env_names":["APP_TOKEN","EXTRA_KEY"],"timeout_sec":600,"max_bytes":2097152}`, 200)
	view = b.call("GET", base+"/backup-config", "", 200)
	st := findVer(version)
	if st["status"] != "stale" {
		t.Fatalf("expected stale after security change: %v", st)
	}
	var reasons []string
	for _, r := range st["reasons"].([]any) {
		reasons = append(reasons, r.(string))
	}
	for _, want := range []string{"run_as", "container_access", "env_names"} {
		if !slices.Contains(reasons, want) {
			t.Fatalf("expected stale reason %q in %v", want, reasons)
		}
	}
}

func TestM7FrozenLegacyAndSwitchV2(t *testing.T) {
	b := binaryFixture(t)
	lib := b.registerBackupAPI()
	ctx := t.Context()

	// Save a real archive on disk first.
	dumpSum := sha256.Sum256([]byte("test\n\n"))
	saved, err := lib.Save(ctx, backup.Record{
		AttemptID: uuid.NewString(), BatchID: uuid.NewString(),
		WorkloadID: uuid.NewString(), ServerID: uuid.NewString(), TemplateID: uuid.NewString(), Version: 1,
	}, []backup.Entry{{Type: "file", Path: "dump.sql", Size: 6, SHA256: fmt.Sprintf("%x", dumpSum)}}, func(_ string, _ int, w io.Writer) error {
		_, e := io.WriteString(w, "test\n\n")
		return e
	})
	if err != nil {
		t.Fatal(err)
	}
	archivePath := filepath.Join(filepath.Dir(b.root), "lib", saved.Objects[0].Path)
	if _, err := os.Stat(archivePath); err != nil {
		t.Fatalf("expected archive on disk: %v", err)
	}

	// Put backup system into frozen_legacy mode.
	if _, err := b.db.Exec(`UPDATE backup_system_state SET mode='frozen_legacy', legacy_detected_at='2026-12-01T00:00:00Z', legacy_summary_json='{"workload_backups":1}' WHERE id=1`); err != nil {
		t.Fatal(err)
	}

	status := b.call("GET", "backup-system/status", "", 200)
	if status["mode"] != "frozen_legacy" {
		t.Fatalf("expected frozen_legacy, got %v", status)
	}

	// Read and download MUST remain allowed while frozen.
	b.call("GET", "workload-backups/"+saved.ID, "", 200)
	dlPreview := b.call("POST", "workload-backups/"+saved.ID+"/download-preview", "{}", 200)
	if dlPreview["confirm_token"] == nil {
		t.Fatalf("expected download allowed in frozen mode: %v", dlPreview)
	}

	// Write actions MUST be blocked with 409 backup_legacy_frozen.
	var tplID string
	if err := b.db.QueryRow("SELECT template_id FROM project_templates WHERE template_name='one'").Scan(&tplID); err != nil {
		t.Fatal(err)
	}
	blocked := b.call("PUT", "project-templates/"+tplID+"/backup-config", `{"revision":0,"enabled":true,"run_as":"root","env_names":[],"timeout_sec":300,"max_bytes":1048576}`, 409)
	details, _ := blocked["details"].(map[string]any)
	if details["reason"] != backup.ErrReasonBackupLegacyFrozen {
		t.Fatalf("expected backup_legacy_frozen, got %v", blocked)
	}

	// Preview switch-v2.
	p := b.call("POST", "backup-system/switch-v2/preview", "{}", 200)
	token := p["confirm_token"]
	if token == nil {
		t.Fatalf("expected confirm_token from switch-v2/preview: %v", p)
	}

	// Missing confirmation checkbox or wrong phrase must fail with 400.
	b.call("POST", "backup-system/switch-v2", fmt.Sprintf(`{"confirm_exported":false,"confirm_phrase":"SWITCH_TO_V2","confirm_token":"%v"}`, token), 400)
	b.call("POST", "backup-system/switch-v2", fmt.Sprintf(`{"confirm_exported":true,"confirm_phrase":"WRONG","confirm_token":"%v"}`, token), 400)

	// Confirm explicit switch-v2.
	res := b.call("POST", "backup-system/switch-v2", fmt.Sprintf(`{"confirm_exported":true,"confirm_phrase":"SWITCH_TO_V2","confirm_token":"%v"}`, token), 200)
	if res["mode"] != "v2_active" {
		t.Fatalf("expected v2_active, got %v", res)
	}
	if len(res["preserved_archive_paths"].([]any)) == 0 {
		t.Fatalf("expected preserved_archive_paths, got %v", res)
	}
	// Legacy archive files MUST remain intact on disk!
	if _, err := os.Stat(archivePath); err != nil {
		t.Fatalf("switch-v2 deleted legacy archive file on disk: %v", err)
	}
	// Metadata table must be cleared.
	var count int
	if err := b.db.QueryRow("SELECT count(*) FROM workload_backups").Scan(&count); err != nil || count != 0 {
		t.Fatalf("expected legacy metadata cleared, count=%d err=%v", count, err)
	}
	// System status is now v2_active.
	if st := b.call("GET", "backup-system/status", "", 200); st["mode"] != "v2_active" {
		t.Fatalf("expected v2_active after switch, got %v", st)
	}
}

func TestM7VerifyRestorePersistsChecks(t *testing.T) {
	b := binaryFixture(t)
	b.registerBackupAPI()
	w := b.call("POST", "workloads", binaryDraft, 201)
	wid := w["id"].(string)
	tplID := w["template_id"].(string)
	now := time.Now().UTC().Format(time.RFC3339Nano)
	if _, err := b.db.Exec(`INSERT INTO workload_backups(id,source_kind,template_id,version,saved_at,manifest_digest,archive_digest,entry_count,size_bytes,status,metadata_json) VALUES('bk-v','import',?,1,'',?,?,1,10,'available','{}')`, tplID, strings.Repeat("a", 64), strings.Repeat("a", 64)); err != nil {
		t.Fatal(err)
	}
	if _, err := b.db.Exec(`INSERT INTO backup_restores(id,workload_id,backup_id,template_id,target_version,restore_mode,manifest_digest,phase,binding_digest,revision,consumed_at,awaiting_start,verification,created_at) VALUES('rs-v',?,'bk-v',?,1,'script',?,'consumed','bind',1,?,0,'unverified',?)`, wid, tplID, strings.Repeat("a", 64), now, now); err != nil {
		t.Fatal(err)
	}
	st := b.call("POST", "workloads/"+wid+"/restore/verification", `{"passed":true,"checks":["login","TOKEN=private"],"note":"ok private","revision":1}`, 200)
	if st["verification"] != "passed" {
		t.Fatalf("expected passed: %v", st)
	}
	checks := st["checks"].([]any)
	if len(checks) != 2 || checks[0] != "login" || strings.Contains(fmt.Sprint(checks[1]), "private") {
		t.Fatalf("unexpected checks: %v", checks)
	}
}
