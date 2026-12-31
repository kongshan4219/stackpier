package workload

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/kongshan4219/stackpier/internal/apperr"
	"github.com/kongshan4219/stackpier/internal/backup"
	"github.com/kongshan4219/stackpier/internal/remote"
	"github.com/kongshan4219/stackpier/internal/task"
	"github.com/kongshan4219/stackpier/internal/workload/driver"
)

type fakeRestoreOrderExec struct {
	releaseKind string
	restoreJSON string
	identJSON   string
	verJSON     string
	scriptSHA   string
	unitResult  string
	cmds        []string
}

func (f *fakeRestoreOrderExec) Exec(_ context.Context, _ remote.Target, cmd string) (remote.CommandResult, error) {
	norm := strings.ReplaceAll(cmd, `'\''`, `'`)
	f.cmds = append(f.cmds, norm)
	switch {
	case strings.Contains(norm, "id -u") && !strings.Contains(norm, "id -g"):
		return remote.CommandResult{Stdout: "0\n"}, nil
	case strings.Contains(norm, "cat /proc/self/mountinfo"):
		return remote.CommandResult{Stdout: "22 1 8:1 / / rw,relatime - ext4 /dev/sda1 rw\n"}, nil
	case strings.Contains(norm, "stat -c 'DIR|%n|%u|%a'"):
		return remote.CommandResult{Stdout: "DIR|/|0|755\nDIR|/opt|0|755\nDIR|/opt/stackpier|0|755\nDIR|/opt/stackpier/workloads|0|755\nDIR|/opt/stackpier/workloads/restore-demo|0|755\nDIR|/etc|0|755\nDIR|/etc/systemd|0|755\nDIR|/etc/systemd/system|0|755\n"}, nil
	case strings.Contains(norm, "echo LINK"):
		switch {
		case strings.Contains(norm, "/state/release.json"),
			strings.Contains(norm, "/state/restore.json"):
			return remote.CommandResult{Stdout: f.releaseKind + "\n"}, nil
		case strings.Contains(norm, "/state/identity.json"),
			strings.Contains(norm, "/state/version.json"),
			strings.Contains(norm, "/project/restore.sh"),
			strings.Contains(norm, "/env.file"),
			strings.Contains(norm, "/runner.sh"),
			strings.Contains(norm, "/work/receipt.json"):
			return remote.CommandResult{Stdout: "FILE\n"}, nil
		case strings.Contains(norm, "/state'\n"):
			return remote.CommandResult{Stdout: "DIR\n"}, nil
		default:
			return remote.CommandResult{Stdout: "NONE\n"}, nil
		}
	case strings.Contains(norm, "cat -- ") && strings.Contains(norm, "identity.json"):
		return remote.CommandResult{Stdout: f.identJSON}, nil
	case strings.Contains(norm, "cat -- ") && strings.Contains(norm, "version.json"):
		return remote.CommandResult{Stdout: f.verJSON}, nil
	case strings.Contains(norm, "cat -- ") && strings.Contains(norm, "receipt.json"):
		return remote.CommandResult{Stdout: f.restoreJSON}, nil
	case strings.Contains(norm, "stat -c '%F|%h|%a'") && strings.Contains(norm, "restore.sh"):
		return remote.CommandResult{Stdout: "regular file|1|755\n"}, nil
	case strings.Contains(norm, "sha256sum -- ") && strings.Contains(norm, "restore.sh"):
		return remote.CommandResult{Stdout: f.scriptSHA + "  restore.sh\n"}, nil
	case strings.Contains(norm, "id -u") && strings.Contains(norm, "id -g"):
		return remote.CommandResult{Stdout: "0 0\n"}, nil
	case strings.Contains(norm, "systemctl show --no-pager -p LoadState"):
		return remote.CommandResult{Stdout: "LoadState=loaded\nActiveState=inactive\nSubState=dead\nResult=" + f.unitResult + "\n"}, nil
	default:
		return remote.CommandResult{ExitCode: 0}, nil
	}
}

func (f *fakeRestoreOrderExec) FetchHostKey(_ context.Context, _ remote.Target) (string, error) {
	return "fp-1", nil
}

