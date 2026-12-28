package workload_test

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/kongshan4219/stackpier/internal/apperr"
	"github.com/kongshan4219/stackpier/internal/clock"
	"github.com/kongshan4219/stackpier/internal/config"
	"github.com/kongshan4219/stackpier/internal/remote"
	"github.com/kongshan4219/stackpier/internal/server"
	"github.com/kongshan4219/stackpier/internal/task"
	"github.com/kongshan4219/stackpier/internal/workload"
	"github.com/kongshan4219/stackpier/internal/workload/driver"
)

const (
	m4MasterKey = "m4-master-key-secret-value"
	m4SSHSecret = "m4-ssh-password-secret-value"
)

var (
	m4ServiceUnitRe = regexp.MustCompile(`stackpier-[a-z0-9-]+\.service`)
	m4TimerUnitRe   = regexp.MustCompile(`stackpier-[a-z0-9-]+\.timer`)
	m4ComposeProjRe = regexp.MustCompile(`-p\s+'?(stackpier-[a-z0-9-]+)'?`)
)

type m4RecordedCmd struct {
	ServerID string
	Cmd      string
}

type m4FakeRemote struct {
	mu sync.Mutex

	commands []m4RecordedCmd
	uploads  map[string]string

	composeState    map[string]string // project -> running|stopped|failed
	composeFiles    map[string]bool   // project -> compose.yaml exists
	composeEnvFiles map[string]bool   // project -> .env exists
	composeLogs     map[string]string // project -> logs output

	candidateModel      string            // resolved stage input (optional)
	publishedModel      string            // resolved published input (optional)
	containerList       string            // project inventory for control preflight
	containerInspect    string            // projected inspect response for listed replica
	volumeBindDevices   map[string]string // Engine-local bind devices, independent of DB mount history.
	globalContainerList string            // survivor IDs in Engine summaries after down
	volumeProjects      map[string]string // local volume name -> Compose project label
	volumeWarnings      []string          // Engine may return an incomplete list with HTTP 200
	engineStreamID      string            // independent of the initial CLI probe

	serviceState map[string]string // unit -> active|inactive|failed
	timerState   map[string]string // timerUnit -> active|inactive|failed
	installed    map[string]bool   // serverID/unit -> true
	journalLogs  map[string]string // unit -> logs output

	dirExists          bool
	dirResiduals       []string
	failCmdSubstr      string
	failCmdErrText     string
	transportErrSubstr string
	transportErrMsg    string

	// Concurrency / slow-host hooks for Refresh tests.
	onSyncHook func(ctx context.Context, target remote.Target, cmd string)
	inFlight   atomic.Int32
	peakFlight atomic.Int32
}

func newM4FakeRemote() *m4FakeRemote {
	return &m4FakeRemote{
		engineStreamID:  "fixture",
		uploads:         map[string]string{},
		composeState:    map[string]string{},
		composeFiles:    map[string]bool{},
		composeEnvFiles: map[string]bool{},
		composeLogs:     map[string]string{},
		serviceState:    map[string]string{},
		timerState:      map[string]string{},
		installed:       map[string]bool{},
		journalLogs:     map[string]string{},
	}
}

func (f *m4FakeRemote) FetchHostKey(_ context.Context, _ remote.Target) (string, error) {
	return "SHA256:m4-fixture", nil
}

func (f *m4FakeRemote) Upload(ctx context.Context, target remote.Target, remotePath string, content io.Reader) error {
	data, err := io.ReadAll(content)
	if err != nil {
		return err
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.uploads[target.ServerID+":"+remotePath] = string(data)
	return nil
}

func (f *m4FakeRemote) Exec(ctx context.Context, target remote.Target, cmd string) (remote.CommandResult, error) {
	cur := f.inFlight.Add(1)
	for {
		prev := f.peakFlight.Load()
		if cur <= prev || f.peakFlight.CompareAndSwap(prev, cur) {
			break
		}
	}
	defer f.inFlight.Add(-1)

	f.mu.Lock()
	hook := f.onSyncHook
	f.mu.Unlock()

	if hook != nil && (strings.Contains(cmd, "systemctl show") || strings.Contains(cmd, "ps -a --format json")) {
		hook(ctx, target, cmd)
		if ctx.Err() != nil {
			return remote.CommandResult{}, ctx.Err()
		}
	}

	f.mu.Lock()
	defer f.mu.Unlock()

	f.commands = append(f.commands, m4RecordedCmd{ServerID: target.ServerID, Cmd: cmd})

	if f.transportErrSubstr != "" && strings.Contains(cmd, f.transportErrSubstr) {
		return remote.CommandResult{}, &remote.AuthError{Message: f.transportErrMsg}
	}
	if f.failCmdSubstr != "" && strings.Contains(cmd, f.failCmdSubstr) {
		msg := f.failCmdErrText
		if msg == "" {
			msg = "simulated command failure"
		}
		return remote.CommandResult{ExitCode: 1, Stderr: msg}, nil
	}

	// 1. Docker probe
	if strings.Contains(cmd, "probe_client DIRECT") {
		return remote.CommandResult{
			Stdout: "UID=0\nCAP_SUDO=true\nDOCKER_BIN=true\nDIRECT_ENDPOINT=unix:///run/engine.sock\nDIRECT_COMPOSE=true\nDIRECT_INFO=ok\nDIRECT_ENGINE=fixture\n",
		}, nil
	}

	// 2. Docker compose path checks
	if strings.Contains(cmd, "COMPOSE_FILE_EXISTS=") {
		proj := extractComposeProjectFromPath(cmd)
		hasCompose := f.composeFiles[proj]
		hasEnv := f.composeEnvFiles[proj]
		return remote.CommandResult{
			Stdout: fmt.Sprintf("COMPOSE_FILE_EXISTS=%t\nENV_FILE_EXISTS=%t\n", hasCompose, hasEnv),
		}, nil
	}

	if strings.Contains(cmd, "STACKPIER_CHECK_DIR_ABSENT") {
		if f.dirExists || len(f.dirResiduals) != 0 {
			return remote.CommandResult{Stdout: "STACKPIER_DIR_EXISTS\n"}, nil
		}
		return remote.CommandResult{Stdout: "STACKPIER_DIR_ABSENT\n"}, nil
	}
	if strings.Contains(cmd, "STACKPIER_CHECK_DIR_EMPTY") {
		if len(f.dirResiduals) != 0 {
			var out strings.Builder
			for _, p := range f.dirResiduals {
				fmt.Fprintf(&out, "STACKPIER_DIR_RESIDUAL|%s\n", p)
			}
			return remote.CommandResult{Stdout: out.String()}, nil
		}
		return remote.CommandResult{Stdout: "STACKPIER_DIR_EMPTY\n"}, nil
	}

	// 3. Systemd preflight
	if strings.Contains(cmd, "CAP_SYSTEMD") {
		return remote.CommandResult{
			Stdout: "UID=0\nCAP_SYSTEMD=true\nCAP_SUDO=true\n",
		}, nil
	}

	// 4. systemd-analyze calendar
	if strings.Contains(cmd, "systemd-analyze calendar") {
		if strings.Contains(cmd, "invalid-calendar") {
			return remote.CommandResult{ExitCode: 1, Stderr: "Failed to parse calendar specification 'invalid-calendar': Invalid argument"}, nil
		}
		return remote.CommandResult{Stdout: "Normalized form: ok\n"}, nil
	}

	if strings.Contains(cmd, "docker container ls -aq --no-trunc") {
		return remote.CommandResult{Stdout: f.containerList}, nil
	}
	if strings.Contains(cmd, "docker container inspect --format ") && f.containerInspect != "" {
		return remote.CommandResult{Stdout: f.containerInspect}, nil
	}
	if _, manifest, ok := strings.Cut(cmd, "xargs -0 -r realpath -e -P -z -- < "); ok {
		if records, found := f.uploads[target.ServerID+":"+strings.Trim(manifest, "'")]; found {
			return remote.CommandResult{Stdout: records}, nil
		}
		return remote.CommandResult{ExitCode: 1}, nil
	}
	if strings.HasSuffix(cmd, "' /proc/self/mountinfo") && strings.Contains(cmd, "print $3, $4, $5") {
		return remote.CommandResult{Stdout: "8:1 / /\n"}, nil
	}
	if strings.Contains(cmd, " config --format json") {
		if f.publishedModel != "" && strings.Contains(cmd, "-f '/opt/stackpier/workloads/") {
			return remote.CommandResult{Stdout: f.publishedModel}, nil
		}
		if f.candidateModel != "" && strings.Contains(cmd, "-f '/tmp/stackpier-stage-") {
			return remote.CommandResult{Stdout: f.candidateModel}, nil
		}
		return remote.CommandResult{Stdout: `{"services":{"web":{"image":"example"}}}`}, nil
	}
	// 5. Docker compose commands
	if strings.Contains(cmd, "docker compose") {
		proj := ""
		if m := m4ComposeProjRe.FindStringSubmatch(cmd); len(m) == 2 {
			proj = m[1]
		}
		switch {
		case strings.Contains(cmd, " ps -a --format json"):
			st := f.composeState[proj]
			switch st {
			case workload.ObservedStateRunning:
				return remote.CommandResult{Stdout: `[{"ID":"c1","Name":"app-1","Labels":"com.docker.compose.oneoff=False","Service":"web","State":"running","Status":"Up","ExitCode":0}]`}, nil
			case workload.ObservedStateStopped:
				return remote.CommandResult{Stdout: `[{"ID":"c1","Name":"app-1","Labels":"com.docker.compose.oneoff=False","Service":"web","State":"exited","Status":"Exited (0)","ExitCode":0}]`}, nil
			case workload.ObservedStateFailed:
				return remote.CommandResult{Stdout: `[{"ID":"c1","Name":"app-1","Labels":"com.docker.compose.oneoff=False","Service":"web","State":"exited","Status":"Exited (1)","ExitCode":1}]`}, nil
			default:
				return remote.CommandResult{Stdout: `[]`}, nil
			}
		case strings.Contains(cmd, " logs --tail "):
			return remote.CommandResult{Stdout: f.composeLogs[proj]}, nil
		case strings.Contains(cmd, " up -d --remove-orphans --no-build"):
			f.composeState[proj] = workload.ObservedStateRunning
			return remote.CommandResult{Stdout: "compose up ok\n"}, nil
		case strings.Contains(cmd, " up --no-start --remove-orphans --no-build"):
			f.composeState[proj] = workload.ObservedStateStopped
			return remote.CommandResult{Stdout: "compose create ok\n"}, nil
		case strings.Contains(cmd, " pull"):
			return remote.CommandResult{Stdout: "compose pull ok\n"}, nil
		case strings.Contains(cmd, " start"):
			f.composeState[proj] = workload.ObservedStateRunning
			return remote.CommandResult{Stdout: "compose start ok\n"}, nil
		case strings.Contains(cmd, " stop"):
			f.composeState[proj] = workload.ObservedStateStopped
			return remote.CommandResult{Stdout: "compose stop ok\n"}, nil
		case strings.Contains(cmd, " restart"):
			f.composeState[proj] = workload.ObservedStateRunning
			return remote.CommandResult{Stdout: "compose restart ok\n"}, nil
		case strings.Contains(cmd, " down"):
			delete(f.composeState, proj)
			return remote.CommandResult{Stdout: "compose down ok\n"}, nil
		}
	}

	// 6. Systemd managed timer/service preflight check script (contains both check_file and systemctl show --all -p Id)
	if strings.Contains(cmd, "check_file") && strings.Contains(cmd, "systemctl show --all -p Id") {
		var parts []string
		if svc := m4ServiceUnitRe.FindString(cmd); svc != "" {
			if f.installed[target.ServerID+"/"+svc] {
				parts = append(parts, fmt.Sprintf("Id=%s\nFragmentPath=/etc/systemd/system/%s\nLoadState=loaded", svc, svc))
			} else {
				parts = append(parts, fmt.Sprintf("Id=%s\nFragmentPath=\nLoadState=not-found", svc))
			}
		}
		if tmr := m4TimerUnitRe.FindString(cmd); tmr != "" {
			if f.installed[target.ServerID+"/"+tmr] {
				parts = append(parts, fmt.Sprintf("Id=%s\nFragmentPath=/etc/systemd/system/%s\nLoadState=loaded", tmr, tmr))
			} else {
				parts = append(parts, fmt.Sprintf("Id=%s\nFragmentPath=\nLoadState=not-found", tmr))
			}
		}
		return remote.CommandResult{Stdout: strings.Join(parts, "\n\n") + "\n"}, nil
	}

	// 7. Install unit / compose files
	if strings.Contains(cmd, "install ") {
		if svc := m4ServiceUnitRe.FindString(cmd); svc != "" && strings.Contains(cmd, "/etc/systemd/system/") {
			f.installed[target.ServerID+"/"+svc] = true
		}
		if tmr := m4TimerUnitRe.FindString(cmd); tmr != "" && strings.Contains(cmd, "/etc/systemd/system/") {
			f.installed[target.ServerID+"/"+tmr] = true
		}
		if strings.Contains(cmd, "compose.yaml") {
			proj := extractComposeProjectFromPath(cmd)
			f.composeFiles[proj] = true
		}
		if strings.Contains(cmd, "/.env") {
			proj := extractComposeProjectFromPath(cmd)
			f.composeEnvFiles[proj] = true
		}
		return remote.CommandResult{}, nil
	}

	if strings.Contains(cmd, "rm -rf --") && strings.Contains(cmd, "/workloads/") {
		proj := extractComposeProjectFromPath(cmd)
		delete(f.composeFiles, proj)
		delete(f.composeEnvFiles, proj)
		return remote.CommandResult{}, nil
	}

	// 8. Remove unit files
	if strings.Contains(cmd, "rm -f --") && strings.Contains(cmd, "/etc/systemd/system/") {
		if svc := m4ServiceUnitRe.FindString(cmd); svc != "" {
			delete(f.installed, target.ServerID+"/"+svc)
			delete(f.serviceState, target.ServerID+"/"+svc)
		}
		if tmr := m4TimerUnitRe.FindString(cmd); tmr != "" {
			delete(f.installed, target.ServerID+"/"+tmr)
			delete(f.timerState, target.ServerID+"/"+tmr)
		}
		return remote.CommandResult{}, nil
	}

	// 9. systemctl timer/service actions
	if strings.Contains(cmd, "systemctl enable --now") {
		if tmr := m4TimerUnitRe.FindString(cmd); tmr != "" {
			f.timerState[target.ServerID+"/"+tmr] = "active"
		} else if svc := m4ServiceUnitRe.FindString(cmd); svc != "" {
			f.serviceState[target.ServerID+"/"+svc] = "active"
		}
		return remote.CommandResult{}, nil
	}
	if strings.Contains(cmd, "systemctl disable --now") {
		if tmr := m4TimerUnitRe.FindString(cmd); tmr != "" {
			f.timerState[target.ServerID+"/"+tmr] = "inactive"
		} else if svc := m4ServiceUnitRe.FindString(cmd); svc != "" {
			f.serviceState[target.ServerID+"/"+svc] = "inactive"
		}
		return remote.CommandResult{}, nil
	}
	if strings.Contains(cmd, "systemctl start --") {
		if svc := m4ServiceUnitRe.FindString(cmd); svc != "" {
			// Oneshot service completes; do NOT mutate timerState!
			if _, isTimer := f.timerState[target.ServerID+"/"+strings.TrimSuffix(svc, ".service")+".timer"]; !isTimer {
				f.serviceState[target.ServerID+"/"+svc] = "active"
			}
		}
		return remote.CommandResult{}, nil
	}
	if strings.Contains(cmd, "systemctl stop --") {
		if svc := m4ServiceUnitRe.FindString(cmd); svc != "" {
			f.serviceState[target.ServerID+"/"+svc] = "inactive"
		}
		return remote.CommandResult{}, nil
	}
	if strings.Contains(cmd, "systemctl restart --") {
		if svc := m4ServiceUnitRe.FindString(cmd); svc != "" {
			f.serviceState[target.ServerID+"/"+svc] = "active"
		}
		return remote.CommandResult{}, nil
	}

	// 10. systemctl show (timer or service)
	if strings.Contains(cmd, "systemctl show") {
		if tmr := m4TimerUnitRe.FindString(cmd); tmr != "" {
			key := target.ServerID + "/" + tmr
			if !f.installed[key] {
				return remote.CommandResult{Stdout: "Id=" + tmr + "\nFragmentPath=\nLoadState=not-found\nActiveState=inactive\nSubState=dead\n"}, nil
			}
			active := f.timerState[key]
			if active == "" {
				active = "inactive"
			}
			sub := "waiting"
			if active == "inactive" {
				sub = "dead"
			} else if active == "failed" {
				sub = "failed"
			}
			return remote.CommandResult{
				Stdout: fmt.Sprintf("Id=%s\nFragmentPath=/etc/systemd/system/%s\nLoadState=loaded\nActiveState=%s\nSubState=%s\n", tmr, tmr, active, sub),
			}, nil
		}
		if svc := m4ServiceUnitRe.FindString(cmd); svc != "" {
			key := target.ServerID + "/" + svc
			if !f.installed[key] {
				return remote.CommandResult{Stdout: "Id=" + svc + "\nFragmentPath=\nLoadState=not-found\nActiveState=inactive\nSubState=dead\n"}, nil
			}
			active := f.serviceState[key]
			if active == "" {
				active = "inactive"
			}
			sub := "running"
			if active == "inactive" {
				sub = "dead"
			} else if active == "failed" {
				sub = "failed"
			}
			return remote.CommandResult{
				Stdout: fmt.Sprintf("Id=%s\nFragmentPath=/etc/systemd/system/%s\nLoadState=loaded\nActiveState=%s\nSubState=%s\n", svc, svc, active, sub),
			}, nil
		}
	}

	// 11. journalctl
	if strings.Contains(cmd, "journalctl") {
		svc := m4ServiceUnitRe.FindString(cmd)
		return remote.CommandResult{Stdout: f.journalLogs[svc]}, nil
	}

	return remote.CommandResult{}, nil
}

func extractComposeProjectFromPath(cmd string) string {
	re := regexp.MustCompile(`/workloads/([a-z0-9-]+)`)
	if m := re.FindStringSubmatch(cmd); len(m) == 2 {
		return "stackpier-" + m[1]
	}
	return ""
}

func (f *m4FakeRemote) commandsFor(serverID string) []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []string
	for _, c := range f.commands {
		if serverID == "" || c.ServerID == serverID {
			out = append(out, c.Cmd)
		}
	}
	return out
}

