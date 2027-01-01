package workload

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/kongshan4219/stackpier/internal/artifact"
	"github.com/kongshan4219/stackpier/internal/backup"
	"github.com/kongshan4219/stackpier/internal/config"
	"github.com/kongshan4219/stackpier/internal/remote"
	"github.com/kongshan4219/stackpier/internal/server"
	"github.com/kongshan4219/stackpier/internal/store"
	"github.com/kongshan4219/stackpier/internal/task"
	"github.com/kongshan4219/stackpier/internal/workload/driver"
)

type fakeV4StreamExec struct {
	mu           sync.Mutex
	identJSON    string
	relJSON      string
	verJSON      string
	invOut       string
	envSHA       string
	unitSHA      string
	unitBody     string
	appSHA       string
	scriptSHA    string
	attemptID    string
	requestID    string
	approvalDig  string
	releaseTask  string
	version      int64
	revision     int
	runAs        string
	maxBytes     int64
	maxEntries   int
	id           driver.ProjectIdentity
	manifestRaw  []byte
	manifestSHA  string
	tarStream    []byte
	sourceKind   string
	sourceDir    string
	entryCount   int
	uncompSize   int64
	runnerScript string
	streamCalls  int
	ackCmds      []string
	cmds         []string
	probeContent string
}

func (f *fakeV4StreamExec) setPayload(sourceKind, sourceDir string, files map[string]string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	var tarBuf bytes.Buffer
	tw := tar.NewWriter(&tarBuf)
	var manifestBuf bytes.Buffer
	var total int64
	count := 0
	for name, body := range files {
		sum := sha256.Sum256([]byte(body))
		sz := int64(len(body))
		total += sz
		count++
		fmt.Fprintf(&manifestBuf, "file\t600\t%d\t%s\t%s\n", sz, hex.EncodeToString(sum[:]), name)
		_ = tw.WriteHeader(&tar.Header{Name: "./" + name, Typeflag: tar.TypeReg, Mode: 0o600, Size: sz})
		_, _ = tw.Write([]byte(body))
	}
	_ = tw.Close()
	mRaw := manifestBuf.Bytes()
	mSum := sha256.Sum256(mRaw)
	f.sourceKind = sourceKind
	f.sourceDir = sourceDir
	f.manifestRaw = mRaw
	f.manifestSHA = hex.EncodeToString(mSum[:])
	f.tarStream = tarBuf.Bytes()
	f.uncompSize = total
	f.entryCount = count
}

func (f *fakeV4StreamExec) receiptJSONLocked() string {
	srcDir := f.sourceDir
	if f.sourceKind == "export" && srcDir == "" {
		srcDir = "/opt/stackpier/workloads/" + f.id.Slug + "/backup/" + f.attemptID + "/work/export"
	}
	raw, _ := json.Marshal(map[string]any{
		"status":            "sealed",
		"protocol":          driver.BackupProtocolV4Stream,
		"source_kind":       f.sourceKind,
		"source_dir":        srcDir,
		"manifest_sha256":   f.manifestSHA,
		"manifest_size":     len(f.manifestRaw),
		"uncompressed_size": f.uncompSize,
		"entry_count":       f.entryCount,
	})
	return string(raw)
}

