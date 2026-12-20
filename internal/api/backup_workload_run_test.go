package api_test

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/kongshan4219/stackpier/internal/api"
	"github.com/kongshan4219/stackpier/internal/backup"
	"github.com/kongshan4219/stackpier/internal/config"
	"github.com/kongshan4219/stackpier/internal/remote"
	"github.com/kongshan4219/stackpier/internal/workload/driver"
)

type exportHost struct {
	deadlineHost
	starts               atomic.Int32
	interrupted          atomic.Bool
	writes               atomic.Int32
	loseWrite            atomic.Bool
	failExport           atomic.Bool
	changedRelease       atomic.Bool
	lostAck              atomic.Bool
	receipt              *driver.RestoreReceipt
	probing, finishProbe chan struct{}
}

type exportReply struct {
	bytes.Buffer
	host *exportHost
}

func (h *exportHost) Exec(ctx context.Context, t remote.Target, cmd string) (remote.CommandResult, error) {
	fs := h.ensureFS()
	fs.onWrite = func(filePath string, data []byte) error {
		if strings.HasSuffix(filePath, "/.env") {
			h.site.EnvSHA = fmt.Sprintf("%x", sha256.Sum256(data))
		}
		if strings.HasSuffix(filePath, "/state/restore.json") {
			var rec driver.RestoreReceipt
			if json.Unmarshal(data, &rec) == nil {
				if rec.Phase == "write_intent" {
					h.writes.Add(1)
				}
				if rec.Phase == "written" {
					h.receipt = &rec
					if h.loseWrite.Swap(false) {
						// Persist the file on the remote host, then simulate a lost SSH response.
						fs.ensureParents(filepath.Dir(filePath))
						fs.files[filePath] = fakeFile{data: append([]byte(nil), data...), mode: 0o600}
						fs.ino(filePath)
						return io.ErrUnexpectedEOF
					}
				} else {
					h.receipt = &rec
				}
			}
		}
		return nil
	}
	script := strings.TrimSpace(extractShellScript(cmd))
	if script == "id -u" && h.probing != nil {
		select {
		case h.probing <- struct{}{}:
			<-h.finishProbe
		default:
		}
	}
	return h.deadlineHost.Exec(ctx, t, cmd)
}

func (h *exportHost) ExecDuplex(ctx context.Context, t remote.Target, cmd string, exchange func(io.ReadWriter) error) error {
	if !strings.Contains(cmd, "do_export") {
		return h.deadlineHost.ExecDuplex(ctx, t, cmd, func(rw io.ReadWriter) error {
			reply := rw.(*projectReply)
			old := reply.request
			reply.request = func(c driver.ProjectCommand) (driver.Site, error) {
				if c.Op == "restore_reconcile" && h.probing != nil {
					select {
					case h.probing <- struct{}{}:
						<-h.finishProbe
					default:
					}
				}
				site, err := old(c)
				if c.Op == "restore_write" {
					if h.receipt == nil {
						h.writes.Add(1)
					}
					h.receipt = &driver.RestoreReceipt{RestoreBinding: c.Restore.RestoreBinding, Phase: "written", Identity: c.Identity, DirectoryID: []uint64{1, 2}}
					if h.loseWrite.Swap(false) {
						return driver.Site{}, io.ErrUnexpectedEOF
					}
				}
				if h.receipt != nil && c.Op == "publish" {
					h.receipt.Phase = "consumed"
					if c.Desired == "stopped" {
						h.receipt.AwaitingStart = true
						site.Unit, site.Enabled = "stopped", false
						h.site = site
					}
				}
				site.Restore = h.receipt
				return site, err
			}
			return exchange(reply)
		})
	}
	return exchange(&exportReply{host: h})
}