func TestRestoreV2DraftBindingValidation(t *testing.T) {
	env := setupBackupRunEnv(t, true)
	ctx := context.Background()

	// Save a template WITH restore.sh.
	restoreScript := "#!/bin/sh\ncp \"$STACKPIER_BACKUP_DIR/data.txt\" \"$STACKPIER_PROJECT_DIR/data.txt\"\n"
	tplID, ver := uploadWorkloadTestTemplate(t, env.templates, "restore-tpl", map[string]string{
		"backup.sh":  "#!/bin/sh\necho hi > \"$STACKPIER_BACKUP_DIR/data.txt\"\n",
		"restore.sh": restoreScript,
		"app":        "#!/bin/sh\n",
	})
	chain, err := env.templates.Chain(ctx, tplID, ver, ver)
	if err != nil {
		t.Fatal(err)
	}

	// Save a backup record for restore-tpl.
	archiveData, archiveSHA := makeBackupRunArchive(t, map[string]string{"data.txt": "payload"})
	saved, err := env.lib.SaveFromArchive(ctx, backup.Record{
		AttemptID: uuid.NewString(), BatchID: uuid.NewString(),
		WorkloadID: env.wlID, ServerID: env.srvID, TemplateID: tplID,
		Version: ver, DeployedRevision: 1,
	}, archiveSHA, int64(len(archiveData)), int64(len("payload")), 1<<20, func(w io.Writer) error {
		_, err := w.Write(archiveData)
		return err
	})
	if err != nil {
		t.Fatal(err)
	}

	svc := env.ops.workloads

	// Script mode without approval must be rejected.
	w := Workload{
		ID: uuid.NewString(), ServerID: env.srvID, Slug: "r1", Type: TypeBinary,
		ProjectStatus: ProjectStatus{TemplateID: tplID, InitialBackup: &InitialBackup{BackupID: saved.ID, Target: ver, RestoreMode: "script"}},
	}
	checkReason := func(want string) {
		t.Helper()
		_, err := svc.planDraftBinding(ctx, w, chain, true)
		var app *apperr.AppError
		if !errors.As(err, &app) || app.Status != 409 || app.Details.(map[string]any)["reason"] != want {
			t.Fatalf("want %s, got %#v", want, err)
		}
	}
	checkReason("config_disabled")
	cfg, err := env.lib.SaveTemplateBackupConfig(ctx, tplID, backup.TemplateBackupConfigInput{Enabled: true, RunAs: "root"})
	if err != nil {
		t.Fatal(err)
	}
	first, err := svc.planDraftBinding(ctx, w, chain, true)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := env.lib.SaveTemplateBackupConfig(ctx, tplID, backup.TemplateBackupConfigInput{Revision: cfg.Revision, Enabled: true, RunAs: "nobody"}); err != nil {
		t.Fatal(err)
	}
	updated, err := svc.planDraftBinding(ctx, w, chain, true)
	if err != nil || first.approvalDigest == updated.approvalDigest {
		t.Fatalf("changed config should be usable with new binding: %+v %v", updated, err)
	}
	if _, err := svc.restoreScriptBinding(ctx, tplID, ver, &first.approvalDigest); err == nil {
		t.Fatal("old restore binding must not be reused")
	}

	// Extract mode conflicting with template top-level path must fail.
	w.InitialBackup = &InitialBackup{BackupID: saved.ID, Target: ver, RestoreMode: "extract", ExtractSubdir: "app/sub"}
	if _, err := svc.planDraftBinding(ctx, w, chain, true); err == nil {
		t.Fatalf("expected conflicting extract_subdir to fail")
	}

	// Extract mode with traversal must fail.
	w.InitialBackup = &InitialBackup{BackupID: saved.ID, Target: ver, RestoreMode: "extract", ExtractSubdir: "../escape"}
	if _, err := svc.planDraftBinding(ctx, w, chain, true); err == nil {
		t.Fatalf("expected traversal extract_subdir to fail")
	}

	// Valid extract mode succeeds.
	w.InitialBackup = &InitialBackup{BackupID: saved.ID, Target: ver, RestoreMode: "extract", ExtractSubdir: "restored-data"}
	binding, err := svc.planDraftBinding(ctx, w, chain, true)
	if err != nil || binding.restoreMode != "extract" || binding.extractSubdir != "restored-data" {
		t.Fatalf("expected valid extract binding, got %+v err=%v", binding, err)
	}
}