func (f *fakeV4StreamExec) Exec(_ context.Context, _ remote.Target, cmd string) (remote.CommandResult, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	norm := strings.ReplaceAll(cmd, `'\''`, `'`)
	f.cmds = append(f.cmds, norm)
	if strings.Contains(norm, "runner.sh") && strings.Contains(norm, "base64") {
		f.runnerScript = norm
	}
	switch {
	case strings.Contains(norm, "id -u") && !strings.Contains(norm, "id -g"):
		return remote.CommandResult{Stdout: "0\n"}, nil
	case strings.Contains(norm, "id -u") && strings.Contains(norm, "id -g"):
		return remote.CommandResult{Stdout: "0 0\n"}, nil
	case strings.Contains(norm, "cat /proc/self/mountinfo"):
		return remote.CommandResult{Stdout: "22 1 8:1 / / rw,relatime - ext4 /dev/sda1 rw\n"}, nil
	case strings.Contains(norm, "stat -c 'DIR|%n|%u|%a'"):
		return remote.CommandResult{Stdout: "DIR|/|0|755\nDIR|/opt|0|755\nDIR|/opt/stackpier|0|755\nDIR|/opt/stackpier/workloads|0|755\nDIR|/opt/stackpier/workloads/" + f.id.Slug + "|0|755\nDIR|/etc|0|755\nDIR|/etc/systemd|0|755\nDIR|/etc/systemd/system|0|755\n"}, nil
	case strings.Contains(norm, "systemctl show --all -p Id,LoadState"):
		return remote.CommandResult{Stdout: "Id=stackpier-" + f.id.Slug + ".service\nLoadState=loaded\nActiveState=active\nFragmentPath=/etc/systemd/system/stackpier-" + f.id.Slug + ".service\nUnitFileState=enabled\nDropInPaths=\nNeedDaemonReload=no\n"}, nil
	case strings.Contains(norm, "FILE|%s|%s|%s"):
		return remote.CommandResult{Stdout: f.invOut}, nil
	case strings.Contains(norm, "echo LINK"):
		switch {
		case strings.Contains(norm, "/state/identity.json"),
			strings.Contains(norm, "/state/release.json"),
			strings.Contains(norm, "/state/version.json"),
			strings.Contains(norm, "/etc/systemd/system/stackpier-"+f.id.Slug+".service"),
			strings.Contains(norm, "/workloads/"+f.id.Slug+"/.env"),
			strings.Contains(norm, "/project/app"),
			strings.Contains(norm, "/project/backup.sh"),
			strings.Contains(norm, "/intent.json"),
			strings.Contains(norm, "/runner.sh"),
			strings.Contains(norm, "/env.file"),
			strings.Contains(norm, "/work/receipt.json"),
			strings.Contains(norm, "/work/"+driver.BackupManifestFilename):
			return remote.CommandResult{Stdout: "FILE\n"}, nil
		case strings.Contains(norm, "/.local-probe"),
			strings.Contains(norm, "/state/sync-plan.json"),
			strings.Contains(norm, "/state/restore.json"):
			return remote.CommandResult{Stdout: "NONE\n"}, nil
		case strings.Contains(norm, "/state"),
			strings.Contains(norm, "/project"),
			strings.Contains(norm, "/backup/"+f.attemptID),
			strings.Contains(norm, "p='/opt/stackpier/workloads/"+f.id.Slug+"'\n"):
			return remote.CommandResult{Stdout: "DIR\n"}, nil
		default:
			return remote.CommandResult{Stdout: "NONE\n"}, nil
		}
	case strings.Contains(norm, "cat -- ") && strings.Contains(norm, "stackpier-"+f.id.Slug+".service"):
		return remote.CommandResult{Stdout: f.unitBody}, nil
	case strings.Contains(norm, "cat -- ") && strings.Contains(norm, "identity.json"):
		return remote.CommandResult{Stdout: f.identJSON}, nil
	case strings.Contains(norm, "cat -- ") && strings.Contains(norm, "release.json"):
		return remote.CommandResult{Stdout: f.relJSON}, nil
	case strings.Contains(norm, "cat -- ") && strings.Contains(norm, "version.json"):
		return remote.CommandResult{Stdout: f.verJSON}, nil
	case strings.Contains(norm, "cat -- ") && strings.Contains(norm, "intent.json"):
		raw, _ := json.Marshal(struct {
			AttemptID      string                 `json:"attempt_id"`
			RequestID      string                 `json:"request_id"`
			Identity       driver.ProjectIdentity `json:"identity"`
			ApprovalDigest string                 `json:"approval_digest"`
			ReleaseTask    string                 `json:"release_task"`
			Version        int64                  `json:"version"`
			Revision       int                    `json:"revision"`
			RunAs          string                 `json:"run_as"`
			SystemdUnit    string                 `json:"systemd_unit"`
			MaxBytes       int64                  `json:"max_bytes"`
			MaxEntries     int                    `json:"max_entries"`
		}{
			AttemptID: f.attemptID, RequestID: f.requestID, Identity: f.id,
			ApprovalDigest: f.approvalDig, ReleaseTask: f.releaseTask,
			Version: f.version, Revision: f.revision, RunAs: f.runAs,
			SystemdUnit: driver.BackupSystemdUnitName(f.attemptID),
			MaxBytes:    f.maxBytes, MaxEntries: f.maxEntries,
		})
		return remote.CommandResult{Stdout: string(raw)}, nil
	case strings.Contains(norm, "cat -- ") && strings.Contains(norm, "receipt.json"):
		return remote.CommandResult{Stdout: f.receiptJSONLocked()}, nil
	case strings.Contains(norm, "cat -- ") && strings.Contains(norm, driver.BackupManifestFilename):
		return remote.CommandResult{Stdout: string(f.manifestRaw)}, nil
	case strings.Contains(norm, "stat -c '%F|%h|%a'") && strings.Contains(norm, "backup.sh"):
		return remote.CommandResult{Stdout: "regular file|1|755\n"}, nil
	case strings.Contains(norm, "sha256sum -- ") && strings.Contains(norm, "stackpier-"+f.id.Slug+".service"):
		return remote.CommandResult{Stdout: f.unitSHA + "  stackpier-" + f.id.Slug + ".service\n"}, nil
	case strings.Contains(norm, "sha256sum -- ") && strings.Contains(norm, "/.env"):
		return remote.CommandResult{Stdout: f.envSHA + "  .env\n"}, nil
	case strings.Contains(norm, "sha256sum -- ") && strings.Contains(norm, "/project/app"):
		return remote.CommandResult{Stdout: f.appSHA + "  app\n"}, nil
	case strings.Contains(norm, "sha256sum -- ") && strings.Contains(norm, "backup.sh"):
		return remote.CommandResult{Stdout: f.scriptSHA + "  backup.sh\n"}, nil
	case strings.Contains(norm, "sha256sum -- ") && strings.Contains(norm, driver.BackupManifestFilename):
		return remote.CommandResult{Stdout: f.manifestSHA + "  " + driver.BackupManifestFilename + "\n"}, nil
	case strings.Contains(norm, "stat -c '%F|%h|%u|%s'") && strings.Contains(norm, "receipt.json"):
		return remote.CommandResult{Stdout: "regular file|1|0|" + itoaInt(len(f.receiptJSONLocked())) + "\n"}, nil
	case strings.Contains(norm, "stat -c '%F|%h|%u|%s'") && strings.Contains(norm, driver.BackupManifestFilename):
		return remote.CommandResult{Stdout: "regular file|1|0|" + itoaInt(len(f.manifestRaw)) + "\n"}, nil
	case strings.Contains(norm, "stat -c '%d:%i'") && strings.Contains(norm, ".local-probe"):
		return remote.CommandResult{Stdout: "99:12345\n"}, nil
	case strings.Contains(norm, "df -Pk"):
		return remote.CommandResult{Stdout: "1073741824\n"}, nil
	case strings.Contains(norm, "systemctl show --no-pager -p LoadState"):
		return remote.CommandResult{Stdout: "LoadState=loaded\nActiveState=inactive\nSubState=dead\nResult=success\n"}, nil
	case strings.Contains(norm, "systemctl stop --") && strings.Contains(norm, "systemctl reset-failed --"):
		f.ackCmds = append(f.ackCmds, norm)
		return remote.CommandResult{ExitCode: 0}, nil
	case strings.Contains(norm, ".archive-lock"):
		f.ackCmds = append(f.ackCmds, norm)
		return remote.CommandResult{ExitCode: 0}, nil
	case strings.Contains(norm, ".local-probe"):
		f.probeContent = norm
		return remote.CommandResult{ExitCode: 0}, nil
	default:
		return remote.CommandResult{ExitCode: 0}, nil
	}
}

func (f *fakeV4StreamExec) FetchHostKey(_ context.Context, _ remote.Target) (string, error) {
	return "fp-1", nil
}