func (e *exportReply) Write(input []byte) (int, error) {
	var q driver.BackupCommand
	if len(input) < 4 || json.Unmarshal(input[4:], &q) != nil {
		return 0, io.ErrUnexpectedEOF
	}
	digest := func(data []byte) string { return fmt.Sprintf("%x", sha256.Sum256(data)) }
	file := []byte("fixture")
	raw, _ := json.Marshal([]backup.Entry{{Path: "data", Type: "directory"}, {Path: "data/value", Type: "file", Size: int64(len(file)), SHA256: digest(file)}})
	result := driver.BackupResult{Protocol: 1, AttemptID: q.AttemptID, RequestID: q.RequestID, Action: q.Action, Status: "sealed", ManifestDigest: digest(raw)}
	var body []byte
	switch q.Action {
	case "begin":
		if e.host.changedRelease.Load() {
			result.Status, result.ManifestDigest, result.Reason = "not_started", "", "release_changed"
			break
		}
		var wire struct {
			Release *driver.Release `json:"release"`
			EnvSHA  string          `json:"env_sha"`
		}
		if err := json.Unmarshal(input[4:], &wire); err != nil || wire.Release == nil || wire.Release.Task != q.ReleaseTask || wire.EnvSHA != e.host.site.EnvSHA || len(wire.EnvSHA) != 64 {
			return 0, io.ErrUnexpectedEOF
		}
		e.host.starts.Add(1)
		if e.host.failExport.Load() {
			result.Status, result.ManifestDigest, result.Reason = "failed", "", "timeout"
			break
		}
		if !e.host.interrupted.Swap(true) {
			return 0, io.ErrUnexpectedEOF
		}
	case "status":
		if e.host.lostAck.Load() {
			result.Status, result.ManifestDigest, result.Reason = "unknown", "", "attempt_missing"
		}
	case "manifest":
		body = raw
	case "fetch":
		body = file
	case "ack":
		if q.BackupID == "" && !e.host.lostAck.Swap(true) {
			return 0, io.ErrUnexpectedEOF
		}
		result.Status, result.ManifestDigest = "acknowledged", ""
	}
	if body != nil {
		result.SHA = digest(body)
		result.Length = int64(len(body))
	}
	header, _ := json.Marshal(result)
	e.Buffer.Write(binary.BigEndian.AppendUint32(nil, uint32(len(header))))
	e.Buffer.Write(header)
	e.Buffer.Write(body)
	return len(input), nil
}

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
	if _, err := b.db.Exec("UPDATE servers SET host_key_fingerprint='fixture' WHERE id='s'"); err != nil {
		t.Fatal(err)
	}
	raw := strings.Replace(backupDraftDefinition, `"kind":"paths","sources":["data"]`, `"kind":"script","entry":"export.sh","interpreter":"/bin/sh","dependencies":[]`, 1)
	raw = strings.Replace(raw, `"env_names":[]`, `"env_names":["TOKEN"]`, 1)
	for name, data := range map[string]string{"stackpier-backup.json": raw, "export.sh": "echo first"} {
		if err := os.WriteFile(filepath.Join(b.templatePath("one"), name), []byte(data), 0644); err != nil {
			t.Fatal(err)
		}
	}
	b.add("one", "v2")
	w := b.call("POST", "workloads", binaryDraft, 201)
	if _, err := b.db.Exec(`INSERT INTO backup_template_settings(template_id,revision,version,declaration_digest,enabled_at) VALUES(?,1,?,'enabled','')`, w["template_id"], w["validated_version"]); err != nil {
		t.Fatal(err)
	}
	wid := w["id"].(string)
	path := "workloads/" + wid
	preview := b.call("POST", path+"/deploy-preview", "", 200)
	id := b.call("POST", path+"/actions/deploy", fmt.Sprintf(`{"deploy_token":"%v"}`, preview["deploy_token"]), 202)["task_id"].(string)
	b.waitBackupTask(id, "succeeded")
	source, err := b.rt.Operations.PlannedSource(t.Context(), wid, "copy")
	if err != nil {
		t.Fatal(err)
	}
	member, _ := json.Marshal(backup.Member{WorkloadID: wid, MethodID: "copy", Source: source})
	if _, err = b.db.Exec(`INSERT INTO backup_plans(id,revision,name,enabled,plan_json,cursor,created_at) VALUES('p',1,'nightly',1,'{}','','');
		INSERT INTO backup_members(plan_id,member_id,workload_id,member_json) VALUES('p','m',?,?)`, wid, string(member)); err != nil {
		t.Fatal(err)
	}
	b.call("PATCH", path, `{"env_json":{"TOKEN":"rotated"}}`, 200)
	b.add("one", "v3")
	preview = b.call("POST", path+"/deploy-preview", "", 200)
	if preview["backup_impact"] != nil || preview["deploy_token"] == nil {
		t.Fatal("unrelated change", preview)
	}
	if err = os.WriteFile(filepath.Join(b.templatePath("one"), "export.sh"), []byte("echo changed"), 0644); err != nil {
		t.Fatal(err)
	}
	b.add("one", "v4")
	preview = b.call("POST", path+"/deploy-preview", "", 200)
	impact, ok := preview["backup_impact"].(map[string]any)
	if !ok || impact["affected_plans"] != float64(1) || preview["deploy_token"] == nil {
		t.Fatal("changed method", preview)
	}
	plan := impact["plans"].([]any)[0].(map[string]any)
	if plan["name"] != "nightly" || plan["reason"] != "approval_required" {
		t.Fatal(plan)
	}
	id = b.call("POST", path+"/actions/deploy", fmt.Sprintf(`{"deploy_token":"%v"}`, preview["deploy_token"]), 202)["task_id"].(string)
	b.waitBackupTask(id, "succeeded")
}