func (f *m4FakeRemote) clearCommands() {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.commands = nil
}

func (f *m4FakeRemote) clearUploads() {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.uploads = map[string]string{}
}

func (f *m4FakeRemote) uploadPathsFor(serverID string) []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	prefix := serverID + ":"
	var out []string
	for k := range f.uploads {
		if serverID == "" || strings.HasPrefix(k, prefix) {
			out = append(out, k)
		}
	}
	return out
}

func (f *m4FakeRemote) uploadedFileBySuffix(serverID, suffix string) (string, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	prefix := serverID + ":"
	for k, v := range f.uploads {
		if strings.HasPrefix(k, prefix) && strings.HasSuffix(k, suffix) {
			return v, true
		}
	}
	return "", false
}

type m4TestHarness struct {
	db      *sql.DB
	dataDir string
	servers *server.Repository
	svc     *workload.Service
	tasks   *task.Service
	ops     *workload.Operations
	remote  *m4FakeRemote
}

func newM4Harness(t *testing.T, maxConc int) *m4TestHarness {
	t.Helper()
	db := openTestDB(t)
	dataDir := t.TempDir()
	servers := server.NewRepository(db)
	svc := workload.NewService(db, nil, absentDraftDirectory)
	tasks := task.NewService(db, nil, task.WithMaxConcurrency(maxConc))
	svc.SetActiveTaskCheck(tasks.ActiveTaskIDTx)
	fake := newM4FakeRemote()
	cfg := config.Config{
		DataDir:            dataDir,
		MasterKey:          m4MasterKey,
		ProbeTimeoutSec:    5,
		TaskMaxConcurrency: maxConc,
	}
	ops := workload.NewM5FixtureOperations(
		svc,
		tasks,
		servers,
		driver.NewSystemdDriver(fake, nil),
		driver.NewDockerComposeDriver(fake, nil),
		cfg,
	)
	if err := ops.InitializeHistory(context.Background()); err != nil {
		t.Fatalf("InitializeHistory failed: %v", err)
	}
	tasks.SetRunner(task.RunnerFunc(ops.RunM5Fixture))
	if err := tasks.Start(context.Background()); err != nil {
		t.Fatalf("tasks.Start failed: %v", err)
	}
	t.Cleanup(func() {
		_ = tasks.Stop(context.Background())
	})
	return &m4TestHarness{
		db:      db,
		dataDir: dataDir,
		servers: servers,
		svc:     svc,
		tasks:   tasks,
		ops:     ops,
		remote:  fake,
	}
}

func seedM4Server(t *testing.T, db *sql.DB, id, status string) {
	t.Helper()
	now := clock.FormatRFC3339(clock.Now())
	if _, err := db.ExecContext(context.Background(), `
		INSERT INTO servers (
			id, name, host, port, username, auth_type, ssh_secret, ssh_passphrase,
			use_sudo, managed_root, status, created_at, updated_at
		) VALUES (?, ?, '127.0.0.1', 22, 'root', 'password', ?, '', 0, '/opt/stackpier', ?, ?, ?)
	`, id, "srv-"+id, m4SSHSecret, status, now, now); err != nil {
		t.Fatalf("seed server %s failed: %v", id, err)
	}
}