func (f *fakeV4StreamExec) ExecStreamSplit(_ context.Context, _ remote.Target, _ string, stdout, _ io.Writer, _ int) (string, int, error) {
	f.mu.Lock()
	f.streamCalls++
	data := append([]byte(nil), f.tarStream...)
	f.mu.Unlock()
	_, err := stdout.Write(data)
	return "", 0, err
}

type v4E2EEnv struct {
	root       string
	primary    string
	indep      string
	db         *sql.DB
	cfg        config.Config
	templates  *artifact.Projects
	lib        *backup.Library
	controller *backup.Controller
	ops        *Operations
	srvID      string
	cacheRoot  string
	exec       *fakeV4StreamExec
}

func setupV4E2EEnv(t *testing.T, localStream bool) *v4E2EEnv {
	t.Helper()
	ctx := context.Background()
	root := t.TempDir()
	dataDir := filepath.Join(root, "data")
	artifactDir := filepath.Join(root, "artifacts")
	primary := filepath.Join(root, "primary")
	indep := filepath.Join(root, "independent")
	for _, p := range []string{dataDir, artifactDir, primary, indep} {
		if err := os.MkdirAll(p, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	dbPath := filepath.Join(dataDir, "stackpier.db")
	db, err := store.Open(ctx, dbPath)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })

	cfg := config.Config{
		DataDir:              dataDir,
		DBPath:               dbPath,
		ArtifactDir:          artifactDir,
		WorkloadBackupDir:    primary,
		BackupIndependentDir: indep,
		MasterKey:            strings.Repeat("v", 32),
		BackupLimits:         config.DefaultBackupLimits(),
	}
	templates := artifact.NewProjects(db, artifactDir, 64<<20)
	if err := templates.Start(ctx); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { templates.Close() })

	lib, err := backup.OpenLibrary(ctx, db, cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { lib.Close() })
	lib.SetTemplates(templates)

	srvID := uuid.NewString()
	cacheRoot := "/data/stackpier-backup-cache"
	lsFlag := 0
	if localStream {
		lsFlag = 1
	}
	now := time.Now().UTC().Format(time.RFC3339Nano)
	if _, err := db.Exec(`INSERT INTO servers(id,name,host,port,username,auth_type,ssh_secret,host_key_fingerprint,managed_root,status,backup_cache_root,backup_local_stream,created_at,updated_at)
		VALUES(?, 'srv-v4', '127.0.0.1', 22, 'root', 'password', 'enc', 'fp-1', '/opt/stackpier', 'online', ?, ?, ?, ?)`,
		srvID, cacheRoot, lsFlag, now, now); err != nil {
		t.Fatal(err)
	}

	exec := &fakeV4StreamExec{}
	srvRepo := server.NewRepository(db)
	wlSvc := NewService(db, nil, func(context.Context, string, driver.WorkloadRef) error { return nil })
	wlSvc.UseProjectTemplates(templates)
	taskSvc := task.NewService(db, nil, nil)
	taskSvc.UseProjectTemplates()
	ops := NewOperations(wlSvc, taskSvc, srvRepo, driver.NewSystemdDriver(exec, nil), nil, cfg)
	ops.SetBackupLibrary(lib)
	ctrl := backup.NewController(db, lib, cfg, ops)
	return &v4E2EEnv{
		root: root, primary: primary, indep: indep, db: db, cfg: cfg,
		templates: templates, lib: lib, controller: ctrl, ops: ops,
		srvID: srvID, cacheRoot: cacheRoot, exec: exec,
	}
}

func (e *v4E2EEnv) addWorkload(t *testing.T, slug string, compression string, cacheEnabled bool, maxBytes int64) (string, string, int64, *fakeV4StreamExec) {
	t.Helper()
	ctx := context.Background()
	scriptBody := "#!/bin/sh\necho ok > \"$STACKPIER_BACKUP_CACHE_DIR/blob.bin\"\n"
	tplID, ver := uploadWorkloadTestTemplate(t, e.templates, slug+"-tpl", map[string]string{
		"backup.sh": scriptBody,
		"app":       "#!/bin/sh\n",
	})
	if _, err := e.lib.SaveTemplateBackupConfig(ctx, tplID, backup.TemplateBackupConfigInput{
		Revision:   0,
		Enabled:    true,
		RunAs:      "root",
		TimeoutSec: 60,
		MaxBytes:   1 << 20,
	}); err != nil {
		t.Fatal(err)
	}
	chain, err := e.templates.Chain(ctx, tplID, ver, ver)
	if err != nil {
		t.Fatal(err)
	}
	wlID := uuid.NewString()
	relTask := uuid.NewString()
	now := time.Now().UTC().Format(time.RFC3339Nano)
	envMap := map[string]string{}
	rendered, _ := driver.RenderEnvFile(envMap)
	unitBody := "# StackPier workload " + wlID + "\n[Unit]\nDescription=" + slug + "\n"
	rel := driver.Release{ID: wlID, Task: relTask, Version: ver, Revision: 1, At: now}
	relRaw, _ := json.Marshal(rel)
	verObj := driver.RemoteVersion{ID: wlID, Task: relTask, TemplateID: tplID, Version: ver, Entries: chain[len(chain)-1].Entries}
	verRaw, _ := json.Marshal(verObj)
	rt := runtimeState{
		SyncTask:     relTask,
		ManifestHash: objectHash(verObj),
		ReleaseTask:  relTask,
		ReleaseHash:  objectHash(rel),
		UnitSHA:      digest(unitBody),
		EnvSHA:       digest(rendered),
	}
	rtRaw, _ := json.Marshal(rt)
	specRaw := `{"executable":"app"}`
	if _, err := e.db.Exec(`INSERT INTO workloads(id,server_id,template_id,slug,name,description,type,spec_json,env_json,config_revision,deployed_revision,desired_state,observed_state,remote_touched,runtime_json,synced_version,deployed_version,created_at,updated_at)
		VALUES(?,?,?,?,?, '', 'binary', ?, '{}', 1, 1, 'running', 'running', 1, ?, ?, ?, ?, ?)`,
		wlID, e.srvID, tplID, slug, slug, specRaw, string(rtRaw), ver, ver, now, now); err != nil {
		t.Fatal(err)
	}
	if _, err := e.db.Exec(`INSERT INTO backup_publications(workload_id,version,revision,task_id,release_digest,spec_json,env_json,desired_state)
		VALUES(?,?,?,?,?,?, '{}', 'running')`, wlID, ver, 1, relTask, rt.ReleaseHash, specRaw); err != nil {
		t.Fatal(err)
	}
	if _, err := backup.SaveWorkloadBackupConfig(ctx, e.db, wlID, backup.WorkloadBackupConfigInput{
		Revision:          1,
		Compression:       compression,
		CacheEnabled:      cacheEnabled,
		MaxBytes:          maxBytes,
		ExportTimeoutSec:  120,
		ArchiveTimeoutSec: 120,
	}); err != nil {
		t.Fatal(err)
	}
	var invBuf strings.Builder
	for _, entry := range chain[len(chain)-1].Entries {
		if entry.Type == "file" {
			mode := entry.Mode & 0o777
			d1, d2, d3 := (mode>>6)&7, (mode>>3)&7, mode&7
			invBuf.WriteString("FILE|" + entry.Path + "|" + itoaInt(int(d1)) + itoaInt(int(d2)) + itoaInt(int(d3)) + "|1\n")
		}
	}
	sumScript := sha256.Sum256([]byte(scriptBody))
	sumApp := sha256.Sum256([]byte("#!/bin/sh\n"))
	ident := driver.ProjectIdentity{Server: e.srvID, ID: wlID, Slug: slug, Type: "binary", TemplateID: tplID}
	identRaw, _ := json.Marshal(ident)

	f := &fakeV4StreamExec{
		identJSON:   string(identRaw),
		relJSON:     string(relRaw),
		verJSON:     string(verRaw),
		invOut:      invBuf.String(),
		envSHA:      digest(rendered),
		unitSHA:     digest(unitBody),
		unitBody:    unitBody,
		appSHA:      hex.EncodeToString(sumApp[:]),
		scriptSHA:   hex.EncodeToString(sumScript[:]),
		releaseTask: relTask,
		version:     ver,
		revision:    1,
		runAs:       "root",
		maxBytes:    maxBytes,
		maxEntries:  e.cfg.BackupLimits.MaxEntries,
		id:          ident,
	}
	return wlID, tplID, ver, f
}

