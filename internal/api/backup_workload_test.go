package api_test

import (
	"bytes"
	"debug/elf"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/kongshan4219/stackpier/internal/api"
	"github.com/kongshan4219/stackpier/internal/backup"
	"github.com/kongshan4219/stackpier/internal/config"
	"github.com/kongshan4219/stackpier/internal/workload/driver"
)

const backupDraftDefinition = `{"schema_version":1,"methods":[{"id":"copy","name":"Copy","kind":"paths","sources":["data"],"run_as":"root","env_names":[],"timeout_sec":600,"max_bytes":1200000,"max_entries":10,"format_id":"app","format_version":1,"outputs":[{"path":"data","type":"directory","required":true,"allow_empty":false}]}],"restore_profiles":[{"id":"app","format_id":"app","format_version":1,"workload_types":["binary"],"compatibility":"app-1","mode":"copy_before_start","target":"work","owner":"root","permissions":448}]}`

func TestBackupProgramPortableUploadModes(t *testing.T) {
	b := binaryFixture(t)
	base := b.templatePath("one")
	raw := strings.Replace(backupDraftDefinition, `"kind":"paths","sources":["data"]`, `"kind":"program","entry":"exporter","dependencies":[]`, 1)
	if err := os.WriteFile(filepath.Join(base, backup.DefinitionFile), []byte(raw), 0644); err != nil {
		t.Fatal(err)
	}
	var image bytes.Buffer
	header := elf.Header64{Ident: [16]byte{0x7f, 'E', 'L', 'F', 2, 1, 1}, Type: uint16(elf.ET_EXEC), Machine: uint16(elf.EM_X86_64), Version: 1, Entry: 0x400000, Phoff: 64, Ehsize: 64, Phentsize: 56, Phnum: 1}
	segment := elf.Prog64{Type: uint32(elf.PT_LOAD), Flags: uint32(elf.PF_R | elf.PF_X), Vaddr: header.Entry, Filesz: 120, Memsz: 120, Align: 4096}
	for _, v := range []any{header, segment} {
		if err := binary.Write(&image, binary.LittleEndian, v); err != nil {
			t.Fatal(err)
		}
	}
	for i, data := range [][]byte{image.Bytes(), []byte("#!/bin/sh\n"), []byte("MZ..."), image.Bytes()[:65]} {
		if err := os.WriteFile(filepath.Join(base, "exporter"), data, 0644); err != nil {
			t.Fatal(err)
		}
		b.add("one", fmt.Sprint(i))
		var id string
		var v int64
		if err := b.db.QueryRow("SELECT template_id,latest_version FROM project_templates WHERE template_name='one'").Scan(&id, &v); err != nil {
			t.Fatal(err)
		}
		def, err := b.rt.Operations.Definition(t.Context(), id, v)
		if i == 0 && (err != nil || !def.Valid || def.Methods[0].Files[0].Mode != 0644) || i != 0 && (err == nil || def.Valid) {
			t.Fatal(i, err, def)
		}
	}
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
	b.rt.Tasks.Pause()
	var template string
	var v int64
	if err := os.WriteFile(filepath.Join(b.templatePath("one"), "stackpier-backup.json"), []byte(backupDraftDefinition), 0644); err != nil {
		t.Fatal(err)
	}
	b.add("one", "v2")
	if err := b.db.QueryRow("SELECT template_id,latest_version FROM project_templates WHERE template_name='one'").Scan(&template, &v); err != nil {
		t.Fatal(err)
	}
	b.add("one", "v3")
	if _, err := b.db.Exec(`INSERT INTO backup_template_settings(template_id,revision,version,declaration_digest,enabled_at) VALUES(?,1,?,'enabled','')`, template, v); err != nil {
		t.Fatal(err)
	}
	if _, err := b.db.Exec(`
    INSERT INTO workload_backups(id,source_kind,template_id,version,format,format_version,saved_at,manifest_digest,size_bytes,status,metadata_json) VALUES('import','import',?,?,'app',1,'',?,123,'available','{}')`, template, v, strings.Repeat("0", 64)); err != nil {
		t.Fatal(err)
	}
	body := fmt.Sprintf(`%s,"initial_backup":{"backup_id":"import","target_version":%d,"restore_profile_id":"app"}}`, strings.TrimSuffix(binaryDraft, "}"), v)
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
	// An older platform database can still contain the workload after the
	// independent journal records destruction of its source server.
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
	b.call("PATCH", path, fmt.Sprintf(`{"initial_backup":{"backup_id":"import","target_version":%d,"restore_profile_id":"app"}}`, v), 200)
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
	if _, err := b.db.Exec(`INSERT INTO workload_backups(id,source_kind,template_id,version,format,format_version,saved_at,manifest_digest,size_bytes,status,metadata_json) VALUES('b1','import',?,?,'app',1,'',?,123,'available','{}')`, id, version, strings.Repeat("a", 64)); err != nil {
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
	if err := os.WriteFile(filepath.Join(b.templatePath("one"), "stackpier-backup.json"), []byte(backupDraftDefinition), 0644); err != nil {
		t.Fatal(err)
	}
	b.add("one", "v2")
	w := b.call("POST", "workloads", binaryDraft, 201)
	if _, err := b.db.Exec(`INSERT INTO backup_template_settings(template_id,revision,version,declaration_digest,enabled_at) VALUES(?,1,?,'enabled','')`, w["template_id"], w["validated_version"]); err != nil {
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
	b.rt.Operations.SetBackupLibrary(l)
	b.handler = api.NewRouter("key", nil, func(m *http.ServeMux) {
		api.RegisterSystemdRoutes(m, b.rt)
		api.RegisterBackupWorkloadRoutes(m, b.rt, l)
	})
	return l
}

func TestM7DefinitionExplicitEnable(t *testing.T) {
	b := binaryFixture(t)
	b.registerBackupAPI()
	if err := os.WriteFile(filepath.Join(b.templatePath("one"), "stackpier-backup.json"), []byte(backupDraftDefinition), 0644); err != nil {
		t.Fatal(err)
	}
	b.add("one", "v2")
	var id string
	var version int64
	if err := b.db.QueryRow("SELECT template_id,latest_version FROM project_templates WHERE template_name='one'").Scan(&id, &version); err != nil {
		t.Fatal(err)
	}
	path := "project-templates/" + id
	get := fmt.Sprintf("%s/versions/%d/backup-definition", path, version)
	d := b.call("GET", get, "", 200)
	if d["valid"] != true || d["enabled"] != false {
		t.Fatal(d)
	}
	in := map[string]any{"version": version, "digest": d["digest"], "revision": d["revision"]}
	raw, _ := json.Marshal(in)
	p := b.call("POST", path+"/backup-definition/preview", string(raw), 200)
	if p["confirm_token"] == nil {
		t.Fatal(p)
	}
	cfg := config.Config{DataDir: filepath.Dir(b.root)}
	if marker, _ := cfg.BackupStoreID(); marker != "" {
		t.Fatal("preview marked backup used")
	}
	in["confirm_token"] = p["confirm_token"]
	raw, _ = json.Marshal(in)
	b.call("POST", path+"/backup-definition/enable", string(raw), 200)
	if marker, _ := cfg.BackupStoreID(); marker == "" {
		t.Fatal("missing marker")
	}
	if d = b.call("GET", get, "", 200); d["enabled"] != true {
		t.Fatal(d)
	}
	b.call("POST", path+"/backup-definition/enable", string(raw), 409)
}