func TestRestoreV2FourStepStopsBeforePublishOnFailure(t *testing.T) {
	env := setupBackupRunEnv(t, true)
	ctx := context.Background()

	restoreScript := "#!/bin/sh\nexit 1\n"
	tplID, ver := uploadWorkloadTestTemplate(t, env.templates, "restore-step-tpl", map[string]string{
		"backup.sh":  "#!/bin/sh\necho hi > \"$STACKPIER_BACKUP_DIR/data.txt\"\n",
		"restore.sh": restoreScript,
		"app":        "#!/bin/sh\n",
	})
	if _, err := env.lib.SaveTemplateBackupConfig(ctx, tplID, backup.TemplateBackupConfigInput{
		Revision: 0, Enabled: true, RunAs: "root", TimeoutSec: 60, MaxBytes: 1 << 20,
	}); err != nil {
		t.Fatal(err)
	}

	appRec, err := env.lib.CheckTemplateVersion(ctx, tplID, ver)
	if err != nil || appRec.Status != "available" {
		t.Fatalf("script not available: %+v %v", appRec, err)
	}
	archiveData, archiveSHA := makeBackupRunArchive(t, map[string]string{"data.txt": "payload"})
	saved, err := env.lib.SaveFromArchive(ctx, backup.Record{
		AttemptID: uuid.NewString(), BatchID: uuid.NewString(),
		WorkloadID: env.wlID, ServerID: env.srvID, TemplateID: tplID,
		Version: ver, DeployedRevision: 1,
	}, archiveSHA, int64(len(archiveData)), int64(len("payload")), 1<<20, func(w io.Writer) error {
		_, err := w.Write(archiveData)
		return err
	})
	if err != nil {
		t.Fatal(err)
	}

	wlID := uuid.NewString()
	taskID := uuid.NewString()
	restoreID := uuid.NewString()
	now := time.Now().UTC().Format(time.RFC3339Nano)
	if _, err := env.db.Exec(`INSERT INTO workloads(id,server_id,template_id,slug,name,description,type,spec_json,env_json,config_revision,deployed_revision,desired_state,observed_state,remote_touched,runtime_json,synced_version,created_at,updated_at)
		VALUES(?,?,?,?,?, '', 'binary', '{"executable":"app"}', '{}', 1, 0, 'running', 'unknown', 1, '{}', ?, ?, ?)`,
		wlID, env.srvID, tplID, "restore-demo", "restore-demo", ver, now, now); err != nil {
		t.Fatal(err)
	}
	if _, err := env.db.Exec(`INSERT INTO tasks(id,server_id,workload_id,action,status,payload_json,output,error_code,error_message,created_at)
		VALUES(?,?,?,'deploy','running','{}','','','',?)`, taskID, env.srvID, wlID, now); err != nil {
		t.Fatal(err)
	}
	bindingDigest := strings.Repeat("d", 64)
	if _, err := env.db.Exec(`INSERT INTO backup_restores(id,workload_id,backup_id,template_id,target_version,restore_mode,extract_subdir,approval_digest,manifest_digest,phase,binding_digest,created_at)
		VALUES(?,?,?,?,?,'script','',?,?,'deploying_files',?,?)`,
		restoreID, wlID, saved.ID, tplID, ver, appRec.SecurityConfigDigest, saved.ManifestDigest, bindingDigest, now); err != nil {
		t.Fatal(err)
	}

	sumScript := sha256.Sum256([]byte(restoreScript))
	ident := driver.ProjectIdentity{Server: env.srvID, ID: wlID, Slug: "restore-demo", Type: "binary", TemplateID: tplID}
	identRaw, _ := json.Marshal(ident)
	verRaw, _ := json.Marshal(driver.RemoteVersion{ID: wlID, Version: ver})

	fake := &fakeRestoreOrderExec{
		releaseKind: "NONE",
		restoreJSON: `{"status":"failed","reason":"restore_failed"}`,
		identJSON:   string(identRaw),
		verJSON:     string(verRaw),
		scriptSHA:   hex.EncodeToString(sumScript[:]),
		unitResult:  "exit-code",
	}
	env.ops.systemd = driver.NewSystemdDriver(fake, nil)

	r := &projectRun{
		o: env.ops,
		w: Workload{
			ID: wlID, ServerID: env.srvID, Slug: "restore-demo", Type: TypeBinary,
			ProjectStatus: ProjectStatus{TemplateID: tplID, InitialBackup: &InitialBackup{ID: restoreID, BackupID: saved.ID, Target: ver, RestoreMode: "script", ApprovalDigest: appRec.SecurityConfigDigest, Phase: "deploying_files"}},
		},
		job:   &task.Execution{Task: task.Task{ID: taskID}, WorkloadID: wlID},
		ref:   driver.WorkloadRef{ManagedRoot: "/opt/stackpier", Slug: "restore-demo", WorkloadDir: "/opt/stackpier/workloads/restore-demo", Target: remote.Target{ServerID: env.srvID, Username: "root", HostKeyFingerprint: "fp-1"}},
		input: projectInput{Target: ver, Revision: 1, Scope: map[string]string{"0/restore/binding": bindingDigest}},
	}
	site := driver.Site{Exists: true, Manifest: &driver.RemoteVersion{ID: wlID, Version: ver}}
	v := &restorePreview{
		InitialBackup:  *r.w.InitialBackup,
		ManifestDigest: saved.ManifestDigest,
		BindingDigest:  bindingDigest,
	}

	_, err = r.restoreData(ctx, site, v, "", nil)
	if err == nil {
		t.Fatalf("expected restoreData to fail when restore.sh fails")
	}
	if r.restore != nil {
		t.Fatalf("r.restore must remain nil on step 3 failure so step 4 publish never runs")
	}
	var phase, unit string
	if err := env.db.QueryRow("SELECT phase, systemd_unit FROM backup_restores WHERE id=?", restoreID).Scan(&phase, &unit); err != nil {
		t.Fatal(err)
	}
	if phase != "failed" || unit != driver.RestoreSystemdUnitName(restoreID) {
		t.Fatalf("got phase=%q unit=%q, want failed/%s", phase, unit, driver.RestoreSystemdUnitName(restoreID))
	}
}