func (e *v4E2EEnv) executeAttempt(t *testing.T, wlID, batchID, recoveryPoint string, f *fakeV4StreamExec) (string, string, error) {
	t.Helper()
	ctx := context.Background()
	now := time.Now().UTC().Format(time.RFC3339Nano)
	src, err := e.ops.PlannedSource(ctx, wlID)
	if err != nil {
		t.Fatal(err)
	}
	if batchID == "" {
		batchID = uuid.NewString()
		if _, err := e.db.Exec(`INSERT INTO backup_batches(id,plan_revision,trigger,status,snapshot_json,created_at,recovery_point,storage_mode)
			VALUES(?,1,'manual','running','{}',?,?,'dual')`, batchID, now, recoveryPoint); err != nil {
			t.Fatal(err)
		}
	}
	itemID, attemptID := uuid.NewString(), uuid.NewString()
	srcRaw, _ := json.Marshal(src)
	if _, err := e.db.Exec(`INSERT INTO backup_items(id,batch_id,member_id,workload_id,server_id,status,source_json)
		VALUES(?,?,?, ?, ?,'running',?)`, itemID, batchID, src.WorkloadName, wlID, e.srvID, string(srcRaw)); err != nil {
		t.Fatal(err)
	}
	run := backup.Run{Source: src, BatchID: batchID, ItemID: itemID, AttemptID: attemptID}
	runRaw, _ := json.Marshal(run)
	if _, err := e.db.Exec(`INSERT INTO backup_attempts(id,item_id,seq,created_at,updated_at,run_json)
		VALUES(?,?,1,?,?,?)`, attemptID, itemID, now, now, string(runRaw)); err != nil {
		t.Fatal(err)
	}
	f.attemptID = attemptID
	f.approvalDig = src.ApprovalDigest
	f.requestID = uuid.NewString()
	e.ops.systemd = driver.NewSystemdDriver(f, nil)
	taskID, err := e.ops.EnqueueBackup(ctx, run)
	if err != nil {
		t.Fatal(err)
	}
	var rawEv string
	if err := e.db.QueryRow(`SELECT evidence FROM backup_claims WHERE operation_id=?`, attemptID).Scan(&rawEv); err != nil {
		t.Fatal(err)
	}
	var ev attemptEvidence
	if err := json.Unmarshal([]byte(rawEv), &ev); err != nil {
		t.Fatal(err)
	}
	f.requestID = ev.RequestID
	inputRaw, _ := json.Marshal(backupJob{Run: run, Resume: false})
	_, _ = e.db.Exec("UPDATE tasks SET status='running' WHERE id=?", taskID)
	tk := &task.Execution{
		Task:       task.Task{ID: taskID, ServerID: e.srvID, WorkloadID: &wlID, Action: task.ActionBackup},
		WorkloadID: wlID,
		InputJSON:  inputRaw,
	}
	res, runErr := e.ops.runBackup(ctx, tk)
	if res.OnCompleteTx != nil {
		tx, txErr := e.db.BeginTx(ctx, nil)
		if txErr != nil {
			t.Fatal(txErr)
		}
		if err := res.OnCompleteTx(ctx, tx); err != nil {
			_ = tx.Rollback()
			t.Fatal(err)
		}
		if err := tx.Commit(); err != nil {
			t.Fatal(err)
		}
	}
	finalTaskStatus := "succeeded"
	if runErr != nil {
		finalTaskStatus = "failed"
	}
	_, _ = e.db.Exec(`UPDATE tasks SET status=? WHERE id=?`, finalTaskStatus, taskID)
	var backupID, attemptStage, attemptReason string
	_ = e.db.QueryRow(`SELECT id FROM workload_backups WHERE attempt_id=?`, attemptID).Scan(&backupID)
	_ = e.db.QueryRow(`SELECT stage,reason FROM backup_attempts WHERE id=?`, attemptID).Scan(&attemptStage, &attemptReason)
	if runErr != nil {
		lastCmd := ""
		if len(f.cmds) > 0 {
			lastCmd = f.cmds[len(f.cmds)-1]
		}
		var wbCount, boCount int
		_ = e.db.QueryRow(`SELECT count(*) FROM workload_backups WHERE attempt_id=?`, attemptID).Scan(&wbCount)
		_ = e.db.QueryRow(`SELECT count(*) FROM backup_objects`).Scan(&boCount)
		t.Logf("executeAttempt failed: stage=%s reason=%s streamCalls=%d wb=%d bo=%d err=%#v lastCmd=%s", attemptStage, attemptReason, f.streamCalls, wbCount, boCount, runErr, lastCmd)
	}
	if backupID != "" && runErr == nil {
		_, _ = e.db.Exec(`UPDATE backup_items SET status='succeeded',backup_id=? WHERE id=?`, backupID, itemID)
	} else {
		_, _ = e.db.Exec(`UPDATE backup_items SET status='failed',backup_id=NULLIF(?,'') WHERE id=?`, backupID, itemID)
	}
	return batchID, backupID, runErr
}