func TestBackupExportReconcileDoesNotStartTwice(t *testing.T) {
	host := &exportHost{deadlineHost: deadlineHost{site: driver.Site{Unit: "absent"}, deadline: map[string]time.Time{}, attempts: map[string]int{}}}
	b := projectFixtureWithHost(t, host, config.Config{TaskMaxConcurrency: 1})
	root := filepath.Dir(b.root)
	cfg := config.Config{DataDir: root, WorkloadBackupDir: filepath.Join(root, "lib"), BackupLimits: config.DefaultBackupLimits()}
	cfg.BackupLimits.MinFreeBytes = 1
	if err := os.Mkdir(cfg.WorkloadBackupDir, 0700); err != nil {
		t.Fatal(err)
	}
	ctx := t.Context()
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
	serverID := uuid.NewString()
	if _, err = b.db.Exec("UPDATE servers SET id=?,host_key_fingerprint='fixture' WHERE id='s'", serverID); err != nil {
		t.Fatal(err)
	}
	definition := strings.Replace(backupDraftDefinition, `"owner":"root"`, `"owner":"root","checks":["login","records"]`, 1)
	if err = os.WriteFile(filepath.Join(b.templatePath("one"), "stackpier-backup.json"), []byte(definition), 0644); err != nil {
		t.Fatal(err)
	}
	b.add("one", "v2")
	w := b.call("POST", "workloads", strings.Replace(binaryDraft, `"s"`, `"`+serverID+`"`, 1), 201)
	if _, err = b.db.Exec(`INSERT INTO backup_template_settings(template_id,revision,version,declaration_digest,enabled_at) VALUES(?,1,?,'enabled','')`, w["template_id"], w["validated_version"]); err != nil {
		t.Fatal(err)
	}
	wid := w["id"].(string)
	path := "workloads/" + wid
	preview := b.call("POST", path+"/deploy-preview", "", 200)
	id := b.call("POST", path+"/actions/deploy", fmt.Sprintf(`{"deploy_token":"%v"}`, preview["deploy_token"]), 202)["task_id"].(string)
	b.waitBackupTask(id, "succeeded")
	b.call("PATCH", path, `{"env_json":{"TOKEN":"edit"}}`, 200)
	source, err := b.rt.Operations.BackupSource(ctx, wid, "copy")
	if err != nil {
		t.Fatal(err)
	}
	run := backup.Run{Source: source, AttemptID: uuid.NewString(), BatchID: uuid.NewString(), ItemID: uuid.NewString(), ContentMode: "disaster"}
	raw, _ := json.Marshal(run)
	if _, err = b.db.Exec("INSERT INTO backup_attempts(id,item_id,seq,created_at,updated_at,run_json) VALUES(?,?,1,'','',?)", run.AttemptID, run.ItemID, string(raw)); err != nil {
		t.Fatal(err)
	}
	if _, err = b.db.Exec(`INSERT INTO backup_batches(id,plan_revision,trigger,status,cancelled,snapshot_json,created_at) VALUES(?,1,'manual','running',1,'{}','')`, run.BatchID); err != nil {
		t.Fatal(err)
	}
	if _, err = b.rt.Operations.EnqueueBackup(ctx, run); err == nil {
		t.Fatal("accepted a new attempt after cancellation")
	}
	cancelled := func(value bool) {
		if _, err = b.db.Exec("UPDATE backup_batches SET cancelled=? WHERE id=?", value, run.BatchID); err != nil {
			t.Fatal(err)
		}
	}
	cancelled(false)
	id, err = b.rt.Operations.EnqueueBackup(ctx, run)
	if err != nil {
		t.Fatal(err)
	}
	b.waitBackupTask(id, "failed")
	b.call("POST", path+"/actions/stop", "", 409)
	cancelled(true)
	id, err = b.rt.Operations.ReconcileBackup(ctx, run)
	if err != nil {
		t.Fatal(err)
	}
	b.waitBackupTask(id, "succeeded")
	cancelled(false)
	var stage, key string
	if err = b.db.QueryRow("SELECT a.stage,b.id FROM backup_attempts a JOIN workload_backups b ON b.attempt_id=a.id WHERE a.id=?", run.AttemptID).Scan(&stage, &key); err != nil || stage != "acknowledged" || host.starts.Load() != 1 {
		t.Fatal(err, stage, host.starts.Load())
	}
	rd, err := l.Open(ctx, key)
	if err != nil {
		t.Fatal(err)
	}
	defer rd.Close()
	file, err := rd.OpenFile("deployment", "config.json")
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()
	body, err := io.ReadAll(file)
	if err != nil || !bytes.Contains(body, []byte("private")) || bytes.Contains(body, []byte("edit")) {
		t.Fatal("wrong disaster inputs", err)
	}
	opts := b.call("GET", "workload-backups/"+key+"/restore-options", "", 200)
	if opts["recommended_version"] != float64(source.Version) {
		t.Fatal(opts)
	}
	host.failExport.Store(true)
	run.AttemptID, run.ItemID = uuid.NewString(), uuid.NewString()
	raw, _ = json.Marshal(run)
	if _, err = b.db.Exec("INSERT INTO backup_attempts(id,item_id,seq,created_at,updated_at,run_json) VALUES(?,?,1,'','',?)", run.AttemptID, run.ItemID, string(raw)); err != nil {
		t.Fatal(err)
	}
	id, err = b.rt.Operations.EnqueueBackup(ctx, run)
	if err != nil {
		t.Fatal(err)
	}
	b.waitBackupTask(id, "failed")
	id, err = b.rt.Operations.ReconcileBackup(ctx, run)
	if err != nil {
		t.Fatal(err)
	}
	b.waitBackupTask(id, "failed")
	var reason string
	var blocked bool
	if err = b.db.QueryRow(`SELECT stage,reason,EXISTS(SELECT 1 FROM backup_claims WHERE operation_id=?1) FROM backup_attempts WHERE id=?1`, run.AttemptID).Scan(&stage, &reason, &blocked); err != nil || stage != "failed" || reason != "timeout" || blocked || host.starts.Load() != 2 {
		t.Fatal(stage, reason, blocked, host.starts.Load(), err)
	}
	host.changedRelease.Store(true)
	run.AttemptID, run.ItemID = uuid.NewString(), uuid.NewString()
	raw, _ = json.Marshal(run)
	if _, err = b.db.Exec("INSERT INTO backup_attempts(id,item_id,seq,created_at,updated_at,run_json) VALUES(?,?,1,'','',?)", run.AttemptID, run.ItemID, string(raw)); err != nil {
		t.Fatal(err)
	}
	id, err = b.rt.Operations.EnqueueBackup(ctx, run)
	if err != nil {
		t.Fatal(err)
	}
	b.waitBackupTask(id, "failed")
	if err = b.db.QueryRow(`SELECT stage,reason,EXISTS(SELECT 1 FROM backup_claims WHERE operation_id=?1) FROM backup_attempts WHERE id=?1`, run.AttemptID).Scan(&stage, &reason, &blocked); err != nil || stage != "failed" || reason != "preflight_failed" || blocked || host.starts.Load() != 2 {
		t.Fatal(stage, reason, blocked, host.starts.Load(), err)
	}
	host.site = driver.Site{Unit: "absent"}
	draft := strings.Replace(binaryDraft, `"s"`, `"`+serverID+`"`, 1)
	draft = strings.Replace(draft, `"test"`, `"copy"`, 1)
	draft = fmt.Sprintf(`%s,"initial_backup":{"backup_id":"%s","target_version":%d,"restore_profile_id":"app"}}`, strings.TrimSuffix(draft, "}"), key, source.Version)
	copy := b.call("POST", "workloads", draft, 201)
	path = "workloads/" + copy["id"].(string)
	for i := range 2 {
		preview = b.call("POST", path+"/deploy-preview", "", 200)
		if (preview["restore"] != nil) != (i == 0) {
			t.Fatal(preview)
		}
		id = b.call("POST", path+"/actions/deploy", fmt.Sprintf(`{"deploy_token":"%v"}`, preview["deploy_token"]), 202)["task_id"].(string)
		b.waitBackupTask(id, "succeeded")
		if host.writes.Load() != 1 {
			t.Fatal("restore write count", host.writes.Load())
		}
		var phase string
		var refs int
		if err = b.db.QueryRow("SELECT phase,(SELECT count(*) FROM backup_refs WHERE holder_kind='restore') FROM backup_restores WHERE workload_id=?", copy["id"]).Scan(&phase, &refs); err != nil || phase != "consumed" || refs != 0 {
			t.Fatal(phase, refs, err)
		}
	}
	status := b.call("GET", path+"/restore", "", 200)
	if status["verification"] != "unverified" {
		t.Fatal(status)
	}
	b.call("POST", path+"/restore/verification", `{"passed":true,"checks":["login","records"]}`, 400)
	rev := status["revision"]
	status = b.call("POST", path+"/restore/verification", fmt.Sprintf(`{"passed":false,"checks":["login"],"revision":%v}`, rev), 200)
	if status["verification"] != "failed" || len(status["checks"].([]any)) != 2 {
		t.Fatal("failed check narrowed the required checks", status)
	}
	b.call("POST", path+"/restore/verification", fmt.Sprintf(`{"passed":true,"checks":["login","records"],"revision":%v}`, rev), 409)
	b.call("POST", path+"/restore/verification", fmt.Sprintf(`{"passed":true,"checks":["login"],"revision":%v}`, status["revision"]), 400)
	status = b.call("POST", path+"/restore/verification", fmt.Sprintf(`{"passed":true,"checks":["records","login"],"note":"TOKEN=private","revision":%v}`, status["revision"]), 200)
	if status["verification"] != "passed" {
		t.Fatal(status)
	}
	raw, _ = json.Marshal(status)
	if bytes.Contains(raw, []byte("private")) {
		t.Fatal("sensitive notes")
	}
	if p := b.call("POST", path+"/restore/cleanup-preview", "{}", 200); p["confirm_token"] != nil {
		t.Fatal("non-MySQL cleanup allowed")
	}
	rm := b.call("POST", "workloads/"+wid+"/remove-preview", "{}", 200)
	if rm["confirm_token"] == nil {
		t.Fatal(rm)
	}
	b.call("POST", "workloads/"+wid+"/actions/remove", `{"remove_mode":"full"}`, 409)
	record := "workload-backups/" + key
	p := b.call("POST", record+"/template-preview", `{"template_name":"recovered"}`, 200)
	if p["confirm_token"] == nil {
		t.Fatal(p)
	}
	op := b.call("POST", record+"/recover-template", fmt.Sprintf(`{"template_name":"recovered","confirm_token":"%v"}`, p["confirm_token"]), 202)
	var recovered string
	for range 300 {
		result, err := l.Operation(ctx, op["operation_id"].(string))
		if err != nil || result.Status == "failed" {
			t.Fatal(result, err)
		}
		if result.Status == "succeeded" {
			recovered = result.ResultID
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if recovered == "" || recovered == source.TemplateID {
		t.Fatal(recovered)
	}
	var n int64
	if err = b.db.QueryRow("SELECT latest_version FROM project_templates WHERE template_id=?", recovered).Scan(&n); err != nil {
		t.Fatal(err)
	}
	route := fmt.Sprintf("project-templates/%s/versions/%d/backup-definition", recovered, n)
	def := b.call("GET", route, "", 200)
	if def["enabled"] != false || def["valid"] != true {
		t.Fatal(def)
	}
	data := map[string]any{"version": n, "digest": def["digest"], "revision": 0}
	raw, _ = json.Marshal(data)
	sub := "project-templates/" + recovered + "/backup-definition/"
	data["confirm_token"] = b.call("POST", sub+"preview", string(raw), 200)["confirm_token"]
	raw, _ = json.Marshal(data)
	b.call("POST", sub+"enable", string(raw), 200)
	host.site = driver.Site{Unit: "absent"}
	host.receipt = nil
	draft = fmt.Sprintf(`{"server_id":"%s","type":"binary","template_id":"%s","slug":"restored","name":"restored","desired_state":"running","config_source":"disaster","initial_backup":{"backup_id":"%s","target_version":%d,"restore_profile_id":"app"}}`, serverID, recovered, key, n)
	draftData := b.call("POST", "workloads", strings.Replace(draft, `"running"`, `"stopped"`, 1), 201)
	if draftData["env_json"].(map[string]any)["TOKEN"] != "private" {
		t.Fatal("missing disaster input")
	}
	path = "workloads/" + draftData["id"].(string)
	host.loseWrite.Store(true)
	deploy := func(want string) {
		t.Helper()
		preview := b.call("POST", path+"/deploy-preview", "", 200)
		if preview["deploy_token"] == nil {
			t.Fatal(preview)
		}
		id := b.call("POST", path+"/actions/deploy", fmt.Sprintf(`{"deploy_token":"%v"}`, preview["deploy_token"]), 202)["task_id"].(string)
		b.waitBackupTask(id, want)
	}
	deploy("failed")
	if status := b.call("GET", path+"/restore", "", 200); status["phase"] != "needs_review" {
		t.Fatal(status)
	}
	if preview := b.call("POST", path+"/deploy-preview", "", 200); preview["deploy_token"] != nil {
		t.Fatal("missing receipt must be reconciled first")
	}
	b.call("POST", path+"/actions/remove", `{"remove_mode":"full"}`, 409)
	b.call("POST", path+"/restore/reconcile", "{}", 200)
	deploy("succeeded")
	status = b.call("GET", path+"/restore", "", 200)
	if status["awaiting_start"] != true {
		t.Fatal(status)
	}
	b.call("POST", path+"/restore/verification", fmt.Sprintf(`{"passed":true,"checks":["login","records"],"revision":%v}`, status["revision"]), 409)
	host.site.Unit, host.site.Enabled = "running", true
	if host.receipt != nil {
		host.receipt.AwaitingStart = false
	}
	fs := host.ensureFS()
	fs.mu.Lock()
	for _, u := range fs.units {
		u.active = "active"
		u.enabled = true
	}
	for fp, fl := range fs.files {
		if strings.HasSuffix(fp, "/state/restore.json") {
			var rec driver.RestoreReceipt
			if json.Unmarshal(fl.data, &rec) == nil {
				rec.AwaitingStart = false
				if b, err := json.Marshal(rec); err == nil {
					fl.data = b
					fs.files[fp] = fl
				}
			}
		}
	}
	fs.mu.Unlock()
	status = b.call("POST", path+"/restore/reconcile", "{}", 200)
	if status["awaiting_start"] != false || status["verification"] != "unverified" || host.writes.Load() != 2 {
		t.Fatal(status)
	}
	host.probing, host.finishProbe = make(chan struct{}, 1), make(chan struct{})
	probe := make(chan error, 1)
	go func() {
		_, err := b.rt.Operations.ReconcileRestore(ctx, draftData["id"].(string))
		probe <- err
	}()
	defer func() {
		close(host.finishProbe)
		if err := <-probe; err != nil {
			t.Error(err)
		}
	}()
	select {
	case <-host.probing:
	case <-time.After(5 * time.Second):
		t.Fatal("missing reconciliation")
	}
	b.call("POST", path+"/actions/stop", "{}", 409)
	b.call("POST", path+"/restore/verification", fmt.Sprintf(`{"passed":true,"checks":["login","records"],"revision":%v}`, status["revision"]), 409)
}
