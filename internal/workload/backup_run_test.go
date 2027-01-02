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
	"io"
	"mime/multipart"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/kongshan4219/stackpier/internal/apperr"
	"github.com/kongshan4219/stackpier/internal/artifact"
	"github.com/kongshan4219/stackpier/internal/backup"
	"github.com/kongshan4219/stackpier/internal/config"
	"github.com/kongshan4219/stackpier/internal/remote"
	"github.com/kongshan4219/stackpier/internal/server"
	"github.com/kongshan4219/stackpier/internal/store"
	"github.com/kongshan4219/stackpier/internal/task"
	"github.com/kongshan4219/stackpier/internal/workload/driver"
)

type fakeBackupRunExec struct {
	mu           sync.Mutex
	launchCount  int
	ackCount     int
	ackErr       error
	unitStates   []string
	statusIdx    int
	failAfterRun bool
	failFetch    bool
	fetchAt      func()
	archive      []byte
	archiveSHA   string
	receiptJSON  string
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
	cmds         []string
}

func (f *fakeBackupRunExec) Exec(_ context.Context, _ remote.Target, cmd string) (remote.CommandResult, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	norm := strings.ReplaceAll(cmd, `'\''`, `'`)
	f.cmds = append(f.cmds, norm)
	switch {
	case strings.Contains(norm, "id -u") && !strings.Contains(norm, "id -g"):
		return remote.CommandResult{Stdout: "0\n"}, nil
	case strings.Contains(norm, "cat /proc/self/mountinfo"):
		return remote.CommandResult{Stdout: "22 1 8:1 / / rw,relatime - ext4 /dev/sda1 rw\n"}, nil
	case strings.Contains(norm, "stat -c 'DIR|%n|%u|%a'"):
		return remote.CommandResult{Stdout: "DIR|/|0|755\nDIR|/opt|0|755\nDIR|/opt/stackpier|0|755\nDIR|/opt/stackpier/workloads|0|755\nDIR|/opt/stackpier/workloads/demo|0|755\nDIR|/etc|0|755\nDIR|/etc/systemd|0|755\nDIR|/etc/systemd/system|0|755\n"}, nil
	case strings.Contains(norm, "systemctl show --all -p Id,LoadState"):
		return remote.CommandResult{Stdout: "Id=stackpier-demo.service\nLoadState=loaded\nActiveState=active\nFragmentPath=/etc/systemd/system/stackpier-demo.service\nUnitFileState=enabled\nDropInPaths=\nNeedDaemonReload=no\n"}, nil
	case strings.Contains(norm, "FILE|%s|%s|%s"):
		return remote.CommandResult{Stdout: f.invOut}, nil
	case strings.Contains(norm, "echo LINK"):
		switch {
		case strings.Contains(norm, "/state/identity.json"),
			strings.Contains(norm, "/state/release.json"),
			strings.Contains(norm, "/state/version.json"),
			strings.Contains(norm, "/etc/systemd/system/stackpier-demo.service"),
			strings.Contains(norm, "/workloads/demo/.env"),
			strings.Contains(norm, "/project/app"),
			strings.Contains(norm, "/project/backup.sh"),
			strings.Contains(norm, "/intent.json"),
			strings.Contains(norm, "/runner.sh"),
			strings.Contains(norm, "/env.file"),
			strings.Contains(norm, "/archive.tar.gz"):
			return remote.CommandResult{Stdout: "FILE\n"}, nil
		case strings.Contains(norm, "/state/sync-plan.json"),
			strings.Contains(norm, "/state/restore.json"):
			return remote.CommandResult{Stdout: "NONE\n"}, nil
		case strings.Contains(norm, "/work/receipt.json"):
			if f.receiptJSON == "" {
				return remote.CommandResult{Stdout: "NONE\n"}, nil
			}
			return remote.CommandResult{Stdout: "FILE\n"}, nil
		case strings.Contains(norm, "/backup/"+f.attemptID):
			if f.launchCount == 0 {
				return remote.CommandResult{Stdout: "NONE\n"}, nil
			}
			return remote.CommandResult{Stdout: "DIR\n"}, nil
		case strings.Contains(norm, "/state"),
			strings.Contains(norm, "/project"),
			strings.Contains(norm, "p='/opt/stackpier/workloads/demo'\n"):
			return remote.CommandResult{Stdout: "DIR\n"}, nil
		default:
			return remote.CommandResult{Stdout: "NONE\n"}, nil
		}
	case strings.Contains(norm, "cat -- ") && strings.Contains(norm, "stackpier-demo.service"):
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
		return remote.CommandResult{Stdout: f.receiptJSON}, nil
	case strings.Contains(norm, "stat -c '%F|%h|%a'") && strings.Contains(norm, "backup.sh"):
		return remote.CommandResult{Stdout: "regular file|1|755\n"}, nil
	case strings.Contains(norm, "sha256sum -- ") && strings.Contains(norm, "stackpier-demo.service"):
		return remote.CommandResult{Stdout: f.unitSHA + "  stackpier-demo.service\n"}, nil
	case strings.Contains(norm, "sha256sum -- ") && strings.Contains(norm, "/.env"):
		return remote.CommandResult{Stdout: f.envSHA + "  .env\n"}, nil
	case strings.Contains(norm, "sha256sum -- ") && strings.Contains(norm, "/project/app"):
		return remote.CommandResult{Stdout: f.appSHA + "  app\n"}, nil
	case strings.Contains(norm, "sha256sum -- ") && strings.Contains(norm, "backup.sh"):
		return remote.CommandResult{Stdout: f.scriptSHA + "  backup.sh\n"}, nil
	case strings.Contains(norm, "sha256sum -- ") && strings.Contains(norm, "archive.tar.gz"):
		return remote.CommandResult{Stdout: f.archiveSHA + "  archive.tar.gz\n"}, nil
	case strings.Contains(norm, "stat -c '%F|%h|%u|%s'") && strings.Contains(norm, "receipt.json"):
		return remote.CommandResult{Stdout: "regular file|1|0|128\n"}, nil
	case strings.Contains(norm, "stat -c '%F|%h|%u|%s'") && strings.Contains(norm, "archive.tar.gz"):
		return remote.CommandResult{Stdout: "regular file|1|0|" + itoaInt(len(f.archive)) + "\n"}, nil
	case strings.Contains(norm, "df -Pk"):
		return remote.CommandResult{Stdout: "1073741824\n"}, nil
	case strings.Contains(norm, "id -u") && strings.Contains(norm, "id -g"):
		return remote.CommandResult{Stdout: "0 0\n"}, nil
	case strings.Contains(norm, "systemd-run --unit="):
		f.launchCount++
		if f.failAfterRun {
			return remote.CommandResult{}, errors.New("ssh dropped after launch")
		}
		return remote.CommandResult{ExitCode: 0}, nil
	case strings.Contains(norm, "systemctl show --no-pager -p LoadState"):
		state := "LoadState=loaded\nActiveState=inactive\nSubState=dead\nResult=success\n"
		if f.statusIdx < len(f.unitStates) {
			state = f.unitStates[f.statusIdx]
			f.statusIdx++
		}
		return remote.CommandResult{Stdout: state}, nil
	case strings.Contains(norm, "systemctl stop --") && strings.Contains(norm, "systemctl reset-failed --"):
		f.ackCount++
		if f.ackErr != nil {
			return remote.CommandResult{ExitCode: 1}, f.ackErr
		}
		return remote.CommandResult{ExitCode: 0}, nil
	default:
		return remote.CommandResult{ExitCode: 0}, nil
	}
}