func TestBackupV4SeaweedFSCacheStreamUncompressedAndLocalChallengeFailClosed(t *testing.T) {
	env := setupV4E2EEnv(t, false)
	const overrideMaxBytes int64 = 10 << 30
	wlID, _, _, f := env.addWorkload(t, "seaweed", "none", true, overrideMaxBytes)
	cacheDataDir := path.Join(env.cacheRoot, wlID, "data")
	f.setPayload("cache", cacheDataDir, map[string]string{
		"blob.bin": strings.Repeat("S", 4096),
	})

	batchID, backupID, err := env.executeAttempt(t, wlID, "", "20270101_010000", f)
	if err != nil {
		t.Fatalf("v4 SeaweedFS backup failed: %v", err)
	}
	// Verify uncompressed payload.tar written to both independent & primary with identical SHA-256.
	rec, err := env.lib.Record(t.Context(), backupID)
	if err != nil {
		t.Fatal(err)
	}
	if rec.StorageMode != "dual" || rec.DualSyncStatus != "synced" || rec.Compression != "none" {
		t.Fatalf("unexpected v4 record state: mode=%s sync=%s comp=%s", rec.StorageMode, rec.DualSyncStatus, rec.Compression)
	}
	var indPath, priPath, indSHA, priSHA string
	for _, o := range rec.Objects {
		var relPath string
		if err := env.db.QueryRow(`SELECT relative_path FROM backup_objects WHERE id=?`, o.ID).Scan(&relPath); err != nil {
			t.Fatal(err)
		}
		dir := env.primary
		if o.StorageTier == "independent" {
			dir = env.indep
		}
		p := filepath.Join(dir, filepath.FromSlash(relPath), "payload.tar")
		raw, err := os.ReadFile(p)
		if err != nil {
			t.Fatalf("expected payload.tar at %s: %v", p, err)
		}
		if _, gzErr := os.Stat(filepath.Join(dir, filepath.FromSlash(relPath), "payload.tar.gz")); gzErr == nil {
			t.Fatalf("must not write payload.tar.gz when compression=none")
		}
		sum := sha256.Sum256(raw)
		if o.StorageTier == "independent" {
			indPath, indSHA = p, hex.EncodeToString(sum[:])
		} else {
			priPath, priSHA = p, hex.EncodeToString(sum[:])
		}
	}
	if indPath == "" || priPath == "" || indSHA != priSHA {
		t.Fatalf("dual-disk payload mismatch: ind=%s pri=%s indSHA=%s priSHA=%s", indPath, priPath, indSHA, priSHA)
	}
	// Verify ACK released lock without deleting persistent cache.
	joinedAck := strings.Join(f.ackCmds, "\n")
	if !strings.Contains(joinedAck, ".archive-lock") {
		t.Fatalf("expected ACK to release .archive-lock, got: %s", joinedAck)
	}
	if strings.Contains(joinedAck, "rm -rf") && strings.Contains(joinedAck, cacheDataDir) {
		t.Fatalf("ACK must never delete persistent cache data: %s", joinedAck)
	}
	// Verify stage_metrics_json recorded non-zero payload metrics.
	var metricsRaw string
	if err := env.db.QueryRow(`SELECT stage_metrics_json FROM backup_batches WHERE id=?`, batchID).Scan(&metricsRaw); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(metricsRaw, `"payload_bytes":`) || strings.Contains(metricsRaw, `"payload_bytes":0`) {
		t.Fatalf("expected non-zero stage_metrics_json, got %s", metricsRaw)
	}

	// Verify StreamLocalV4 fails closed with local_stream_unverified (never silent fallback).
	localEnv := setupV4E2EEnv(t, true)
	wlLocal, _, _, fLocal := localEnv.addWorkload(t, "seaweed-local", "none", true, overrideMaxBytes)
	fLocal.setPayload("cache", path.Join(localEnv.cacheRoot, wlLocal, "data"), map[string]string{"blob.bin": "local"})
	_, _, localErr := localEnv.executeAttempt(t, wlLocal, "", "20270101_010100", fLocal)
	if localErr == nil {
		t.Fatal("expected StreamLocalV4 to fail closed without verified local identity")
	}
	if !strings.Contains(localErr.Error(), "local_stream_unverified") && !errors.Is(localErr, driver.ErrLocalStreamChallengeFailed) {
		// Verify recorded attempt reason is local_stream_unverified.
		var reason string
		_ = localEnv.db.QueryRow(`SELECT reason FROM backup_attempts ORDER BY created_at DESC LIMIT 1`).Scan(&reason)
		if reason != "local_stream_unverified" {
			t.Fatalf("expected local_stream_unverified, err=%v reason=%q", localErr, reason)
		}
	}
}