func waitM4Task(t *testing.T, ts *task.Service, taskID string) task.Task {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		got, err := ts.Get(context.Background(), taskID)
		if err != nil {
			t.Fatalf("tasks.Get(%s) failed: %v", taskID, err)
		}
		if got.Status == task.StatusSucceeded || got.Status == task.StatusFailed {
			return got
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for task %s", taskID)
	return task.Task{}
}

func boolPtr(v bool) *bool { return &v }

func TestRemoveUntouchedSystemdDraftOnlyDeletesLocalRecord(t *testing.T) {
	h := newMappingOpsHarness(t, true)
	ctx := context.Background()
	seedM4Server(t, h.db, "srv-1", server.StatusOnline)
	seedArtifact(t, h.db, "art-1")
	for _, tc := range []struct{ typ, spec string }{
		{workload.TypeBinary, `{"artifact_id":"art-1"}`},
		{workload.TypeSystemdService, `{"exec_start":"/bin/true"}`},
		{workload.TypeSystemdTimer, `{"exec_start":"/bin/true","schedule_type":"on_calendar","schedule":"daily"}`},
	} {
		t.Run(tc.typ, func(t *testing.T) {
			w, err := h.svc.Create(ctx, workload.CreateInput{ServerID: "srv-1", Slug: "draft", Name: "Draft", Type: tc.typ, Spec: json.RawMessage(tc.spec)})
			if err != nil {
				t.Fatal(err)
			}
			h.remote.clearCommands()
			job, err := h.ops.Enqueue(ctx, w.ID, task.ActionRemove, nil)
			if err != nil {
				t.Fatal(err)
			}
			done := waitM4Task(t, h.tasks, job.ID)
			if count := len(h.remote.commandsFor("srv-1")); count != 0 {
				t.Fatalf("untouched draft removal issued %d remote commands", count)
			}
			if done.Status != task.StatusSucceeded || done.WorkloadID != nil {
				t.Fatalf("remove status=%s workload_id=%v error=%s", done.Status, done.WorkloadID, done.ErrorMessage)
			}
		})
	}
}

func TestOperationsM4_ActionValidationMatrix(t *testing.T) {
	t.Parallel()

	db := openTestDB(t)
	dataDir := t.TempDir()
	seedM4Server(t, db, "srv-1", server.StatusOnline)
	seedArtifact(t, db, "art-1")

	servers := server.NewRepository(db)
	svc := workload.NewService(db, nil, absentDraftDirectory)
	tasks := task.NewService(db, nil)
	fake := newM4FakeRemote()
	ops := workload.NewM5FixtureOperations(
		svc,
		tasks,
		servers,
		driver.NewSystemdDriver(fake, nil),
		driver.NewDockerComposeDriver(fake, nil),
		config.Config{DataDir: dataDir, MasterKey: m4MasterKey, ProbeTimeoutSec: 5, TaskMaxConcurrency: 2},
	)
	if err := ops.InitializeHistory(context.Background()); err != nil {
		t.Fatalf("InitializeHistory failed: %v", err)
	}

	ctx := context.Background()
	createAll := func(prefix string, deployedRev int) map[string]workload.Workload {
		t.Helper()
		specs := map[string]json.RawMessage{
			workload.TypeBinary:         json.RawMessage(`{"artifact_id":"art-1"}`),
			workload.TypeSystemdService: json.RawMessage(`{"exec_start":"/bin/true"}`),
			workload.TypeDockerCompose:  json.RawMessage(`{"compose_yaml":"services:\n  web:\n    image: nginx:alpine\n"}`),
			workload.TypeSystemdTimer:   json.RawMessage(`{"exec_start":"/bin/true","schedule_type":"cron","schedule":"*/5 * * * *"}`),
		}
		out := make(map[string]workload.Workload, len(specs))
		for wtype, spec := range specs {
			slug := prefix + "-" + strings.ReplaceAll(wtype, "_", "-")
			w, err := svc.Create(ctx, workload.CreateInput{
				ServerID: "srv-1",
				Slug:     slug,
				Name:     slug,
				Type:     wtype,
				Spec:     spec,
			})
			if err != nil {
				t.Fatalf("Create %s failed: %v", wtype, err)
			}
			if deployedRev > 0 {
				if _, err := db.ExecContext(ctx, `UPDATE workloads SET deployed_revision=? WHERE id=?`, deployedRev, w.ID); err != nil {
					t.Fatalf("set deployed_revision: %v", err)
				}
				w.DeployedRevision = deployedRev
			}
			out[wtype] = w
		}
		return out
	}

	// 1. Draft workloads (deployed_revision == 0): all 4 types reject start/stop/restart/trigger;
	// invalid action names are also rejected.
	drafts := createAll("draft", 0)
	for wtype, w := range drafts {
		for _, act := range []string{"invalid", "", task.ActionStart, task.ActionStop, task.ActionRestart, task.ActionTrigger} {
			_, err := ops.Enqueue(ctx, w.ID, act, nil)
			appErr := assertAppError(t, err, http.StatusBadRequest, apperr.CodeValidationError)
			details, _ := appErr.Details.(map[string]any)
			if details["field"] != "action" {
				t.Fatalf("draft %s action %q field = %#v, want action", wtype, act, details["field"])
			}
		}
	}

	// 2. Deployed workloads (deployed_revision == 1): full action + purge_volumes matrix.
	type matrixCase struct {
		wtype     string
		action    string
		purge     *bool
		wantOK    bool
		wantField string
	}

	cases := []matrixCase{
		// binary
		{workload.TypeBinary, task.ActionDeploy, nil, true, ""},
		{workload.TypeBinary, task.ActionStart, nil, true, ""},
		{workload.TypeBinary, task.ActionStop, nil, true, ""},
		{workload.TypeBinary, task.ActionRestart, nil, true, ""},
		{workload.TypeBinary, task.ActionRemove, nil, true, ""},
		{workload.TypeBinary, task.ActionRemove, boolPtr(false), true, ""},
		{workload.TypeBinary, task.ActionRemove, boolPtr(true), false, "purge_volumes"},
		{workload.TypeBinary, task.ActionStart, boolPtr(false), false, "purge_volumes"},
		{workload.TypeBinary, task.ActionDeploy, boolPtr(true), false, "purge_volumes"},
		{workload.TypeBinary, task.ActionTrigger, nil, false, "action"},

		// systemd_service
		{workload.TypeSystemdService, task.ActionDeploy, nil, true, ""},
		{workload.TypeSystemdService, task.ActionStart, nil, true, ""},
		{workload.TypeSystemdService, task.ActionStop, nil, true, ""},
		{workload.TypeSystemdService, task.ActionRestart, nil, true, ""},
		{workload.TypeSystemdService, task.ActionRemove, nil, true, ""},
		{workload.TypeSystemdService, task.ActionRemove, boolPtr(false), true, ""},
		{workload.TypeSystemdService, task.ActionRemove, boolPtr(true), false, "purge_volumes"},
		{workload.TypeSystemdService, task.ActionRestart, boolPtr(false), false, "purge_volumes"},
		{workload.TypeSystemdService, task.ActionTrigger, nil, false, "action"},

		// docker_compose
		{workload.TypeDockerCompose, task.ActionDeploy, nil, true, ""},
		{workload.TypeDockerCompose, task.ActionStart, nil, true, ""},
		{workload.TypeDockerCompose, task.ActionStop, nil, true, ""},
		{workload.TypeDockerCompose, task.ActionRestart, nil, true, ""},
		{workload.TypeDockerCompose, task.ActionRemove, nil, true, ""},
		{workload.TypeDockerCompose, task.ActionRemove, boolPtr(false), true, ""},
		{workload.TypeDockerCompose, task.ActionRemove, boolPtr(true), false, "purge_volumes"},
		{workload.TypeDockerCompose, task.ActionDeploy, boolPtr(false), false, "purge_volumes"},
		{workload.TypeDockerCompose, task.ActionStop, boolPtr(true), false, "purge_volumes"},
		{workload.TypeDockerCompose, task.ActionTrigger, nil, false, "action"},

		// systemd_timer
		{workload.TypeSystemdTimer, task.ActionDeploy, nil, true, ""},
		{workload.TypeSystemdTimer, task.ActionStart, nil, true, ""},
		{workload.TypeSystemdTimer, task.ActionStop, nil, true, ""},
		{workload.TypeSystemdTimer, task.ActionTrigger, nil, true, ""},
		{workload.TypeSystemdTimer, task.ActionRemove, nil, true, ""},
		{workload.TypeSystemdTimer, task.ActionRemove, boolPtr(false), true, ""},
		{workload.TypeSystemdTimer, task.ActionRemove, boolPtr(true), false, "purge_volumes"},
		{workload.TypeSystemdTimer, task.ActionTrigger, boolPtr(false), false, "purge_volumes"},
		{workload.TypeSystemdTimer, task.ActionRestart, nil, false, "action"},
	}

	deployed := createAll("dep", 1)
	for _, tc := range cases {
		w := deployed[tc.wtype]
		// Clear any previously enqueued pending task so each case tests validation independently.
		if _, err := db.ExecContext(ctx, `DELETE FROM task_executions; DELETE FROM tasks WHERE workload_id=?`, w.ID); err != nil {
			t.Fatalf("cleanup tasks: %v", err)
		}
		got, err := ops.Enqueue(ctx, w.ID, tc.action, tc.purge)
		if tc.wantOK {
			if err != nil {
				t.Fatalf("type=%s action=%s purge=%v failed: %v", tc.wtype, tc.action, tc.purge, err)
			}
			if got.Action != tc.action {
				t.Fatalf("task.Action = %q, want %q", got.Action, tc.action)
			}
			continue
		}
		appErr := assertAppError(t, err, http.StatusBadRequest, apperr.CodeValidationError)
		details, _ := appErr.Details.(map[string]any)
		if details["field"] != tc.wantField {
			t.Fatalf("type=%s action=%s purge=%v field = %#v, want %q", tc.wtype, tc.action, tc.purge, details["field"], tc.wantField)
		}
	}
}

func TestOperationsM4_NilDriverGuards(t *testing.T) {
	t.Parallel()

	ctx := context.Background()

	t.Run("nil compose driver returns 500 INTERNAL_ERROR without panic", func(t *testing.T) {
		db := openTestDB(t)
		dataDir := t.TempDir()
		seedM4Server(t, db, "srv-1", server.StatusOnline)
		servers := server.NewRepository(db)
		svc := workload.NewService(db, nil, absentDraftDirectory)
		tasks := task.NewService(db, nil, task.WithMaxConcurrency(1))
		fake := newM4FakeRemote()

		ops := workload.NewM5FixtureOperations(
			svc, tasks, servers,
			driver.NewSystemdDriver(fake, nil),
			nil, // nil DockerComposeDriver
			config.Config{DataDir: dataDir, MasterKey: m4MasterKey, ProbeTimeoutSec: 5, TaskMaxConcurrency: 1},
		)
		if err := ops.InitializeHistory(ctx); err != nil {
			t.Fatalf("InitializeHistory: %v", err)
		}
		tasks.SetRunner(task.RunnerFunc(ops.RunM5Fixture))
		if err := tasks.Start(ctx); err != nil {
			t.Fatalf("tasks.Start: %v", err)
		}
		t.Cleanup(func() { _ = tasks.Stop(context.Background()) })

		w, err := svc.Create(ctx, workload.CreateInput{
			ServerID: "srv-1",
			Slug:     "nil-compose",
			Name:     "Nil Compose",
			Type:     workload.TypeDockerCompose,
			Spec:     json.RawMessage(`{"compose_yaml":"services:\n  web:\n    image: nginx:alpine\n"}`),
		})
		if err != nil {
			t.Fatalf("Create compose: %v", err)
		}
		if _, err := db.ExecContext(ctx, `UPDATE workloads SET deployed_revision=1, remote_touched=1, compose_endpoint='unix:///run/engine.sock', compose_engine_id='fixture' WHERE id=?`, w.ID); err != nil {
			t.Fatalf("update deployed_revision: %v", err)
		}

		_, err = ops.Sync(ctx, w.ID)
		assertAppError(t, err, http.StatusInternalServerError, apperr.CodeInternalError)

		_, err = ops.Logs(ctx, w.ID, 50)
		assertAppError(t, err, http.StatusInternalServerError, apperr.CodeInternalError)

		for _, action := range []string{task.ActionDeploy, task.ActionStart, task.ActionStop, task.ActionRestart, task.ActionRemove} {
			enq, err := ops.Enqueue(ctx, w.ID, action, nil)
			if err != nil {
				t.Fatalf("Enqueue %s: %v", action, err)
			}
			done := waitM4Task(t, tasks, enq.ID)
			if done.Status != task.StatusFailed || done.ErrorCode != apperr.CodeInternalError {
				t.Fatalf("action %s = (%s, %s, %q), want (failed, INTERNAL_ERROR)", action, done.Status, done.ErrorCode, done.ErrorMessage)
			}
		}
	})

	t.Run("nil systemd driver returns 500 INTERNAL_ERROR without panic", func(t *testing.T) {
		db := openTestDB(t)
		dataDir := t.TempDir()
		seedM4Server(t, db, "srv-1", server.StatusOnline)
		seedArtifact(t, db, "art-nil")
		servers := server.NewRepository(db)
		svc := workload.NewService(db, nil, absentDraftDirectory)
		tasks := task.NewService(db, nil, task.WithMaxConcurrency(1))
		fake := newM4FakeRemote()

		ops := workload.NewM5FixtureOperations(
			svc, tasks, servers,
			nil, // nil SystemdDriver
			driver.NewDockerComposeDriver(fake, nil),
			config.Config{DataDir: dataDir, MasterKey: m4MasterKey, ProbeTimeoutSec: 5, TaskMaxConcurrency: 1},
		)
		if err := ops.InitializeHistory(ctx); err != nil {
			t.Fatalf("InitializeHistory: %v", err)
		}
		tasks.SetRunner(task.RunnerFunc(ops.RunM5Fixture))
		if err := tasks.Start(ctx); err != nil {
			t.Fatalf("tasks.Start: %v", err)
		}
		t.Cleanup(func() { _ = tasks.Stop(context.Background()) })

		binW, err := svc.Create(ctx, workload.CreateInput{
			ServerID: "srv-1",
			Slug:     "nil-bin",
			Name:     "Nil Binary",
			Type:     workload.TypeBinary,
			Spec:     json.RawMessage(`{"artifact_id":"art-nil"}`),
		})
		if err != nil {
			t.Fatalf("Create binary: %v", err)
		}
		svcW, err := svc.Create(ctx, workload.CreateInput{
			ServerID: "srv-1",
			Slug:     "nil-svc",
			Name:     "Nil Service",
			Type:     workload.TypeSystemdService,
			Spec:     json.RawMessage(`{"exec_start":"/bin/true"}`),
		})
		if err != nil {
			t.Fatalf("Create service: %v", err)
		}
		timerW, err := svc.Create(ctx, workload.CreateInput{
			ServerID: "srv-1",
			Slug:     "nil-timer",
			Name:     "Nil Timer",
			Type:     workload.TypeSystemdTimer,
			Spec:     json.RawMessage(`{"exec_start":"/bin/true","schedule_type":"on_calendar","schedule":"daily"}`),
		})
		if err != nil {
			t.Fatalf("Create timer: %v", err)
		}
		for _, id := range []string{binW.ID, svcW.ID, timerW.ID} {
			if _, err := db.ExecContext(ctx, `UPDATE workloads SET deployed_revision=1 WHERE id=?`, id); err != nil {
				t.Fatalf("update deployed_revision: %v", err)
			}
			_, err = ops.Sync(ctx, id)
			assertAppError(t, err, http.StatusInternalServerError, apperr.CodeInternalError)
			_, err = ops.Logs(ctx, id, 50)
			assertAppError(t, err, http.StatusInternalServerError, apperr.CodeInternalError)
		}

		for _, tc := range []struct {
			id      string
			actions []string
		}{
			{binW.ID, []string{task.ActionDeploy, task.ActionStart, task.ActionStop, task.ActionRestart, task.ActionRemove}},
			{svcW.ID, []string{task.ActionDeploy, task.ActionStart, task.ActionStop, task.ActionRestart, task.ActionRemove}},
			{timerW.ID, []string{task.ActionDeploy, task.ActionStart, task.ActionStop, task.ActionTrigger, task.ActionRemove}},
		} {
			for _, action := range tc.actions {
				enq, err := ops.Enqueue(ctx, tc.id, action, nil)
				if err != nil {
					t.Fatalf("Enqueue %s/%s: %v", tc.id, action, err)
				}
				done := waitM4Task(t, tasks, enq.ID)
				if done.Status != task.StatusFailed || done.ErrorCode != apperr.CodeInternalError {
					t.Fatalf("action %s/%s = (%s, %s, %q), want (failed, INTERNAL_ERROR)", tc.id, action, done.Status, done.ErrorCode, done.ErrorMessage)
				}
			}
		}
	})
}

func TestOperationsM4_DockerComposeLifecycleAndFailureSync(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	h := newM4Harness(t, 2)
	seedM4Server(t, h.db, "srv-1", server.StatusOnline)

	const (
		composeSecretOld = "compose-db-secret-v1"
		composeSecretNew = "compose-db-secret-v2"
	)

	w, err := h.svc.Create(ctx, workload.CreateInput{
		ServerID: "srv-1",
		Slug:     "webapp",
		Name:     "Web App",
		Type:     workload.TypeDockerCompose,
		Spec:     json.RawMessage(`{"compose_yaml":"services:\n  web:\n    image: nginx:alpine\n","pull_before_up":true}`),
		Env:      map[string]string{"DB_PASS": composeSecretOld},
	})
	if err != nil {
		t.Fatalf("Create docker_compose: %v", err)
	}

	// 1. Deploy
	enq, err := h.ops.Enqueue(ctx, w.ID, task.ActionDeploy, nil)
	if err != nil {
		t.Fatalf("Enqueue deploy: %v", err)
	}
	res := waitM4Task(t, h.tasks, enq.ID)
	if res.Status != task.StatusSucceeded {
		t.Fatalf("deploy failed: code=%s msg=%s out=%s", res.ErrorCode, res.ErrorMessage, res.Output)
	}
	gotW, err := h.svc.Get(ctx, w.ID)
	if err != nil {
		t.Fatalf("Get after deploy: %v", err)
	}
	if gotW.DeployedRevision != 1 || gotW.ObservedState != workload.ObservedStateRunning || gotW.LastSyncedAt == nil {
		t.Fatalf("after deploy = {rev:%d state:%q synced:%v}, want {1 running non-nil}", gotW.DeployedRevision, gotW.ObservedState, gotW.LastSyncedAt)
	}
	if yamlContent, ok := h.remote.uploadedFileBySuffix("srv-1", "/compose.yaml"); !ok || !strings.Contains(yamlContent, "nginx:alpine") {
		t.Fatalf("compose.yaml upload missing or wrong: ok=%v content=%q", ok, yamlContent)
	}
	if envContent, ok := h.remote.uploadedFileBySuffix("srv-1", "/env"); !ok || !strings.Contains(envContent, composeSecretOld) {
		t.Fatalf(".env upload missing or wrong: ok=%v", ok)
	}
	var sawPull, sawUp bool
	for _, c := range h.remote.commandsFor("srv-1") {
		if strings.Contains(c, "-p 'stackpier-webapp'") && strings.Contains(c, " pull") {
			sawPull = true
		}
		if strings.Contains(c, "-p 'stackpier-webapp'") && strings.Contains(c, " up -d --remove-orphans --no-build") {
			sawUp = true
		}
	}
	if !sawPull || !sawUp {
		t.Fatalf("expected pull=%v and up=%v commands, got: %v", sawPull, sawUp, h.remote.commandsFor("srv-1"))
	}

	// 2. Patch env to verify historical secret redaction on Logs (SEC-01)
	newEnv := map[string]string{"DB_PASS": composeSecretNew}
	if _, err := h.svc.Patch(ctx, w.ID, workload.PatchInput{Env: &newEnv}); err != nil {
		t.Fatalf("Patch env: %v", err)
	}

	// 3. Stop / Start / Restart
	for _, tc := range []struct {
		action    string
		wantState string
	}{
		{task.ActionStop, workload.ObservedStateStopped},
		{task.ActionStart, workload.ObservedStateRunning},
		{task.ActionRestart, workload.ObservedStateRunning},
	} {
		t1, err := h.ops.Enqueue(ctx, w.ID, tc.action, nil)
		if err != nil {
			t.Fatalf("Enqueue %s: %v", tc.action, err)
		}
		done := waitM4Task(t, h.tasks, t1.ID)
		if done.Status != task.StatusSucceeded {
			t.Fatalf("%s failed: %s %s", tc.action, done.ErrorCode, done.ErrorMessage)
		}
		cur, err := h.svc.Get(ctx, w.ID)
		if err != nil {
			t.Fatalf("Get after %s: %v", tc.action, err)
		}
		if cur.ObservedState != tc.wantState {
			t.Fatalf("after %s observed_state = %q, want %q", tc.action, cur.ObservedState, tc.wantState)
		}
	}

	// 4. Logs + SEC-01 redaction (current env, historical env, ssh_secret, master_key)
	h.remote.mu.Lock()
	h.remote.composeLogs["stackpier-webapp"] = fmt.Sprintf(
		"web | ok old=%s new=%s ssh=%s key=%s\n",
		composeSecretOld, composeSecretNew, m4SSHSecret, m4MasterKey,
	)
	h.remote.mu.Unlock()

	logs, err := h.ops.Logs(ctx, w.ID, 80)
	if err != nil {
		t.Fatalf("Logs failed: %v", err)
	}
	if !strings.Contains(logs, "web | ok") {
		t.Fatalf("Logs missing expected line: %q", logs)
	}
	for _, secret := range []string{composeSecretOld, composeSecretNew, m4SSHSecret, m4MasterKey} {
		if strings.Contains(logs, secret) {
			t.Fatalf("Logs leaked secret %q: %q", secret, logs)
		}
	}

	// Logs transport error must also redact secrets (SEC-01).
	h.remote.mu.Lock()
	h.remote.transportErrSubstr = " logs --tail "
	h.remote.transportErrMsg = fmt.Sprintf("auth failed old=%s new=%s ssh=%s key=%s", composeSecretOld, composeSecretNew, m4SSHSecret, m4MasterKey)
	h.remote.mu.Unlock()
	_, logErr := h.ops.Logs(ctx, w.ID, 50)
	h.remote.mu.Lock()
	h.remote.transportErrSubstr = ""
	h.remote.transportErrMsg = ""
	h.remote.mu.Unlock()
	if logErr == nil {
		t.Fatal("expected transport error from Logs")
	}
	for _, secret := range []string{composeSecretOld, composeSecretNew, m4SSHSecret, m4MasterKey} {
		if strings.Contains(logErr.Error(), secret) {
			t.Fatalf("Logs error leaked secret %q: %v", secret, logErr)
		}
	}

	// 5. Explicit Sync
	h.remote.mu.Lock()
	h.remote.composeState["stackpier-webapp"] = workload.ObservedStateStopped
	h.remote.mu.Unlock()
	synced, err := h.ops.Sync(ctx, w.ID)
	if err != nil {
		t.Fatalf("Sync failed: %v", err)
	}
	if synced.ObservedState != workload.ObservedStateStopped {
		t.Fatalf("Sync observed_state = %q, want stopped", synced.ObservedState)
	}

	// 6. Task failure MUST refresh via DockerComposeDriver.SyncStatus, NOT SystemdDriver.SyncStatus
	h.remote.clearCommands()
	h.remote.mu.Lock()
	h.remote.failCmdSubstr = " restart"
	h.remote.failCmdErrText = "container crashed with secret " + composeSecretNew
	h.remote.composeState["stackpier-webapp"] = workload.ObservedStateFailed
	h.remote.mu.Unlock()

	failTask, err := h.ops.Enqueue(ctx, w.ID, task.ActionRestart, nil)
	if err != nil {
		t.Fatalf("Enqueue failing restart: %v", err)
	}
	doneFail := waitM4Task(t, h.tasks, failTask.ID)
	if doneFail.Status != task.StatusFailed {
		t.Fatalf("expected failed restart task, got %s", doneFail.Status)
	}
	if strings.Contains(doneFail.ErrorMessage, composeSecretNew) || strings.Contains(doneFail.Output, composeSecretNew) {
		t.Fatalf("failed task leaked secret: msg=%q out=%q", doneFail.ErrorMessage, doneFail.Output)
	}

	afterFail, err := h.svc.Get(ctx, w.ID)
	if err != nil {
		t.Fatalf("Get after failed restart: %v", err)
	}
	if afterFail.ObservedState != workload.ObservedStateFailed {
		t.Fatalf("after failed restart observed_state = %q, want failed", afterFail.ObservedState)
	}

	var sawComposePS, sawSystemctlShow bool
	for _, c := range h.remote.commandsFor("srv-1") {
		if strings.Contains(c, "ps -a --format json") {
			sawComposePS = true
		}
		if strings.Contains(c, "systemctl show") {
			sawSystemctlShow = true
		}
	}
	if !sawComposePS || sawSystemctlShow {
		t.Fatalf("failure refresh wrong driver: composePS=%v systemctlShow=%v cmds=%v", sawComposePS, sawSystemctlShow, h.remote.commandsFor("srv-1"))
	}

	// Reset failure injection.
	h.remote.mu.Lock()
	h.remote.failCmdSubstr = ""
	h.remote.failCmdErrText = ""
	h.remote.mu.Unlock()

	// 7. Remove with default purge (nil -> purge_volumes: false in payload_json, no -v)
	h.remote.clearCommands()
	rmDefaultTask, err := h.ops.Enqueue(ctx, w.ID, task.ActionRemove, nil)
	if err != nil {
		t.Fatalf("Enqueue default remove: %v", err)
	}
	assertSnapshot := func(snapshot task.Task, w workload.Workload, purge bool) {
		t.Helper()
		var payload map[string]any
		if err := json.Unmarshal(snapshot.Payload, &payload); err != nil {
			t.Fatalf("unmarshal remove payload: %v", err)
		}
		if payload["workload_slug"] != w.Slug || payload["workload_name"] != w.Name || payload["purge_volumes"] != purge {
			t.Fatalf("wrong remove snapshot for %s (purge=%t): %s", w.Slug, purge, snapshot.Payload)
		}
	}
	assertSnapshot(rmDefaultTask, w, false)
	rmDefaultDone := waitM4Task(t, h.tasks, rmDefaultTask.ID)
	if rmDefaultDone.Status != task.StatusSucceeded {
		t.Fatalf("default remove failed: %s %s", rmDefaultDone.ErrorCode, rmDefaultDone.ErrorMessage)
	}
	if rmDefaultDone.WorkloadID != nil {
		t.Fatalf("after remove task.WorkloadID = %v, want nil", rmDefaultDone.WorkloadID)
	}
	assertSnapshot(rmDefaultDone, w, false)
	assertRemove := func(slug string, names ...string) {
		t.Helper()
		project := "stackpier-" + slug
		dir := "/opt/stackpier/workloads/" + slug
		var published bool
		h.remote.assertDirectoryInventory(t, "srv-1", slug, true, m4DirectoryRequests(project, names...))
		for _, cmd := range h.remote.commandsFor("srv-1") {
			if strings.Contains(cmd, "--volumes") || strings.Contains(cmd, " volume rm") || strings.Contains(cmd, " volume remove") || strings.Contains(cmd, " prune") {
				t.Fatalf("remove %s attempted volume deletion: %s", slug, cmd)
			}
			switch {
			case strings.Contains(cmd, " config --format json") && strings.Contains(cmd, "-f '"+dir+"/compose.yaml'"):
				published = true
			case strings.Contains(cmd, "docker compose") && strings.Contains(cmd, " down"):
				if !published || !strings.Contains(cmd, "-p '"+project+"'") || !strings.HasSuffix(cmd, " down --remove-orphans") {
					t.Fatalf("remove %s: unexpected down (published model read=%t): %s", slug, published, cmd)
				}
			}
		}
		h.remote.mu.Lock()
		defer h.remote.mu.Unlock()
		if h.remote.composeFiles[project] || h.remote.composeEnvFiles[project] {
			t.Fatalf("remove %s did not clear published workload directory", slug)
		}
	}
	assertRemove(w.Slug)

	// 8. The second project mounts only an external volume. Use the same normalized
	// model for the Compose input (JSON is valid YAML), candidate and published config.
	const externalModel = `{"services":{"web":{"image":"postgres:16","volumes":[{"type":"volume","source":"db","target":"/var/lib/postgresql/data"}]}},"volumes":{"db":{"name":"shared-db","external":true}}}`
	h.remote.mu.Lock()
	h.remote.candidateModel, h.remote.publishedModel = externalModel, externalModel
	h.remote.mu.Unlock()
	w2, err := h.svc.Create(ctx, workload.CreateInput{
		ServerID: "srv-1",
		Slug:     "webapp-purge",
		Name:     "Web App Purge",
		Type:     workload.TypeDockerCompose,
		Spec:     json.RawMessage(fmt.Sprintf(`{"compose_yaml":%q}`, externalModel)),
	})
	if err != nil {
		t.Fatalf("Create second compose: %v", err)
	}
	d2, err := h.ops.Enqueue(ctx, w2.ID, task.ActionDeploy, nil)
	if err != nil {
		t.Fatalf("Enqueue second deploy: %v", err)
	}
	if done := waitM4Task(t, h.tasks, d2.ID); done.Status != task.StatusSucceeded {
		t.Fatalf("second deploy failed: %s %s", done.ErrorCode, done.ErrorMessage)
	}

	// The live inventory at remove time includes the external volume: a project
	// label alone does not turn it into a managed volume or require it to vanish.
	h.remote.mu.Lock()
	h.remote.volumeBindDevices = map[string]string{"shared-db": ""}
	h.remote.volumeProjects = map[string]string{"shared-db": "stackpier-webapp-purge"}
	h.remote.mu.Unlock()
	h.remote.clearCommands()
	_, err = h.ops.Enqueue(ctx, w2.ID, task.ActionRemove, boolPtr(true))
	assertAppError(t, err, http.StatusBadRequest, apperr.CodeValidationError)
	rmKeepTask, err := h.ops.Enqueue(ctx, w2.ID, task.ActionRemove, boolPtr(false))
	if err != nil {
		t.Fatalf("Enqueue volume-preserving remove: %v", err)
	}
	assertSnapshot(rmKeepTask, w2, false)
	done := waitM4Task(t, h.tasks, rmKeepTask.ID)
	if done.Status != task.StatusSucceeded || done.WorkloadID != nil {
		t.Fatalf("external-only remove: status=%s workload_id=%v err=%s %s", done.Status, done.WorkloadID, done.ErrorCode, done.ErrorMessage)
	}
	assertSnapshot(done, w2, false)
	_, err = h.svc.Get(ctx, w2.ID)
	assertAppError(t, err, http.StatusNotFound, apperr.CodeNotFound)
	assertRemove(w2.Slug, "shared-db")
}

func TestOperationsM4_SystemdTimerLifecycleAndTriggerState(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	h := newM4Harness(t, 2)
	seedM4Server(t, h.db, "srv-1", server.StatusOnline)

	const timerSecret = "timer-backup-token-secret"

	// Cron expression with BOTH dom=1 and dow=1 -> produces 2 OnCalendar expressions.
	w, err := h.svc.Create(ctx, workload.CreateInput{
		ServerID: "srv-1",
		Slug:     "nightly-backup",
		Name:     "Nightly Backup",
		Type:     workload.TypeSystemdTimer,
		Spec: json.RawMessage(`{
			"script_content": "#!/bin/sh\necho backup\n",
			"schedule_type": "cron",
			"schedule": "0 2 1 * 1",
			"persistent": true
		}`),
		Env: map[string]string{"BACKUP_TOKEN": timerSecret},
	})
	if err != nil {
		t.Fatalf("Create systemd_timer: %v", err)
	}

	// 1. Deploy -> Cron converted and passed to DeploySystemdTimer
	depTask, err := h.ops.Enqueue(ctx, w.ID, task.ActionDeploy, nil)
	if err != nil {
		t.Fatalf("Enqueue timer deploy: %v", err)
	}
	depDone := waitM4Task(t, h.tasks, depTask.ID)
	if depDone.Status != task.StatusSucceeded {
		t.Fatalf("timer deploy failed: %s %s out=%s", depDone.ErrorCode, depDone.ErrorMessage, depDone.Output)
	}

	gotW, err := h.svc.Get(ctx, w.ID)
	if err != nil {
		t.Fatalf("Get timer after deploy: %v", err)
	}
	if gotW.DeployedRevision != 1 || gotW.ObservedState != workload.ObservedStateEnabled || gotW.LastSyncedAt == nil {
		t.Fatalf("timer after deploy = {rev:%d state:%q synced:%v}, want {1 enabled non-nil}", gotW.DeployedRevision, gotW.ObservedState, gotW.LastSyncedAt)
	}

	timerUnit, ok := h.remote.uploadedFileBySuffix("srv-1", "/unit.timer")
	if !ok {
		t.Fatal("unit.timer was not uploaded")
	}
	for _, wantLine := range []string{
		"OnCalendar=*-*-01 02:00:00",
		"OnCalendar=Mon *-*-* 02:00:00",
		"Persistent=true",
		"Unit=stackpier-nightly-backup.service",
	} {
		if !strings.Contains(timerUnit, wantLine) {
			t.Fatalf("unit.timer missing %q:\n%s", wantLine, timerUnit)
		}
	}
	if _, ok := h.remote.uploadedFileBySuffix("srv-1", "/run.sh"); !ok {
		t.Fatal("run.sh was not uploaded")
	}

	// 2. Stop -> disabled; Start -> enabled
	stopTask, err := h.ops.Enqueue(ctx, w.ID, task.ActionStop, nil)
	if err != nil {
		t.Fatalf("Enqueue timer stop: %v", err)
	}
	if done := waitM4Task(t, h.tasks, stopTask.ID); done.Status != task.StatusSucceeded {
		t.Fatalf("timer stop failed: %s %s", done.ErrorCode, done.ErrorMessage)
	}
	gotW, _ = h.svc.Get(ctx, w.ID)
	if gotW.ObservedState != workload.ObservedStateDisabled {
		t.Fatalf("after stop timer state = %q, want disabled", gotW.ObservedState)
	}

	startTask, err := h.ops.Enqueue(ctx, w.ID, task.ActionStart, nil)
	if err != nil {
		t.Fatalf("Enqueue timer start: %v", err)
	}
	if done := waitM4Task(t, h.tasks, startTask.ID); done.Status != task.StatusSucceeded {
		t.Fatalf("timer start failed: %s %s", done.ErrorCode, done.ErrorMessage)
	}
	gotW, _ = h.svc.Get(ctx, w.ID)
	if gotW.ObservedState != workload.ObservedStateEnabled {
		t.Fatalf("after start timer state = %q, want enabled", gotW.ObservedState)
	}

	// 3. Trigger -> starts .service and preserves observed_state == "enabled" (Review Focus #4)
	h.remote.clearCommands()
	trigTask, err := h.ops.Enqueue(ctx, w.ID, task.ActionTrigger, nil)
	if err != nil {
		t.Fatalf("Enqueue timer trigger: %v", err)
	}
	if done := waitM4Task(t, h.tasks, trigTask.ID); done.Status != task.StatusSucceeded {
		t.Fatalf("timer trigger failed: %s %s", done.ErrorCode, done.ErrorMessage)
	}
	gotW, _ = h.svc.Get(ctx, w.ID)
	if gotW.ObservedState != workload.ObservedStateEnabled {
		t.Fatalf("after trigger timer observed_state = %q, want enabled", gotW.ObservedState)
	}
	var sawStartService bool
	for _, c := range h.remote.commandsFor("srv-1") {
		if strings.Contains(c, "systemctl start -- 'stackpier-nightly-backup.service'") {
			sawStartService = true
		}
	}
	if !sawStartService {
		t.Fatalf("trigger did not run systemctl start on .service: %v", h.remote.commandsFor("srv-1"))
	}

	// 4. Trigger failure refreshes via SyncTimerStatus (.timer) and preserves "enabled"
	h.remote.clearCommands()
	h.remote.mu.Lock()
	h.remote.failCmdSubstr = "systemctl start -- 'stackpier-nightly-backup.service'"
	h.remote.failCmdErrText = "oneshot failed"
	h.remote.mu.Unlock()

	failTrig, err := h.ops.Enqueue(ctx, w.ID, task.ActionTrigger, nil)
	if err != nil {
		t.Fatalf("Enqueue failing trigger: %v", err)
	}
	if done := waitM4Task(t, h.tasks, failTrig.ID); done.Status != task.StatusFailed {
		t.Fatalf("expected failed trigger, got %s", done.Status)
	}
	gotW, _ = h.svc.Get(ctx, w.ID)
	if gotW.ObservedState != workload.ObservedStateEnabled {
		t.Fatalf("after failed trigger observed_state = %q, want enabled (from .timer SyncTimerStatus)", gotW.ObservedState)
	}
	var sawSyncTimerShow bool
	for _, c := range h.remote.commandsFor("srv-1") {
		if strings.Contains(c, "systemctl show") && strings.Contains(c, "stackpier-nightly-backup.timer") && strings.Contains(c, "-p ActiveState") {
			sawSyncTimerShow = true
		}
	}
	if !sawSyncTimerShow {
		t.Fatalf("failed trigger did not refresh via SyncTimerStatus: %v", h.remote.commandsFor("srv-1"))
	}

	h.remote.mu.Lock()
	h.remote.failCmdSubstr = ""
	h.remote.failCmdErrText = ""
	h.remote.mu.Unlock()

	// 5. Logs -> reads journalctl of .service and redacts secrets
	h.remote.clearCommands()
	h.remote.mu.Lock()
	h.remote.journalLogs["stackpier-nightly-backup.service"] = fmt.Sprintf(
		"backup ran token=%s ssh=%s key=%s\n", timerSecret, m4SSHSecret, m4MasterKey,
	)
	h.remote.mu.Unlock()

	logs, err := h.ops.Logs(ctx, w.ID, 100)
	if err != nil {
		t.Fatalf("timer Logs failed: %v", err)
	}
	if !strings.Contains(logs, "backup ran") {
		t.Fatalf("timer logs missing content: %q", logs)
	}
	for _, secret := range []string{timerSecret, m4SSHSecret, m4MasterKey} {
		if strings.Contains(logs, secret) {
			t.Fatalf("timer logs leaked secret %q: %q", secret, logs)
		}
	}
	var sawJournalService bool
	for _, c := range h.remote.commandsFor("srv-1") {
		if strings.Contains(c, "journalctl -u 'stackpier-nightly-backup.service' -n 100") {
			sawJournalService = true
		}
	}
	if !sawJournalService {
		t.Fatalf("timer Logs did not read .service journalctl: %v", h.remote.commandsFor("srv-1"))
	}

	// 6. Sync -> calls SyncTimerStatus (.timer)
	h.remote.clearCommands()
	h.remote.mu.Lock()
	h.remote.timerState["srv-1/stackpier-nightly-backup.timer"] = "inactive"
	h.remote.mu.Unlock()

	synced, err := h.ops.Sync(ctx, w.ID)
	if err != nil {
		t.Fatalf("timer Sync failed: %v", err)
	}
	if synced.ObservedState != workload.ObservedStateDisabled {
		t.Fatalf("timer Sync observed_state = %q, want disabled", synced.ObservedState)
	}

	// 7. Remove -> calls RemoveTimer (disables .timer, stops .service, removes both units)
	h.remote.clearCommands()
	rmTask, err := h.ops.Enqueue(ctx, w.ID, task.ActionRemove, nil)
	if err != nil {
		t.Fatalf("Enqueue timer remove: %v", err)
	}
	if done := waitM4Task(t, h.tasks, rmTask.ID); done.Status != task.StatusSucceeded {
		t.Fatalf("timer remove failed: %s %s", done.ErrorCode, done.ErrorMessage)
	}
	if _, err := h.svc.Get(ctx, w.ID); err == nil {
		t.Fatal("timer workload still exists after remove")
	}
	var sawDisableTimer, sawRmBothUnits bool
	for _, c := range h.remote.commandsFor("srv-1") {
		if strings.Contains(c, "systemctl disable --now -- 'stackpier-nightly-backup.timer'") {
			sawDisableTimer = true
		}
		if strings.Contains(c, "rm -f --") &&
			strings.Contains(c, "stackpier-nightly-backup.timer") &&
			strings.Contains(c, "stackpier-nightly-backup.service") {
			sawRmBothUnits = true
		}
	}
	if !sawDisableTimer || !sawRmBothUnits {
		t.Fatalf("timer remove did not execute RemoveTimer sequence: disable=%v rmBoth=%v cmds=%v", sawDisableTimer, sawRmBothUnits, h.remote.commandsFor("srv-1"))
	}

	assertNoTimerRemoteMutation := func(t *testing.T, cmds []string, uploads []string) {
		t.Helper()
		if len(uploads) != 0 {
			t.Fatalf("expected zero uploaded files on validation failure, got %v", uploads)
		}
		for _, c := range cmds {
			for _, forbidden := range []string{
				"mkdir ",
				"install ",
				"systemctl daemon-reload",
				"systemctl enable",
				"systemctl disable",
				"rm -f",
			} {
				if strings.Contains(c, forbidden) {
					t.Fatalf("remote mutation command %q ran despite calendar validation failure: %q", forbidden, c)
				}
			}
		}
	}

	// Review Focus #5: Draft systemd_timer with invalid OnCalendar must fail with VALIDATION_ERROR
	// before remote mutation, keep remote_touched == 0, upload nothing, and allow sync Delete.
	t.Run("draft_invalid_on_calendar_keeps_remote_touched_zero", func(t *testing.T) {
		t.Parallel()

		subCtx := context.Background()
		sh := newM4Harness(t, 2)
		seedM4Server(t, sh.db, "srv-1", server.StatusOnline)

		draft, err := sh.svc.Create(subCtx, workload.CreateInput{
			ServerID: "srv-1",
			Slug:     "invalid-cal-draft",
			Name:     "Invalid Calendar Draft",
			Type:     workload.TypeSystemdTimer,
			Spec: json.RawMessage(`{
				"exec_start": "/bin/true",
				"schedule_type": "on_calendar",
				"schedule": "invalid-calendar"
			}`),
		})
		if err != nil {
			t.Fatalf("Create draft timer: %v", err)
		}

		sh.remote.clearCommands()
		sh.remote.clearUploads()

		depTask, err := sh.ops.Enqueue(subCtx, draft.ID, task.ActionDeploy, nil)
		if err != nil {
			t.Fatalf("Enqueue draft timer deploy: %v", err)
		}
		depDone := waitM4Task(t, sh.tasks, depTask.ID)
		if depDone.Status != task.StatusFailed {
			t.Fatalf("draft invalid calendar deploy status = %q, want failed", depDone.Status)
		}
		if depDone.ErrorCode != apperr.CodeValidationError {
			t.Fatalf("draft invalid calendar error_code = %q, want %s (msg=%q)", depDone.ErrorCode, apperr.CodeValidationError, depDone.ErrorMessage)
		}
		if !strings.Contains(depDone.ErrorMessage, "invalid-calendar") {
			t.Fatalf("draft invalid calendar error_message = %q, want mention of invalid-calendar", depDone.ErrorMessage)
		}

		cmds := sh.remote.commandsFor("srv-1")
		var sawCalendarCheck bool
		for _, c := range cmds {
			if strings.Contains(c, "systemd-analyze calendar") && strings.Contains(c, "invalid-calendar") {
				sawCalendarCheck = true
			}
		}
		if !sawCalendarCheck {
			t.Fatalf("expected systemd-analyze calendar check on srv-1, cmds=%v", cmds)
		}
		assertNoTimerRemoteMutation(t, cmds, sh.remote.uploadPathsFor("srv-1"))

		var deployedRev int
		var remoteTouched int
		var observedState string
		if err := sh.db.QueryRowContext(
			subCtx,
			`SELECT deployed_revision, remote_touched, observed_state FROM workloads WHERE id=?`,
			draft.ID,
		).Scan(&deployedRev, &remoteTouched, &observedState); err != nil {
			t.Fatalf("query draft timer row: %v", err)
		}
		if deployedRev != 0 || remoteTouched != 0 || observedState != workload.ObservedStateUnknown {
			t.Fatalf("draft timer row = {deployed_revision:%d remote_touched:%d observed_state:%q}, want {0 0 unknown}", deployedRev, remoteTouched, observedState)
		}

		// remote_touched == 0 && deployed_revision == 0 -> synchronous Delete(forceLocal=false) MUST succeed.
		if err := sh.svc.Delete(subCtx, draft.ID, false); err != nil {
			t.Fatalf("Delete(forceLocal=false) failed after invalid calendar deploy: %v", err)
		}
		if _, err := sh.svc.Get(subCtx, draft.ID); err == nil {
			t.Fatal("draft timer still exists after synchronous Delete")
		}
	})

	// Deployed systemd_timer patched to invalid OnCalendar must fail with VALIDATION_ERROR
	// (reason == invalid_on_calendar), avoid mutating remote, and refresh observed_state via SyncTimerStatus.
	t.Run("deployed_invalid_on_calendar_refreshes_observed_state", func(t *testing.T) {
		t.Parallel()

		subCtx := context.Background()
		sh := newM4Harness(t, 2)
		seedM4Server(t, sh.db, "srv-1", server.StatusOnline)

		deployed, err := sh.svc.Create(subCtx, workload.CreateInput{
			ServerID: "srv-1",
			Slug:     "invalid-cal-deployed",
			Name:     "Invalid Calendar Deployed",
			Type:     workload.TypeSystemdTimer,
			Spec: json.RawMessage(`{
				"exec_start": "/bin/true",
				"schedule_type": "on_calendar",
				"schedule": "hourly"
			}`),
		})
		if err != nil {
			t.Fatalf("Create timer: %v", err)
		}

		firstDeploy, err := sh.ops.Enqueue(subCtx, deployed.ID, task.ActionDeploy, nil)
		if err != nil {
			t.Fatalf("Enqueue initial deploy: %v", err)
		}
		if done := waitM4Task(t, sh.tasks, firstDeploy.ID); done.Status != task.StatusSucceeded {
			t.Fatalf("initial deploy failed: %s %s", done.ErrorCode, done.ErrorMessage)
		}
		got, err := sh.svc.Get(subCtx, deployed.ID)
		if err != nil {
			t.Fatalf("Get after initial deploy: %v", err)
		}
		if got.DeployedRevision != 1 || got.ObservedState != workload.ObservedStateEnabled {
			t.Fatalf("initial deployed timer = {rev:%d state:%q}, want {1 enabled}", got.DeployedRevision, got.ObservedState)
		}

		badSpec := json.RawMessage(`{
			"exec_start": "/bin/true",
			"schedule_type": "on_calendar",
			"schedule": "invalid-calendar"
		}`)
		patched, err := sh.svc.Patch(subCtx, deployed.ID, workload.PatchInput{Spec: &badSpec})
		if err != nil {
			t.Fatalf("Patch timer to invalid-calendar: %v", err)
		}
		if patched.ConfigRevision != 2 || patched.DeployedRevision != 1 {
			t.Fatalf("patched timer revisions = {cfg:%d dep:%d}, want {2 1}", patched.ConfigRevision, patched.DeployedRevision)
		}

		// Case A: timer is currently enabled -> failed redeploy with invalid_on_calendar recovers to enabled via SyncTimerStatus.
		sh.remote.clearCommands()
		sh.remote.clearUploads()

		redeploy, err := sh.ops.Enqueue(subCtx, deployed.ID, task.ActionDeploy, nil)
		if err != nil {
			t.Fatalf("Enqueue redeploy with invalid calendar: %v", err)
		}
		redeployDone := waitM4Task(t, sh.tasks, redeploy.ID)
		if redeployDone.Status != task.StatusFailed {
			t.Fatalf("redeploy invalid calendar status = %q, want failed", redeployDone.Status)
		}
		if redeployDone.ErrorCode != apperr.CodeValidationError {
			t.Fatalf("redeploy invalid calendar error_code = %q, want %s (msg=%q)", redeployDone.ErrorCode, apperr.CodeValidationError, redeployDone.ErrorMessage)
		}

		cmds := sh.remote.commandsFor("srv-1")
		assertNoTimerRemoteMutation(t, cmds, sh.remote.uploadPathsFor("srv-1"))

		var sawCalendarCheck, sawSyncTimerShow bool
		for _, c := range cmds {
			if strings.Contains(c, "systemd-analyze calendar") && strings.Contains(c, "invalid-calendar") {
				sawCalendarCheck = true
			}
			if strings.Contains(c, "systemctl show") && strings.Contains(c, "stackpier-invalid-cal-deployed.timer") && strings.Contains(c, "-p ActiveState") {
				sawSyncTimerShow = true
			}
		}
		if !sawCalendarCheck || !sawSyncTimerShow {
			t.Fatalf("expected calendar check + SyncTimerStatus refresh, calendar=%v syncTimer=%v cmds=%v", sawCalendarCheck, sawSyncTimerShow, cmds)
		}

		afterEnabled, err := sh.svc.Get(subCtx, deployed.ID)
		if err != nil {
			t.Fatalf("Get after failed redeploy (enabled): %v", err)
		}
		if afterEnabled.DeployedRevision != 1 || afterEnabled.ConfigRevision != 2 {
			t.Fatalf("revisions after failed redeploy = {dep:%d cfg:%d}, want {1 2}", afterEnabled.DeployedRevision, afterEnabled.ConfigRevision)
		}
		if afterEnabled.ObservedState != workload.ObservedStateEnabled {
			t.Fatalf("observed_state after failed redeploy = %q, want enabled (recovered via SyncTimerStatus)", afterEnabled.ObservedState)
		}
		if afterEnabled.LastSyncedAt == nil {
			t.Fatal("last_synced_at should be non-nil after failed redeploy refresh")
		}

		// Case B: timer is stopped (disabled) -> failed redeploy with invalid_on_calendar recovers to disabled.
		stopTask, err := sh.ops.Enqueue(subCtx, deployed.ID, task.ActionStop, nil)
		if err != nil {
			t.Fatalf("Enqueue stop: %v", err)
		}
		if done := waitM4Task(t, sh.tasks, stopTask.ID); done.Status != task.StatusSucceeded {
			t.Fatalf("stop timer failed: %s %s", done.ErrorCode, done.ErrorMessage)
		}

		sh.remote.clearCommands()
		sh.remote.clearUploads()
		redeployDisabled, err := sh.ops.Enqueue(subCtx, deployed.ID, task.ActionDeploy, nil)
		if err != nil {
			t.Fatalf("Enqueue redeploy while disabled: %v", err)
		}
		redeployDisabledDone := waitM4Task(t, sh.tasks, redeployDisabled.ID)
		if redeployDisabledDone.Status != task.StatusFailed || redeployDisabledDone.ErrorCode != apperr.CodeValidationError {
			t.Fatalf("redeploy while disabled = {%s %s}, want failed/VALIDATION_ERROR", redeployDisabledDone.Status, redeployDisabledDone.ErrorCode)
		}
		assertNoTimerRemoteMutation(t, sh.remote.commandsFor("srv-1"), sh.remote.uploadPathsFor("srv-1"))
		afterDisabled, err := sh.svc.Get(subCtx, deployed.ID)
		if err != nil {
			t.Fatalf("Get after failed redeploy (disabled): %v", err)
		}
		if afterDisabled.ObservedState != workload.ObservedStateDisabled {
			t.Fatalf("observed_state after failed redeploy while disabled = %q, want disabled", afterDisabled.ObservedState)
		}

		// Case C: local VALIDATION_ERROR (e.g. forbidden managed_root='/', NOT invalid_on_calendar)
		// must still skip SyncTimerStatus and send ZERO SSH commands.
		if _, err := sh.db.ExecContext(subCtx, `UPDATE servers SET managed_root='/' WHERE id='srv-1'`); err != nil {
			t.Fatalf("corrupt server managed_root: %v", err)
		}
		sh.remote.clearCommands()
		sh.remote.clearUploads()
		localFailTask, err := sh.ops.Enqueue(subCtx, deployed.ID, task.ActionDeploy, nil)
		if err != nil {
			t.Fatalf("Enqueue deploy with invalid managed_root: %v", err)
		}
		localFailDone := waitM4Task(t, sh.tasks, localFailTask.ID)
		if localFailDone.Status != task.StatusFailed || localFailDone.ErrorCode != apperr.CodeValidationError {
			t.Fatalf("local validation deploy = {%s %s}, want failed/VALIDATION_ERROR", localFailDone.Status, localFailDone.ErrorCode)
		}
		if cmds := sh.remote.commandsFor("srv-1"); len(cmds) != 0 {
			t.Fatalf("local VALIDATION_ERROR must not invoke remote SSH, got cmds=%v", cmds)
		}
		if uploads := sh.remote.uploadPathsFor("srv-1"); len(uploads) != 0 {
			t.Fatalf("local VALIDATION_ERROR must not upload files, got %v", uploads)
		}
		afterLocal, err := sh.svc.Get(subCtx, deployed.ID)
		if err != nil {
			t.Fatalf("Get after local validation failure: %v", err)
		}
		if afterLocal.ObservedState != workload.ObservedStateUnknown {
			t.Fatalf("observed_state after local validation failure = %q, want unknown", afterLocal.ObservedState)
		}
	})
}

func TestOperationsM4_RefreshBoundedConcurrencyAndOffline(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	const maxConcurrency = 2
	h := newM4Harness(t, maxConcurrency)

	seedM4Server(t, h.db, "srv-slow", server.StatusOnline)
	seedM4Server(t, h.db, "srv-fast-a", server.StatusOnline)
	seedM4Server(t, h.db, "srv-fast-b", server.StatusOnline)
	seedM4Server(t, h.db, "srv-offline", server.StatusOffline)
	seedArtifact(t, h.db, "art-bin")

	// Give srv-slow 3 (>= maxConcurrency) workloads positioned at the very front of List()
	// so a naive flat semaphore would fill all slots with srv-slow and starve healthy hosts.
	var slowWorkloads []workload.Workload
	for i := 1; i <= maxConcurrency+1; i++ {
		wSlow, err := h.svc.Create(ctx, workload.CreateInput{
			ServerID: "srv-slow",
			Slug:     fmt.Sprintf("slow-bin-%d", i),
			Name:     fmt.Sprintf("Slow Binary %d", i),
			Type:     workload.TypeBinary,
			Spec:     json.RawMessage(`{"artifact_id":"art-bin"}`),
		})
		if err != nil {
			t.Fatalf("create slow binary %d: %v", i, err)
		}
		slowWorkloads = append(slowWorkloads, wSlow)
	}
	wSvc, err := h.svc.Create(ctx, workload.CreateInput{
		ServerID: "srv-fast-a",
		Slug:     "fast-svc",
		Name:     "Fast Service",
		Type:     workload.TypeSystemdService,
		Spec:     json.RawMessage(`{"exec_start":"/bin/true"}`),
	})
	if err != nil {
		t.Fatalf("create fast service: %v", err)
	}
	wCompose, err := h.svc.Create(ctx, workload.CreateInput{
		ServerID: "srv-fast-a",
		Slug:     "fast-compose",
		Name:     "Fast Compose",
		Type:     workload.TypeDockerCompose,
		Spec:     json.RawMessage(`{"compose_yaml":"services:\n  api:\n    image: alpine\n"}`),
	})
	if err != nil {
		t.Fatalf("create fast compose: %v", err)
	}
	wTimer, err := h.svc.Create(ctx, workload.CreateInput{
		ServerID: "srv-fast-b",
		Slug:     "fast-timer",
		Name:     "Fast Timer",
		Type:     workload.TypeSystemdTimer,
		Spec:     json.RawMessage(`{"exec_start":"/bin/true","schedule_type":"on_calendar","schedule":"hourly"}`),
	})
	if err != nil {
		t.Fatalf("create fast timer: %v", err)
	}
	wOffline, err := h.svc.Create(ctx, workload.CreateInput{
		ServerID: "srv-offline",
		Slug:     "off-compose",
		Name:     "Offline Compose",
		Type:     workload.TypeDockerCompose,
		Spec:     json.RawMessage(`{"compose_yaml":"services:\n  api:\n    image: alpine\n"}`),
	})
	if err != nil {
		t.Fatalf("create offline compose: %v", err)
	}

	if _, err := h.db.ExecContext(ctx, `UPDATE workloads SET deployed_revision=1, remote_touched=1, compose_endpoint='unix:///run/engine.sock', compose_engine_id='fixture' WHERE id=?`, wCompose.ID); err != nil {
		t.Fatal(err)
	}
	// Pin created_at deterministically so srv-slow's 3 workloads are strictly first in List().
	orderedIDs := []string{
		slowWorkloads[0].ID,
		slowWorkloads[1].ID,
		slowWorkloads[2].ID,
		wSvc.ID,
		wCompose.ID,
		wTimer.ID,
		wOffline.ID,
	}
	for i, id := range orderedIDs {
		ts := fmt.Sprintf("2026-12-01T00:00:%02d+08:00", i+1)
		if _, err := h.db.ExecContext(ctx, `UPDATE workloads SET created_at=? WHERE id=?`, ts, id); err != nil {
			t.Fatalf("pin created_at for %s: %v", id, err)
		}
	}
	listed, err := h.svc.List(ctx, workload.ListFilter{})
	if err != nil {
		t.Fatalf("List workloads: %v", err)
	}
	if len(listed) != len(orderedIDs) {
		t.Fatalf("List len = %d, want %d", len(listed), len(orderedIDs))
	}
	for i := 0; i < len(slowWorkloads); i++ {
		if listed[i].ServerID != "srv-slow" {
			t.Fatalf("precondition failed: listed[%d].ServerID = %q, want srv-slow", i, listed[i].ServerID)
		}
	}

	// Pre-set offline workload DB state to "running" to verify Refresh actively persists "server_offline".
	if _, err := h.db.ExecContext(ctx, `UPDATE workloads SET observed_state='running' WHERE id=?`, wOffline.ID); err != nil {
		t.Fatalf("seed offline observed_state: %v", err)
	}

	// Configure remote state for online hosts.
	h.remote.mu.Lock()
	for i := 1; i <= len(slowWorkloads); i++ {
		unit := fmt.Sprintf("srv-slow/stackpier-slow-bin-%d.service", i)
		h.remote.installed[unit] = true
		h.remote.serviceState[unit] = "active"
	}
	h.remote.installed["srv-fast-a/stackpier-fast-svc.service"] = true
	h.remote.serviceState["srv-fast-a/stackpier-fast-svc.service"] = "active"
	h.remote.composeState["stackpier-fast-compose"] = workload.ObservedStateRunning
	h.remote.installed["srv-fast-b/stackpier-fast-timer.timer"] = true
	h.remote.timerState["srv-fast-b/stackpier-fast-timer.timer"] = "active"

	slowEntered := make(chan struct{})
	slowRelease := make(chan struct{})
	releaseSlow := sync.OnceFunc(func() { close(slowRelease) })
	defer releaseSlow()
	var enterOnce sync.Once
	var slowInFlight atomic.Int32
	var slowPeakFlight atomic.Int32
	h.remote.onSyncHook = func(ctx context.Context, target remote.Target, cmd string) {
		if target.ServerID == "srv-slow" {
			cur := slowInFlight.Add(1)
			for {
				prev := slowPeakFlight.Load()
				if cur <= prev || slowPeakFlight.CompareAndSwap(prev, cur) {
					break
				}
			}
			defer slowInFlight.Add(-1)

			enterOnce.Do(func() { close(slowEntered) })
			select {
			case <-slowRelease:
			case <-ctx.Done():
			}
		}
	}
	h.remote.mu.Unlock()

	refreshDone := make(chan struct{})
	go func() {
		defer close(refreshDone)
		h.ops.Refresh(ctx)
	}()

	// Wait until srv-slow is actively blocked inside its SSH probe.
	select {
	case <-slowEntered:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for srv-slow to enter SyncStatus")
	}

	// Even while srv-slow (which has 3 >= maxConcurrency workloads at the front of List) is blocked,
	// all other hosts + offline workload MUST complete!
	deadline := time.Now().Add(3 * time.Second)
	for {
		var sSvc, sCompose, sTimer, sOff string
		err1 := h.db.QueryRowContext(ctx, `SELECT observed_state FROM workloads WHERE id=?`, wSvc.ID).Scan(&sSvc)
		err2 := h.db.QueryRowContext(ctx, `SELECT observed_state FROM workloads WHERE id=?`, wCompose.ID).Scan(&sCompose)
		err3 := h.db.QueryRowContext(ctx, `SELECT observed_state FROM workloads WHERE id=?`, wTimer.ID).Scan(&sTimer)
		err4 := h.db.QueryRowContext(ctx, `SELECT observed_state FROM workloads WHERE id=?`, wOffline.ID).Scan(&sOff)
		if err1 != nil || err2 != nil || err3 != nil || err4 != nil {
			t.Fatalf("query observed states: %v %v %v %v", err1, err2, err3, err4)
		}
		if sSvc == workload.ObservedStateRunning &&
			sCompose == workload.ObservedStateRunning &&
			sTimer == workload.ObservedStateEnabled &&
			sOff == workload.ObservedStateServerOffline {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("fast/offline hosts blocked by slow host: svc=%q compose=%q timer=%q offline=%q", sSvc, sCompose, sTimer, sOff)
		}
		time.Sleep(10 * time.Millisecond)
	}

	// Offline server must have triggered ZERO remote SSH commands.
	if offCmds := h.remote.commandsFor("srv-offline"); len(offCmds) != 0 {
		t.Fatalf("offline server triggered remote SSH commands: %v", offCmds)
	}

	// Release slow host and wait for Refresh to finish.
	releaseSlow()
	select {
	case <-refreshDone:
	case <-time.After(3 * time.Second):
		t.Fatal("Refresh did not return after releasing slow host")
	}

	for _, wSlow := range slowWorkloads {
		var sSlow string
		if err := h.db.QueryRowContext(ctx, `SELECT observed_state FROM workloads WHERE id=?`, wSlow.ID).Scan(&sSlow); err != nil {
			t.Fatalf("query slow workload %s state: %v", wSlow.Slug, err)
		}
		if sSlow != workload.ObservedStateRunning {
			t.Fatalf("slow workload %s observed_state = %q, want running", wSlow.Slug, sSlow)
		}
	}
	if peak := h.remote.peakFlight.Load(); peak > maxConcurrency {
		t.Fatalf("Refresh peak concurrency = %d, exceeds TaskMaxConcurrency=%d", peak, maxConcurrency)
	}
	if slowPeak := slowPeakFlight.Load(); slowPeak != 1 {
		t.Fatalf("srv-slow peak concurrency = %d, want 1 (per-server serial refresh)", slowPeak)
	}

	// Context cancellation: Refresh must wait for in-flight goroutines before returning (no goroutine leak)
	// and stop the slow server's worker from syncing remaining workloads after cancellation.
	cancelEntered := make(chan struct{})
	var cancelOnce sync.Once
	var slowCancelAttempts atomic.Int32
	h.remote.mu.Lock()
	h.remote.onSyncHook = func(ctx context.Context, target remote.Target, cmd string) {
		if target.ServerID == "srv-slow" {
			slowCancelAttempts.Add(1)
			cancelOnce.Do(func() { close(cancelEntered) })
			<-ctx.Done()
		}
	}
	h.remote.mu.Unlock()

	cancelCtx, cancel := context.WithCancel(ctx)
	canceledDone := make(chan struct{})
	go func() {
		defer close(canceledDone)
		h.ops.Refresh(cancelCtx)
	}()

	select {
	case <-cancelEntered:
	case <-time.After(3 * time.Second):
		cancel()
		t.Fatal("timed out waiting for canceled Refresh to enter srv-slow")
	}
	cancel()

	select {
	case <-canceledDone:
	case <-time.After(3 * time.Second):
		t.Fatal("canceled Refresh did not return promptly")
	}
	if cur := h.remote.inFlight.Load(); cur != 0 {
		t.Fatalf("inFlight after canceled Refresh = %d, want 0 (goroutine leak)", cur)
	}
	if attempts := slowCancelAttempts.Load(); attempts != 1 {
		t.Fatalf("srv-slow sync attempts under canceled ctx = %d, want 1", attempts)
	}

	// Verify TaskMaxConcurrency == 0 falls back safely to 1 without deadlocking.
	h.remote.mu.Lock()
	h.remote.onSyncHook = nil
	h.remote.mu.Unlock()
	opsZero := workload.NewM5FixtureOperations(
		h.svc,
		h.tasks,
		h.servers,
		driver.NewSystemdDriver(h.remote, nil),
		driver.NewDockerComposeDriver(h.remote, nil),
		config.Config{DataDir: h.dataDir, MasterKey: m4MasterKey, ProbeTimeoutSec: 5, TaskMaxConcurrency: 0},
	)
	if err := opsZero.InitializeHistory(ctx); err != nil {
		t.Fatalf("opsZero.InitializeHistory: %v", err)
	}
	zeroDone := make(chan struct{})
	go func() {
		defer close(zeroDone)
		opsZero.Refresh(ctx)
	}()
	select {
	case <-zeroDone:
	case <-time.After(3 * time.Second):
		t.Fatal("Refresh with TaskMaxConcurrency=0 hung")
	}
}