func (f *fakeBackupRunExec) FetchHostKey(_ context.Context, _ remote.Target) (string, error) {
	return "fp-1", nil
}

func (f *fakeBackupRunExec) ExecStreamSplit(_ context.Context, _ remote.Target, _ string, stdout, _ io.Writer, _ int) (string, int, error) {
	f.mu.Lock()
	data := append([]byte(nil), f.archive...)
	fail, onFetch := f.failFetch, f.fetchAt
	f.mu.Unlock()
	if onFetch != nil {
		onFetch()
	}
	if fail {
		_, err := stdout.Write(data[:len(data)/2])
		if err != nil {
			return "", 1, err
		}
		return "", 1, errors.New("ssh fetch interrupted")
	}
	_, err := stdout.Write(data)
	return "", 0, err
}

func itoaInt(n int) string {
	b, _ := json.Marshal(n)
	return string(b)
}

func uploadWorkloadTestTemplate(t *testing.T, templates *artifact.Projects, name string, files map[string]string) (string, int64) {
	t.Helper()
	prev, err := templates.PreviewUpload(t.Context(), name)
	if err != nil {
		t.Fatal(err)
	}
	var buf bytes.Buffer
	mw := multipart.NewWriter(&buf)
	manifest := `{"template_name":"` + name + `","upload_token":"` + prev.Token + `","confirm_overwrite":`
	if prev.Confirm {
		manifest += "true"
	} else {
		manifest += "false"
	}
	manifest += `,"entries":[`
	names := make([]string, 0, len(files))
	for k := range files {
		names = append(names, k)
	}
	slices.Sort(names)
	for i, k := range names {
		if i > 0 {
			manifest += ","
		}
		manifest += `{"path":"` + k + `","type":"file","file_index":` + itoaInt(i) + `}`
	}
	manifest += `]}`
	_ = mw.WriteField("manifest", manifest)
	for i, k := range names {
		part, err := mw.CreateFormFile("file_"+itoaInt(i), k)
		if err != nil {
			t.Fatal(err)
		}
		_, _ = part.Write([]byte(files[k]))
	}
	_ = mw.Close()
	mr := multipart.NewReader(&buf, mw.Boundary())
	item, err := templates.Upload(t.Context(), mr)
	if err != nil {
		t.Fatal(err)
	}
	op, err := templates.Scan(t.Context(), item.Name)
	if err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(8 * time.Second)
	for time.Now().Before(deadline) {
		s, err := templates.Operation(t.Context(), op)
		if err != nil {
			t.Fatal(err)
		}
		if s.Status == "completed" {
			list, err := templates.List(t.Context())
			if err != nil {
				t.Fatal(err)
			}
			for _, p := range list {
				if p.Name == name && p.Latest != nil {
					return p.ID, *p.Latest
				}
			}
			t.Fatalf("template %q not found after scan", name)
		}
		if s.Status == "failed" {
			t.Fatalf("scan failed: %+v", s)
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("scan timed out for %q", name)
	return "", 0
}

func makeBackupRunArchive(t *testing.T, files map[string]string) ([]byte, string) {
	t.Helper()
	var buf bytes.Buffer
	gzw := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gzw)
	for name, body := range files {
		if err := tw.WriteHeader(&tar.Header{Name: "./" + name, Typeflag: tar.TypeReg, Mode: 0o600, Size: int64(len(body))}); err != nil {
			t.Fatal(err)
		}
		if _, err := tw.Write([]byte(body)); err != nil {
			t.Fatal(err)
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := gzw.Close(); err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(buf.Bytes())
	return buf.Bytes(), hex.EncodeToString(sum[:])
}

type backupRunEnv struct {
	db        *sql.DB
	cfg       config.Config
	templates *artifact.Projects
	lib       *backup.Library
	ops       *Operations
	fake      *fakeBackupRunExec
	wlID      string
	srvID     string
	tplID     string
	version   int64
	run       backup.Run
}

func setupBackupRunEnv(t *testing.T, approve bool) *backupRunEnv {
	t.Helper()
	ctx := context.Background()
	root := t.TempDir()
	dataDir := filepath.Join(root, "data")
	artifactDir := filepath.Join(root, "artifacts")
	backupDir := filepath.Join(root, "backups")
	for _, dir := range []string{dataDir, artifactDir, backupDir} {
		if err := os.MkdirAll(dir, 0o700); err != nil {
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
		DataDir:           dataDir,
		DBPath:            dbPath,
		ArtifactDir:       artifactDir,
		WorkloadBackupDir: backupDir,
		MasterKey:         strings.Repeat("k", 32),
		BackupLimits:      config.DefaultBackupLimits(),
	}
	templates := artifact.NewProjects(db, cfg.ArtifactDir, 64<<20)
	if err := templates.Start(ctx); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { templates.Close() })

	scriptBody := "#!/bin/sh\necho ok > \"$STACKPIER_BACKUP_DIR/data.txt\"\n"
	tplID, ver := uploadWorkloadTestTemplate(t, templates, "demo-tpl", map[string]string{
		"backup.sh": scriptBody,
		"app":       "#!/bin/sh\n",
	})

	lib, err := backup.OpenLibrary(ctx, db, cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { lib.Close() })
	lib.SetTemplates(templates)

	if approve {
		if _, err := lib.SaveTemplateBackupConfig(ctx, tplID, backup.TemplateBackupConfigInput{
			Revision:   0,
			Enabled:    true,
			RunAs:      "root",
			EnvNames:   []string{"DB_PASS"},
			TimeoutSec: 60,
			MaxBytes:   1 << 20,
		}); err != nil {
			t.Fatal(err)
		}

	}

	srvID := uuid.NewString()
	now := time.Now().UTC().Format(time.RFC3339Nano)
	if _, err := db.Exec(`INSERT INTO servers(id,name,host,port,username,auth_type,ssh_secret,host_key_fingerprint,managed_root,status,created_at,updated_at)
		VALUES(?, 'srv', '127.0.0.1', 22, 'root', 'password', 'enc', 'fp-1', '/opt/stackpier', 'online', ?, ?)`, srvID, now, now); err != nil {
		t.Fatal(err)
	}

	chain, err := templates.Chain(ctx, tplID, ver, ver)
	if err != nil || len(chain) == 0 {
		t.Fatalf("failed to load template chain: %v", err)
	}
	wlID := uuid.NewString()
	relTask := uuid.NewString()
	envMap := map[string]string{"DB_PASS": "secret"}
	rendered, _ := driver.RenderEnvFile(envMap)
	envSHA := digest(rendered)
	unitBody := "# StackPier workload " + wlID + "\n[Unit]\nDescription=demo\n"
	unitSHA := digest(unitBody)
	rel := driver.Release{ID: wlID, Task: relTask, Version: ver, Revision: 1, At: now}
	relRaw, _ := json.Marshal(rel)
	verObj := driver.RemoteVersion{ID: wlID, Task: relTask, TemplateID: tplID, Version: ver, Entries: chain[len(chain)-1].Entries}
	verRaw, _ := json.Marshal(verObj)
	rt := runtimeState{
		SyncTask:     relTask,
		ManifestHash: objectHash(verObj),
		ReleaseTask:  relTask,
		ReleaseHash:  objectHash(rel),
		UnitSHA:      unitSHA,
		EnvSHA:       envSHA,
	}
	rtRaw, _ := json.Marshal(rt)
	specRaw := `{"executable":"app"}`
	envRaw, _ := json.Marshal(envMap)
	if _, err := db.Exec(`INSERT INTO workloads(id,server_id,template_id,slug,name,description,type,spec_json,env_json,config_revision,deployed_revision,desired_state,observed_state,remote_touched,runtime_json,synced_version,deployed_version,created_at,updated_at)
		VALUES(?,?,?,?,?, '', 'binary', ?, ?, 1, 1, 'running', 'running', 1, ?, ?, ?, ?, ?)`,
		wlID, srvID, tplID, "demo", "demo", specRaw, string(envRaw), string(rtRaw), ver, ver, now, now); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO backup_publications(workload_id,version,revision,task_id,release_digest,spec_json,env_json,desired_state)
		VALUES(?,?,?,?,?,?,?,?)`, wlID, ver, 1, relTask, rt.ReleaseHash, specRaw, string(envRaw), "running"); err != nil {
		t.Fatal(err)
	}

	archiveData, archiveSHA := makeBackupRunArchive(t, map[string]string{"data.txt": "hello backup"})
	receiptRaw, _ := json.Marshal(map[string]any{
		"status":            "sealed",
		"archive_sha256":    archiveSHA,
		"archive_size":      len(archiveData),
		"uncompressed_size": 12,
		"entry_count":       1,
	})
	sumScript := sha256.Sum256([]byte(scriptBody))
	sumApp := sha256.Sum256([]byte("#!/bin/sh\n"))
	ident := driver.ProjectIdentity{Server: srvID, ID: wlID, Slug: "demo", Type: "binary", TemplateID: tplID}
	identRaw, _ := json.Marshal(ident)

	var invBuf strings.Builder
	for _, e := range chain[len(chain)-1].Entries {
		if e.Type == "file" {
			invBuf.WriteString("FILE|" + e.Path + "|" + itoaInt(int(e.Mode&0o777)) + "|1\n")
		}
	}
	invOut := invBuf.String()
	// Format octal modes cleanly for inventory output.
	invBuf.Reset()
	for _, e := range chain[len(chain)-1].Entries {
		if e.Type == "file" {
			mode := e.Mode & 0o777
			d1, d2, d3 := (mode>>6)&7, (mode>>3)&7, mode&7
			invBuf.WriteString("FILE|" + e.Path + "|" + itoaInt(int(d1)) + itoaInt(int(d2)) + itoaInt(int(d3)) + "|1\n")
		}
	}
	invOut = invBuf.String()
	fake := &fakeBackupRunExec{
		archive:     archiveData,
		archiveSHA:  archiveSHA,
		receiptJSON: string(receiptRaw),
		identJSON:   string(identRaw),
		relJSON:     string(relRaw),
		verJSON:     string(verRaw),
		invOut:      invOut,
		envSHA:      envSHA,
		unitSHA:     unitSHA,
		unitBody:    unitBody,
		appSHA:      hex.EncodeToString(sumApp[:]),
		scriptSHA:   hex.EncodeToString(sumScript[:]),
		releaseTask: relTask,
		version:     ver,
		revision:    1,
		runAs:       "root",
		maxBytes:    1 << 20,
		maxEntries:  cfg.BackupLimits.MaxEntries,
		id:          ident,
	}

	srvRepo := server.NewRepository(db)
	wlSvc := NewService(db, nil, func(context.Context, string, driver.WorkloadRef) error { return nil })
	wlSvc.UseProjectTemplates(templates)
	taskSvc := task.NewService(db, nil, nil)
	taskSvc.UseProjectTemplates()
	ops := NewOperations(wlSvc, taskSvc, srvRepo, driver.NewSystemdDriver(fake, nil), nil, cfg)
	ops.SetBackupLibrary(lib)

	env := &backupRunEnv{
		db: db, cfg: cfg, templates: templates, lib: lib, ops: ops,
		fake: fake, wlID: wlID, srvID: srvID, tplID: tplID, version: ver,
	}
	if approve {
		src, err := ops.PlannedSource(ctx, wlID)
		if err != nil {
			t.Fatalf("PlannedSource failed: %v", err)
		}
		batchID, itemID, attemptID := uuid.NewString(), uuid.NewString(), uuid.NewString()
		if _, err := db.Exec(`INSERT INTO backup_batches(id,plan_revision,trigger,status,snapshot_json,created_at) VALUES(?,1,'manual','running','{}',?)`, batchID, now); err != nil {
			t.Fatal(err)
		}
		srcRaw, _ := json.Marshal(src)
		if _, err := db.Exec(`INSERT INTO backup_items(id,batch_id,member_id,workload_id,server_id,status,source_json) VALUES(?,?,'m1',?,?,'waiting',?)`, itemID, batchID, wlID, srvID, string(srcRaw)); err != nil {
			t.Fatal(err)
		}
		env.run = backup.Run{Source: src, BatchID: batchID, ItemID: itemID, AttemptID: attemptID}
		runRaw, _ := json.Marshal(env.run)
		if _, err := db.Exec(`INSERT INTO backup_attempts(id,item_id,seq,created_at,updated_at,run_json) VALUES(?,?,1,?,?,?)`, attemptID, itemID, now, now, string(runRaw)); err != nil {
			t.Fatal(err)
		}
		fake.attemptID = attemptID
		fake.approvalDig = src.ApprovalDigest
	}
	return env
}

func (e *backupRunEnv) runTaskDirectly(t *testing.T, taskID string, resume bool) error {
	t.Helper()
	inputRaw, _ := json.Marshal(backupJob{Run: e.run, Resume: resume})
	exec := &task.Execution{
		Task:       task.Task{ID: taskID, ServerID: e.srvID, WorkloadID: &e.wlID, Action: task.ActionBackup},
		WorkloadID: e.wlID,
		InputJSON:  inputRaw,
	}
	var rawEv string
	if err := e.db.QueryRow("SELECT evidence FROM backup_claims WHERE operation_id=?", e.run.AttemptID).Scan(&rawEv); err == nil {
		var ev attemptEvidence
		if json.Unmarshal([]byte(rawEv), &ev) == nil {
			e.fake.requestID = ev.RequestID
		}
	}
	_, _ = e.db.Exec("UPDATE tasks SET status='running' WHERE id=?", taskID)
	res, err := e.ops.runBackup(context.Background(), exec)
	if res.OnCompleteTx != nil {
		tx, txErr := e.db.Begin()
		if txErr != nil {
			t.Fatal(txErr)
		}
		if err2 := res.OnCompleteTx(context.Background(), tx); err2 != nil {
			_ = tx.Rollback()
			t.Fatal(err2)
		}
		if err2 := tx.Commit(); err2 != nil {
			t.Fatal(err2)
		}
	}
	status := "succeeded"
	if err != nil {
		status = "failed"
	}
	_, _ = e.db.Exec("UPDATE tasks SET status=? WHERE id=?", status, taskID)
	return err
}

func TestBackupRunArchiveRejection(t *testing.T) {
	for _, source := range []string{"remote", "ingest", "ingest_ack_retry", "unsafe", "unsafe_ack_retry"} {
		t.Run(source, func(t *testing.T) {
			env := setupBackupRunEnv(t, true)
			f := env.fake
			reason, status, code := "empty_backup", 422, "BACKUP_INCOMPATIBLE"
			retry := strings.HasSuffix(source, "_ack_retry")
			if source == "remote" {
				f.receiptJSON = `{"status":"failed","reason":"empty_backup"}`
			} else {
				var files map[string]string
				if strings.HasPrefix(source, "unsafe") {
					files = map[string]string{"../escape": "x"}
					reason, status, code = "unsafe_entry", 409, apperr.CodeConflict
				}
				f.archive, f.archiveSHA = makeBackupRunArchive(t, files)
				raw, err := json.Marshal(map[string]any{
					"status": "sealed", "archive_sha256": f.archiveSHA, "archive_size": len(f.archive),
					"uncompressed_size": 0, "entry_count": 1,
				})
				if err != nil {
					t.Fatal(err)
				}
				f.receiptJSON = string(raw)
			}
			taskID, err := env.ops.EnqueueBackup(t.Context(), env.run)
			if err != nil {
				t.Fatal(err)
			}
			wantACKs := 1
			if retry {
				f.ackErr = errors.New("cleanup interrupted")
				if err := env.runTaskDirectly(t, taskID, false); err == nil {
					t.Fatal("expected cleanup failure")
				}
				f.ackErr = nil
				f.archive = nil // Any repeated fetch must fail verification.
				taskID, err = env.ops.ReconcileBackup(t.Context(), env.run)
				if err != nil {
					t.Fatal(err)
				}
				wantACKs++
			}
			err = env.runTaskDirectly(t, taskID, retry)
			var app *apperr.AppError
			if !errors.As(err, &app) || app.Status != status || app.Code != code || app.Details.(map[string]any)["reason"] != reason {
				t.Fatalf("unexpected error: %#v", err)
			}
			var stage, got string
			if err := env.db.QueryRow("SELECT stage,reason FROM backup_attempts WHERE id=?", env.run.AttemptID).Scan(&stage, &got); err != nil {
				t.Fatal(err)
			}
			if stage != "failed" || got != reason || f.ackCount != wantACKs || f.launchCount != 1 {
				t.Fatalf("stage=%s reason=%s ack=%d", stage, got, f.ackCount)
			}
		})
	}
}

func TestBackupRunThreeStepHappyPath(t *testing.T) {
	env := setupBackupRunEnv(t, true)
	ctx := context.Background()

	taskID, err := env.ops.EnqueueBackup(ctx, env.run)
	if err != nil {
		t.Fatalf("EnqueueBackup failed: %v", err)
	}
	if err := env.runTaskDirectly(t, taskID, false); err != nil {
		var reason string
		_ = env.db.QueryRow("SELECT reason FROM backup_attempts WHERE id=?", env.run.AttemptID).Scan(&reason)
		t.Fatalf("runBackup failed: err=%v reason=%s lastCmd=%s", err, reason, env.fake.cmds[len(env.fake.cmds)-1])
	}
	var stage, unit string
	if err := env.db.QueryRow("SELECT stage, systemd_unit FROM backup_attempts WHERE id=?", env.run.AttemptID).Scan(&stage, &unit); err != nil {
		t.Fatal(err)
	}
	if stage != "acknowledged" || unit != driver.BackupSystemdUnitName(env.run.AttemptID) {
		t.Fatalf("unexpected attempt stage=%q unit=%q", stage, unit)
	}
	if env.fake.launchCount != 1 || env.fake.ackCount != 1 {
		t.Fatalf("launchCount=%d ackCount=%d", env.fake.launchCount, env.fake.ackCount)
	}
	var archiveDigest string
	if err := env.db.QueryRow("SELECT archive_digest FROM workload_backups WHERE attempt_id=? AND status='available'", env.run.AttemptID).Scan(&archiveDigest); err != nil {
		t.Fatal(err)
	}
	if archiveDigest != env.fake.archiveSHA {
		t.Fatalf("archive_digest=%s want %s", archiveDigest, env.fake.archiveSHA)
	}
}

func TestBackupRunDisconnectResumeDoesNotRerunScript(t *testing.T) {
	env := setupBackupRunEnv(t, true)
	ctx := context.Background()
	env.fake.failAfterRun = true

	task1, err := env.ops.EnqueueBackup(ctx, env.run)
	if err != nil {
		t.Fatal(err)
	}
	if err := env.runTaskDirectly(t, task1, false); err == nil {
		t.Fatalf("expected disconnect failure on first run")
	}
	if env.fake.launchCount != 1 {
		t.Fatalf("expected 1 launch, got %d", env.fake.launchCount)
	}

	// Reconnect and reconcile: must query status and fetch archive without re-launching backup.sh.
	env.fake.failAfterRun = false
	task2, err := env.ops.ReconcileBackup(ctx, env.run)
	if err != nil {
		t.Fatalf("ReconcileBackup failed: %v", err)
	}
	if err := env.runTaskDirectly(t, task2, true); err != nil {
		t.Fatalf("resumed runBackup failed: %v", err)
	}
	if env.fake.launchCount != 1 {
		t.Fatalf("script MUST NOT be re-run on resume, launchCount=%d", env.fake.launchCount)
	}
	if env.fake.ackCount != 1 {
		t.Fatalf("expected 1 ack cleanup, got %d", env.fake.ackCount)
	}
}

func TestBackupRunCompressedArchiveResume(t *testing.T) {
	env := setupBackupRunEnv(t, true)
	ctx := t.Context()
	body := strings.Repeat("compressible backup data\n", 16384)
	f := env.fake
	f.archive, f.archiveSHA = makeBackupRunArchive(t, map[string]string{"data.txt": body})
	if len(f.archive)*10 >= len(body) {
		t.Fatal("fixture requires high compression ratio")
	}
	receipt, err := json.Marshal(map[string]any{
		"status": "sealed", "archive_sha256": f.archiveSHA, "archive_size": len(f.archive),
		"uncompressed_size": len(body), "entry_count": 1,
	})
	if err != nil {
		t.Fatal(err)
	}
	f.receiptJSON = string(receipt)
	f.failAfterRun = true
	task1, err := env.ops.EnqueueBackup(ctx, env.run)
	if err != nil {
		t.Fatal(err)
	}
	if err := env.runTaskDirectly(t, task1, false); err == nil {
		t.Fatal("expected interrupted export")
	}
	if f.launchCount != 1 || f.ackCount != 0 {
		t.Fatalf("unexpected launch=%d ack=%d", f.launchCount, f.ackCount)
	}
	f.failAfterRun = false
	task2, err := env.ops.ReconcileBackup(ctx, env.run)
	if err != nil {
		t.Fatal(err)
	}
	if err := env.runTaskDirectly(t, task2, true); err != nil {
		t.Fatal(err)
	}
	var size int64
	var status, stage string
	if err := env.db.QueryRow("SELECT size_bytes,status FROM workload_backups WHERE attempt_id=?", env.run.AttemptID).Scan(&size, &status); err != nil {
		t.Fatal(err)
	}
	if err := env.db.QueryRow("SELECT stage FROM backup_attempts WHERE id=?", env.run.AttemptID).Scan(&stage); err != nil {
		t.Fatal(err)
	}
	if size != int64(len(body)) || status != "available" || stage != "acknowledged" || f.launchCount != 1 || f.ackCount != 1 {
		t.Fatalf("size=%d status=%s stage=%s launch=%d ack=%d", size, status, stage, f.launchCount, f.ackCount)
	}
}

func TestBackupRunCleanupFailureDoesNotRollbackAndRetriesAckOnly(t *testing.T) {
	env := setupBackupRunEnv(t, true)
	ctx := context.Background()
	env.fake.ackErr = errors.New("temporary cleanup failure")

	task1, err := env.ops.EnqueueBackup(ctx, env.run)
	if err != nil {
		t.Fatal(err)
	}
	if err := env.runTaskDirectly(t, task1, false); err == nil {
		t.Fatalf("expected cleanup error")
	}
	// Backup record MUST remain indexed and available despite cleanup failure.
	var bkID, stage string
	if err := env.db.QueryRow("SELECT id FROM workload_backups WHERE attempt_id=? AND status='available'", env.run.AttemptID).Scan(&bkID); err != nil || bkID == "" {
		t.Fatalf("expected committed backup record, err=%v", err)
	}
	if err := env.db.QueryRow("SELECT stage FROM backup_attempts WHERE id=?", env.run.AttemptID).Scan(&stage); err != nil || stage != "indexed" {
		t.Fatalf("expected stage=indexed, got %q err=%v", stage, err)
	}

	// Retry only runs AckBackupCleanup.
	env.fake.ackErr = nil
	task2, err := env.ops.ReconcileBackup(ctx, env.run)
	if err != nil {
		t.Fatalf("ReconcileBackup after cleanup failure failed: %v", err)
	}
	if err := env.runTaskDirectly(t, task2, true); err != nil {
		t.Fatalf("reconcile cleanup failed: %v", err)
	}
	if env.fake.launchCount != 1 || env.fake.ackCount != 2 {
		t.Fatalf("launchCount=%d ackCount=%d", env.fake.launchCount, env.fake.ackCount)
	}
	if err := env.db.QueryRow("SELECT stage FROM backup_attempts WHERE id=?", env.run.AttemptID).Scan(&stage); err != nil || stage != "acknowledged" {
		t.Fatalf("cleanup retry stage=%q err=%v", stage, err)
	}
}

func TestBackupRunCleanupReconcileClearsItemReason(t *testing.T) {
	env := setupBackupRunEnv(t, true)
	ctrl := backup.NewController(env.db, env.lib, env.cfg, env.ops)
	ctx := context.Background()
	env.fake.ackErr = errors.New("temporary cleanup failure")

	task1, err := env.ops.EnqueueBackup(ctx, env.run)
	if err != nil {
		t.Fatal(err)
	}
	if err := env.runTaskDirectly(t, task1, false); err == nil {
		t.Fatalf("expected cleanup error")
	}
	var bkID, stage, reason string
	if err := env.db.QueryRow("SELECT id FROM workload_backups WHERE attempt_id=? AND status='available'", env.run.AttemptID).Scan(&bkID); err != nil || bkID == "" {
		t.Fatalf("expected committed backup record, err=%v", err)
	}
	if err := env.db.QueryRow("SELECT stage, reason FROM backup_attempts WHERE id=?", env.run.AttemptID).Scan(&stage, &reason); err != nil || stage != "indexed" || reason != "cleanup_pending" {
		t.Fatalf("expected stage=indexed reason=cleanup_pending, got stage=%q reason=%q err=%v", stage, reason, err)
	}

	// Simulate the terminal batch/item state produced by Controller after cleanup failure.
	if _, err := env.db.Exec(`UPDATE backup_items SET status='succeeded', reason='cleanup_pending', backup_id=? WHERE id=?`, bkID, env.run.ItemID); err != nil {
		t.Fatal(err)
	}
	if _, err := env.db.Exec(`UPDATE backup_batches SET status='succeeded' WHERE id=?`, env.run.BatchID); err != nil {
		t.Fatal(err)
	}
	b, err := ctrl.Batch(ctx, env.run.BatchID)
	if err != nil {
		t.Fatal(err)
	}
	if b.Items[0].Status != "succeeded" || b.Items[0].Reason != "cleanup_pending" || b.Items[0].Attempts[0].Stage != "indexed" || b.Items[0].Attempts[0].Reason != "cleanup_pending" {
		t.Fatalf("unexpected pre-reconcile batch item: %+v", b.Items[0])
	}

	env.fake.ackErr = nil
	actRes, err := ctrl.AttemptAction(ctx, env.run.AttemptID, "reconcile", backup.Action{})
	if err != nil {
		t.Fatalf("AttemptAction reconcile failed: %v", err)
	}
	task2 := actRes.(map[string]string)["task_id"]
	if err := env.runTaskDirectly(t, task2, true); err != nil {
		t.Fatalf("reconcile cleanup failed: %v", err)
	}

	b, err = ctrl.Batch(ctx, env.run.BatchID)
	if err != nil {
		t.Fatal(err)
	}
	if env.fake.launchCount != 1 || env.fake.ackCount != 2 {
		t.Fatalf("launchCount=%d ackCount=%d", env.fake.launchCount, env.fake.ackCount)
	}
	item := b.Items[0]
	if item.Status != "succeeded" || item.Reason != "" || item.BackupID != bkID || item.Attempts[0].Stage != "acknowledged" || item.Attempts[0].Reason != "" {
		t.Fatalf("expected item reason cleared after reconcile ACK, got %+v", item)
	}
}

func TestBackupRunScriptOnlyAndFrozenMode(t *testing.T) {
	ctx := context.Background()
	env := setupBackupRunEnv(t, false)
	src, err := env.ops.PlannedSource(ctx, env.wlID)
	if err != nil || src.RunAs != "root" || src.RequiresRunning || src.ContainerAccess || src.MaxBytes != env.cfg.BackupLimits.MaxItemBytes {
		t.Fatalf("backup.sh must suffice with root and global limits: %+v %v", src, err)
	}
	// Old disabled/non-root settings no longer gate backup. Keep the approved
	// allowlist and operational bounds so existing scripts need not be edited.
	_, err = env.lib.SaveTemplateBackupConfig(ctx, env.tplID, backup.TemplateBackupConfigInput{
		Enabled: false, RunAs: "app", RequiresRunning: true, ContainerAccess: true,
		EnvNames: []string{"DB_PASS"}, TimeoutSec: 60, MaxBytes: 1 << 20,
	})
	if err != nil {
		t.Fatal(err)
	}
	src, err = env.ops.PlannedSource(ctx, env.wlID)
	if err != nil || src.RunAs != "root" || src.RequiresRunning || src.ContainerAccess || src.TimeoutSec != 60 || src.MaxBytes != 1<<20 || !slices.Equal(src.EnvNames, []string{"DB_PASS"}) {
		t.Fatalf("obsolete template config must not gate new execution: %+v %v", src, err)
	}

	envFrozen := setupBackupRunEnv(t, true)
	if _, err := envFrozen.db.Exec(`UPDATE backup_system_state SET mode='frozen_legacy' WHERE id=1`); err != nil {
		t.Fatal(err)
	}
	if _, err := envFrozen.ops.PlannedSource(ctx, envFrozen.wlID); err == nil {
		t.Fatalf("expected frozen_legacy mode to block backup source")
	}
	if _, err := envFrozen.ops.EnqueueBackup(ctx, envFrozen.run); err == nil {
		t.Fatalf("expected frozen_legacy mode to block EnqueueBackup")
	}
}

func TestBackupRunPartialFetchResetsProgress(t *testing.T) {
	env := setupBackupRunEnv(t, true)
	ctx := t.Context()
	env.fake.failFetch = true
	task1, err := env.ops.EnqueueBackup(ctx, env.run)
	if err != nil {
		t.Fatal(err)
	}
	if err := env.runTaskDirectly(t, task1, false); err == nil {
		t.Fatal("expected interrupted fetch")
	}
	var done int64
	if err := env.db.QueryRow("SELECT bytes_done FROM backup_attempts WHERE id=?", env.run.AttemptID).Scan(&done); err != nil || done != int64(len(env.fake.archive)/2) {
		t.Fatalf("partial bytes=%d %v", done, err)
	}
	env.fake.failFetch = false
	env.fake.fetchAt = func() {
		if err := env.db.QueryRow("SELECT bytes_done FROM backup_attempts WHERE id=?", env.run.AttemptID).Scan(&done); err != nil || done != 0 {
			t.Errorf("retry initial bytes=%d %v", done, err)
		}
	}
	task2, err := env.ops.ReconcileBackup(ctx, env.run)
	if err != nil {
		t.Fatal(err)
	}
	if err := env.runTaskDirectly(t, task2, true); err != nil {
		t.Fatal(err)
	}
	if err := env.db.QueryRow("SELECT bytes_done FROM backup_attempts WHERE id=?", env.run.AttemptID).Scan(&done); err != nil || done != int64(len(env.fake.archive)) {
		t.Fatalf("final bytes=%d %v", done, err)
	}
	if env.fake.launchCount != 1 || env.fake.ackCount != 1 {
		t.Fatalf("launch=%d ack=%d", env.fake.launchCount, env.fake.ackCount)
	}
}