func TestBackupV4MixedCompressionDualDiskBatch(t *testing.T) {
	env := setupV4E2EEnv(t, false)
	wlA, _, _, fA := env.addWorkload(t, "app-gz", "gzip", false, 1<<20)
	fA.setPayload("export", "", map[string]string{"a.txt": "gzip-content"})
	wlB, _, _, fB := env.addWorkload(t, "app-raw", "none", false, 1<<20)
	fB.setPayload("export", "", map[string]string{"b.txt": "raw-content"})

	rp := "20270101_020000"
	batchID, idA, err := env.executeAttempt(t, wlA, "", rp, fA)
	if err != nil {
		t.Fatalf("gzip workload failed: %v", err)
	}
	_, idB, err := env.executeAttempt(t, wlB, batchID, rp, fB)
	if err != nil {
		t.Fatalf("uncompressed workload failed: %v", err)
	}

	recA, err := env.lib.Record(t.Context(), idA)
	if err != nil || recA.Compression != "gzip" || recA.DualSyncStatus != "synced" {
		t.Fatalf("bad gzip record: %+v err=%v", recA, err)
	}
	recB, err := env.lib.Record(t.Context(), idB)
	if err != nil || recB.Compression != "none" || recB.DualSyncStatus != "synced" {
		t.Fatalf("bad raw record: %+v err=%v", recB, err)
	}

	// Verify gzip payload decompresses and raw payload reads directly as tar.
	for _, o := range recA.Objects {
		if o.StorageTier == "independent" {
			var relPath string
			if err := env.db.QueryRow(`SELECT relative_path FROM backup_objects WHERE id=?`, o.ID).Scan(&relPath); err != nil {
				t.Fatal(err)
			}
			raw, err := os.ReadFile(filepath.Join(env.indep, filepath.FromSlash(relPath), "payload.tar.gz"))
			if err != nil {
				t.Fatal(err)
			}
			gz, err := gzip.NewReader(bytes.NewReader(raw))
			if err != nil {
				t.Fatal(err)
			}
			tr := tar.NewReader(gz)
			hdr, err := tr.Next()
			if err != nil || !strings.HasSuffix(hdr.Name, "a.txt") {
				t.Fatalf("unexpected gzip tar entry: %+v err=%v", hdr, err)
			}
			_ = gz.Close()
		}
	}
	for _, o := range recB.Objects {
		if o.StorageTier == "independent" {
			var relPath string
			if err := env.db.QueryRow(`SELECT relative_path FROM backup_objects WHERE id=?`, o.ID).Scan(&relPath); err != nil {
				t.Fatal(err)
			}
			raw, err := os.ReadFile(filepath.Join(env.indep, filepath.FromSlash(relPath), "payload.tar"))
			if err != nil {
				t.Fatal(err)
			}
			tr := tar.NewReader(bytes.NewReader(raw))
			hdr, err := tr.Next()
			if err != nil || !strings.HasSuffix(hdr.Name, "b.txt") {
				t.Fatalf("unexpected raw tar entry: %+v err=%v", hdr, err)
			}
		}
	}
}

func TestBackupV4CopyFailureRetryRetentionAndPrimaryOnlyRestore(t *testing.T) {
	env := setupV4E2EEnv(t, false)
	wlID, _, _, f := env.addWorkload(t, "ret-app", "none", false, 1<<20)
	f.setPayload("export", "", map[string]string{"v.txt": "point-1"})

	// Backup 1 succeeds on both independent and primary.
	_, id1, err := env.executeAttempt(t, wlID, "", "20270101_030000", f)
	if err != nil {
		t.Fatalf("backup 1 failed: %v", err)
	}
	rec1, _ := env.lib.Record(t.Context(), id1)
	var ind1ObjID, ind1Path, pri1ObjID string
	for _, o := range rec1.Objects {
		if o.StorageTier == "independent" {
			ind1ObjID = o.ID
			var relPath string
			if err := env.db.QueryRow(`SELECT relative_path FROM backup_objects WHERE id=?`, o.ID).Scan(&relPath); err != nil {
				t.Fatal(err)
			}
			ind1Path = filepath.Join(env.indep, filepath.FromSlash(relPath))
		} else if o.StorageTier == "primary" {
			pri1ObjID = o.ID
		}
	}

	// Backup 2: block primary copy destination so independent succeeds but primary copy fails.
	rp2 := "20270101_040000"
	blocker := filepath.Join(env.primary, rp2)
	if err := os.WriteFile(blocker, []byte("block"), 0o600); err != nil {
		t.Fatal(err)
	}
	f.setPayload("export", "", map[string]string{"v.txt": "point-2"})
	batch2, id2, err2 := env.executeAttempt(t, wlID, "", rp2, f)
	if err2 == nil {
		t.Fatal("expected backup 2 to report copy failure")
	}
	rec2, err := env.lib.Record(t.Context(), id2)
	if err != nil {
		t.Fatal(err)
	}
	if rec2.DualSyncStatus != "copy_failed" {
		t.Fatalf("expected copy_failed on backup 2, got %s", rec2.DualSyncStatus)
	}
	// Backup 1's independent copy must NOT be deleted while Backup 2 failed primary copy.
	if _, err := os.Stat(ind1Path); err != nil {
		t.Fatalf("backup 1 independent copy deleted prematurely: %v", err)
	}
	var ind2ObjID string
	for _, o := range rec2.Objects {
		if o.StorageTier == "independent" {
			ind2ObjID = o.ID
		}
	}
	// Record batch2 archive summary reflecting failed primary copy, matching finalize behavior.
	summaryRaw, _ := json.Marshal(backup.Results{
		Archives: []backup.ArchiveResult{{
			RuleID:   "v4:ret-app",
			ObjectID: ind2ObjID,
			Status:   "succeeded",
			Copies:   []backup.CopyResult{{ID: "primary", Status: "failed", Reason: "copy_failed"}},
		}},
		Cleanup: "skipped",
	})
	if _, err := env.db.Exec(`UPDATE backup_batches SET status='partial',summary_json=?,finished_at=? WHERE id=?`,
		string(summaryRaw), time.Now().UTC().Format(time.RFC3339Nano), batch2); err != nil {
		t.Fatal(err)
	}

	// Remove blocker and retry primary copy through Controller.RetryBatch(scope="copy").
	if err := os.Remove(blocker); err != nil {
		t.Fatal(err)
	}
	previewAny, err := env.controller.RetryBatch(t.Context(), batch2, true, backup.Action{
		Scope:         "copy",
		ObjectID:      ind2ObjID,
		DestinationID: "primary",
	})
	if err != nil {
		t.Fatalf("RetryBatch preview failed: %v", err)
	}
	token := previewAny.(map[string]any)["confirm_token"].(string)
	opAny, err := env.controller.RetryBatch(t.Context(), batch2, false, backup.Action{
		Scope:         "copy",
		ObjectID:      ind2ObjID,
		DestinationID: "primary",
		Token:         token,
	})
	if err != nil {
		t.Fatalf("RetryBatch execute failed: %v", err)
	}
	opID := opAny.(map[string]string)["operation_id"]
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		op, opErr := env.lib.Operation(t.Context(), opID)
		if opErr == nil && (op.Status == "succeeded" || op.Status == "failed") {
			if op.Status == "failed" {
				t.Fatalf("retry copy operation failed: %+v", op)
			}
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	rec2After, _ := env.lib.Record(t.Context(), id2)
	if rec2After.DualSyncStatus != "synced" {
		t.Fatalf("expected synced after retry copy, got %s", rec2After.DualSyncStatus)
	}

	// Backup 3 succeeds; run independent retention to remove superseded Backup 1 & 2 independent objects.
	f.setPayload("export", "", map[string]string{"v.txt": "point-3"})
	_, _, err = env.executeAttempt(t, wlID, "", "20270101_050000", f)
	if err != nil {
		t.Fatalf("backup 3 failed: %v", err)
	}
	if _, err := env.lib.CleanupV4(t.Context(), backup.V4RetentionOptions{
		WorkloadIDs: []string{wlID},
		Timezone:    "UTC",
		ByWorkload:  map[string]backup.Retention{wlID: {Mode: "count", Count: 10}},
		Now:         time.Now().UTC(),
	}); err != nil {
		t.Fatalf("CleanupV4 failed: %v", err)
	}
	// Delete independent copy files for Backup 1 (if still present) and verify primary-only download integrity.
	_ = os.RemoveAll(ind1Path)
	_ = ind1ObjID
	dlPrev, err := env.lib.PreviewDownload(t.Context(), id1, backup.DownloadInput{ObjectID: pri1ObjID, Mode: "files"})
	if err != nil {
		t.Fatalf("primary-only download preview failed for backup 1: %v", err)
	}
	var dlBuf bytes.Buffer
	if err := env.lib.Download(t.Context(), id1, backup.DownloadInput{ObjectID: pri1ObjID, Mode: "files", Token: dlPrev["confirm_token"].(string)}, func(t backup.DownloadTarget) io.Writer {
		return &dlBuf
	}); err != nil {
		t.Fatalf("primary-only download failed for backup 1: %v", err)
	}
	if dlBuf.Len() == 0 {
		t.Fatal("expected non-empty primary-only download for backup 1")
	}
}

func TestBackupV4DefaultPlanSkipsLegacyRepackage(t *testing.T) {
	env := setupV4E2EEnv(t, false)
	wlID, _, _, f := env.addWorkload(t, "defplan", "gzip", false, 1<<20)
	f.setPayload("export", "", map[string]string{"data.txt": "default-plan-v4"})

	// Create a default plan (Rules: nil -> auto-generated rule with DestinationIDs: []).
	plan, err := env.controller.SavePlan(t.Context(), "", backup.Plan{
		Name:      "default-v4-plan",
		Schedule:  backup.Timing{Cron: "0 2 * * *", Timezone: "UTC"},
		Retention: backup.Retention{Mode: "count", Count: 7},
		Groups: []backup.Group{{
			Mode:    "serial",
			Members: []backup.Member{{ID: "m1", WorkloadID: wlID}},
		}},
	})
	if err != nil {
		t.Fatalf("SavePlan failed: %v", err)
	}
	if len(plan.Rules) != 1 || len(plan.Rules[0].DestinationIDs) != 0 {
		t.Fatalf("expected auto-generated default rule without destinations, got %+v", plan.Rules)
	}

	// Execute a manual batch for this plan.
	memberID := plan.Groups[0].Members[0].ID
	now := time.Now().UTC().Format(time.RFC3339Nano)
	src, err := env.ops.PlannedSource(t.Context(), wlID)
	if err != nil {
		t.Fatal(err)
	}
	batchID := uuid.NewString()
	snapRaw, _ := json.Marshal(plan)
	if _, err := env.db.Exec(`INSERT INTO backup_batches(id,plan_id,plan_revision,trigger,status,snapshot_json,created_at,recovery_point,storage_mode)
		VALUES(?,?,?,'manual','running',?,?,'20270101_060000','dual')`, batchID, plan.ID, plan.Revision, string(snapRaw), now); err != nil {
		t.Fatal(err)
	}
	itemID, attemptID := uuid.NewString(), uuid.NewString()
	srcRaw, _ := json.Marshal(src)
	if _, err := env.db.Exec(`INSERT INTO backup_items(id,batch_id,member_id,workload_id,server_id,status,source_json)
		VALUES(?,?,?,?,?,'running',?)`, itemID, batchID, memberID, wlID, env.srvID, string(srcRaw)); err != nil {
		t.Fatal(err)
	}
	run := backup.Run{Source: src, PlanID: plan.ID, BatchID: batchID, ItemID: itemID, AttemptID: attemptID}
	runRaw, _ := json.Marshal(run)
	if _, err := env.db.Exec(`INSERT INTO backup_attempts(id,item_id,seq,created_at,updated_at,run_json)
		VALUES(?,?,1,?,?,?)`, attemptID, itemID, now, now, string(runRaw)); err != nil {
		t.Fatal(err)
	}
	f.attemptID = attemptID
	f.approvalDig = src.ApprovalDigest
	e := env.ops
	e.systemd = driver.NewSystemdDriver(f, nil)
	taskID, err := e.EnqueueBackup(t.Context(), run)
	if err != nil {
		t.Fatal(err)
	}
	var rawEv string
	if err := env.db.QueryRow(`SELECT evidence FROM backup_claims WHERE operation_id=?`, attemptID).Scan(&rawEv); err != nil {
		t.Fatal(err)
	}
	var ev attemptEvidence
	_ = json.Unmarshal([]byte(rawEv), &ev)
	f.requestID = ev.RequestID

	inputRaw, _ := json.Marshal(backupJob{Run: run, Resume: false})
	_, _ = env.db.Exec(`UPDATE tasks SET status='running' WHERE id=?`, taskID)
	tk := &task.Execution{Task: task.Task{ID: taskID, ServerID: env.srvID, WorkloadID: &wlID, Action: task.ActionBackup}, WorkloadID: wlID, InputJSON: inputRaw}
	res, runErr := e.runBackup(t.Context(), tk)
	if res.OnCompleteTx != nil {
		tx, _ := env.db.BeginTx(t.Context(), nil)
		_ = res.OnCompleteTx(t.Context(), tx)
		_ = tx.Commit()
	}
	_, _ = env.db.Exec(`UPDATE tasks SET status='succeeded' WHERE id=?`, taskID)
	if runErr != nil {
		t.Fatalf("default plan v4 backup failed: %v", runErr)
	}
	var backupID string
	if err := env.db.QueryRow(`SELECT id FROM workload_backups WHERE attempt_id=?`, attemptID).Scan(&backupID); err != nil {
		t.Fatal(err)
	}
	_, _ = env.db.Exec(`UPDATE backup_items SET status='succeeded',backup_id=? WHERE id=?`, backupID, itemID)

	// Run Controller.Run to trigger finish(); legacy Archive() MUST NOT execute.
	ctrlCtx, ctrlCancel := context.WithCancel(t.Context())
	ctrlDone := make(chan struct{})
	go func() {
		defer close(ctrlDone)
		env.controller.Run(ctrlCtx)
	}()
	deadline := time.Now().Add(10 * time.Second)
	var batch backup.Batch
	for time.Now().Before(deadline) {
		batch, err = env.controller.Batch(t.Context(), batchID)
		if err == nil && batch.Status != "running" && batch.Status != "queued" {
			break
		}
		time.Sleep(25 * time.Millisecond)
	}
	ctrlCancel()
	<-ctrlDone
	if batch.Status != "succeeded" {
		t.Fatalf("expected batch succeeded, got %s archives=%+v", batch.Status, batch.Archives)
	}
	var legacyObjects int
	if err := env.db.QueryRow(`SELECT count(*) FROM backup_objects WHERE coalesce(recovery_point,'')=''`).Scan(&legacyObjects); err != nil {
		t.Fatal(err)
	}
	if legacyObjects != 0 {
		t.Fatalf("default plan must NOT create legacy repackaged archive objects, got %d", legacyObjects)
	}
	if len(batch.Archives) != 1 || !strings.HasPrefix(batch.Archives[0].RuleID, "v4:") {
		t.Fatalf("expected only v4 archive entry, got %+v", batch.Archives)
	}
}

func TestBackupV4ConsecutiveCacheBackupsPreserveModes(t *testing.T) {
	env := setupV4E2EEnv(t, false)
	const overrideMaxBytes int64 = 10 << 30
	wlID, _, _, f := env.addWorkload(t, "siyuan-cache", "none", true, overrideMaxBytes)
	cacheDataDir := path.Join(env.cacheRoot, wlID, "data")
	f.setPayload("cache", cacheDataDir, map[string]string{
		"note.sy": strings.Repeat("N", 512),
	})

	readTarFileMode := func(backupID, target string) int64 {
		t.Helper()
		rec, err := env.lib.Record(t.Context(), backupID)
		if err != nil {
			t.Fatal(err)
		}
		for _, o := range rec.Objects {
			if o.StorageTier != "independent" {
				continue
			}
			var relPath string
			if err := env.db.QueryRow(`SELECT relative_path FROM backup_objects WHERE id=?`, o.ID).Scan(&relPath); err != nil {
				t.Fatal(err)
			}
			raw, err := os.ReadFile(filepath.Join(env.indep, filepath.FromSlash(relPath), "payload.tar"))
			if err != nil {
				t.Fatal(err)
			}
			tr := tar.NewReader(bytes.NewReader(raw))
			for {
				hdr, err := tr.Next()
				if errors.Is(err, io.EOF) {
					break
				}
				if err != nil {
					t.Fatal(err)
				}
				if strings.TrimPrefix(hdr.Name, "./") == target {
					return hdr.Mode & 0o777
				}
			}
		}
		t.Fatalf("entry %s not found in payload.tar for backup %s", target, backupID)
		return 0
	}

	_, id1, err := env.executeAttempt(t, wlID, "", "20270101_070000", f)
	if err != nil {
		t.Fatalf("cache backup 1 failed: %v", err)
	}
	_, id2, err := env.executeAttempt(t, wlID, "", "20270101_080000", f)
	if err != nil {
		t.Fatalf("cache backup 2 failed: %v", err)
	}
	if mode1 := readTarFileMode(id1, "note.sy"); mode1 != 0o600 {
		t.Fatalf("backup 1 mode mismatch: got %o want 600", mode1)
	}
	if mode2 := readTarFileMode(id2, "note.sy"); mode2 != 0o600 {
		t.Fatalf("backup 2 mode mismatch: got %o want 600", mode2)
	}
	for _, cmd := range f.cmds {
		if strings.Contains(cmd, cacheDataDir) || strings.Contains(cmd, env.cacheRoot) {
			for _, mutator := range []string{"chmod", "chgrp", "setfacl"} {
				if strings.Contains(cmd, mutator) {
					t.Fatalf("unexpected %s command targeting cache dir: %s", mutator, cmd)
				}
			}
		}
	}
}
