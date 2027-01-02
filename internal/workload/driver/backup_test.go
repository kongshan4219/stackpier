package driver

import (
	"archive/tar"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/kongshan4219/stackpier/internal/backup"
	"github.com/kongshan4219/stackpier/internal/remote"
)

type fakeBackupExecutor struct {
	mu      sync.Mutex
	cmds    []string
	handle  func(cmd string) (remote.CommandResult, error)
	stream  func(ctx context.Context, cmd string, stdout, stderr io.Writer) (int, error)
	fetcher bool
}

func (f *fakeBackupExecutor) Exec(_ context.Context, _ remote.Target, cmd string) (remote.CommandResult, error) {
	f.mu.Lock()
	f.cmds = append(f.cmds, cmd)
	h := f.handle
	f.mu.Unlock()
	if h != nil {
		return h(cmd)
	}
	return remote.CommandResult{ExitCode: 0}, nil
}

func (f *fakeBackupExecutor) FetchHostKey(_ context.Context, _ remote.Target) (string, error) {
	return "fp-1", nil
}

func (f *fakeBackupExecutor) ExecStreamSplit(ctx context.Context, _ remote.Target, cmd string, stdout, stderr io.Writer, _ int) (string, int, error) {
	f.mu.Lock()
	f.cmds = append(f.cmds, cmd)
	s := f.stream
	f.mu.Unlock()
	if s != nil {
		code, err := s(ctx, cmd, stdout, stderr)
		return "", code, err
	}
	return "", 0, nil
}

func (f *fakeBackupExecutor) allCmds() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.cmds...)
}

func sampleBackupFixture() (WorkloadRef, BackupExportRequest) {
	digest := strings.Repeat("a", 64)
	scriptSHA := strings.Repeat("b", 64)
	attemptID := "11111111-1111-4111-8111-111111111111"
	id := ProjectIdentity{
		Server:     "srv-1",
		ID:         "wl-1",
		Slug:       "demo",
		TemplateID: "tpl-1",
		Type:       "binary",
	}
	ref := WorkloadRef{
		ManagedRoot: "/opt/stackpier",
		Slug:        "demo",
		WorkloadDir: "/opt/stackpier/workloads/demo",
		Target: remote.Target{
			ServerID:           "srv-1",
			Username:           "root",
			UseSudo:            false,
			HostKeyFingerprint: "fp-1",
		},
	}
	req := BackupExportRequest{
		AttemptID:       attemptID,
		RequestID:       "req-1",
		Identity:        id,
		ApprovalDigest:  digest,
		ReleaseTask:     "rel-task-1",
		Release:         &Release{ID: "wl-1", Task: "rel-task-1", Version: 100, Revision: 2},
		EnvSHA:          digest,
		Version:         100,
		Revision:        2,
		BackupScriptSHA: scriptSHA,
		RunAs:           "appuser",
		TimeoutSec:      120,
		MaxBytes:        1024 * 1024,
		MaxEntries:      100,
		Env:             map[string]string{"DB_HOST": "127.0.0.1"},
	}
	return ref, req
}

func TestBackupExportRequestValidate(t *testing.T) {
	baseRef, baseReq := sampleBackupFixture()
	if err := baseReq.Validate(baseRef); err != nil {
		t.Fatalf("expected valid request, got %v", err)
	}

	cases := []struct {
		name string
		mut  func(*WorkloadRef, *BackupExportRequest)
	}{
		{"host_unverified", func(ref *WorkloadRef, _ *BackupExportRequest) { ref.Target.HostKeyFingerprint = "" }},
		{"foreign_server", func(ref *WorkloadRef, _ *BackupExportRequest) { ref.Target.ServerID = "other" }},
		{"wrong_release", func(_ *WorkloadRef, req *BackupExportRequest) { req.Release.Revision++ }},
		{"bad_attempt_id", func(_ *WorkloadRef, req *BackupExportRequest) { req.AttemptID = "../escape" }},
		{"bad_run_as", func(_ *WorkloadRef, req *BackupExportRequest) { req.RunAs = "root;id" }},
		{"zero_timeout", func(_ *WorkloadRef, req *BackupExportRequest) { req.TimeoutSec = 0 }},
		{"zero_max_bytes", func(_ *WorkloadRef, req *BackupExportRequest) { req.MaxBytes = 0 }},
		{"zero_max_entries", func(_ *WorkloadRef, req *BackupExportRequest) { req.MaxEntries = 0 }},
		{"container_access_non_compose", func(_ *WorkloadRef, req *BackupExportRequest) { req.ContainerAccess = true }},
		{"compose_project_without_access", func(_ *WorkloadRef, req *BackupExportRequest) {
			req.Identity.Type = "docker_compose"
			req.ComposeProject = "stackpier-demo"
		}},
		{"env_stackpier", func(_ *WorkloadRef, req *BackupExportRequest) { req.Env = map[string]string{"STACKPIER_TOKEN": "x"} }},
		{"env_ld_preload", func(_ *WorkloadRef, req *BackupExportRequest) { req.Env = map[string]string{"LD_PRELOAD": "/tmp/x.so"} }},
		{"env_docker_host", func(_ *WorkloadRef, req *BackupExportRequest) { req.Env = map[string]string{"DOCKER_HOST": "tcp://x"} }},
		{"env_path", func(_ *WorkloadRef, req *BackupExportRequest) { req.Env = map[string]string{"PATH": "/tmp"} }},
		{"env_bash_env", func(_ *WorkloadRef, req *BackupExportRequest) { req.Env = map[string]string{"BASH_ENV": "/tmp/x"} }},
		{"env_node_options", func(_ *WorkloadRef, req *BackupExportRequest) {
			req.Env = map[string]string{"NODE_OPTIONS": "--require x"}
		}},
		{"env_newline", func(_ *WorkloadRef, req *BackupExportRequest) { req.Env = map[string]string{"DB_HOST": "a\nb"} }},
	}
	for _, tc := range cases {
		ref, req := sampleBackupFixture()
		tc.mut(&ref, &req)
		if err := req.Validate(ref); err == nil {
			t.Errorf("%s: expected error, got nil", tc.name)
		}
	}
}

func makeBackupFakeHandler(req BackupExportRequest, unitState string, receiptJSON string, archiveData []byte, launchExit int) func(string) (remote.CommandResult, error) {
	identJSON, _ := json.Marshal(req.Identity)
	relJSON, _ := json.Marshal(req.Release)
	verJSON, _ := json.Marshal(RemoteVersion{ID: req.Identity.ID, Version: req.Version})
	intentJSON, _ := json.Marshal(backupIntent{
		AttemptID:      req.AttemptID,
		RequestID:      req.RequestID,
		Identity:       req.Identity,
		ApprovalDigest: req.ApprovalDigest,
		ReleaseTask:    req.ReleaseTask,
		Version:        req.Version,
		Revision:       req.Revision,
		RunAs:          req.RunAs,
		SystemdUnit:    BackupSystemdUnitName(req.AttemptID),
		MaxBytes:       req.MaxBytes,
		MaxEntries:     req.MaxEntries,
	})
	sum := sha256.Sum256(archiveData)
	archiveSHA := hex.EncodeToString(sum[:])

	return func(cmd string) (remote.CommandResult, error) {
		cmd = strings.ReplaceAll(cmd, `'\''`, `'`)
		switch {
		case strings.Contains(cmd, "id -u") && !strings.Contains(cmd, "id -g"):
			return remote.CommandResult{Stdout: "0\n"}, nil
		case strings.Contains(cmd, "cat /proc/self/mountinfo"):
			return remote.CommandResult{Stdout: "22 1 8:1 / / rw,relatime - ext4 /dev/sda1 rw\n"}, nil
		case strings.Contains(cmd, "stat -c 'DIR|%n|%u|%a'"):
			return remote.CommandResult{Stdout: "DIR|/|0|755\nDIR|/opt|0|755\nDIR|/opt/stackpier|0|755\nDIR|/opt/stackpier/workloads|0|755\nDIR|/opt/stackpier/workloads/demo|0|755\nDIR|/etc|0|755\nDIR|/etc/systemd|0|755\nDIR|/etc/systemd/system|0|755\n"}, nil
		case strings.Contains(cmd, "echo LINK"):
			switch {
			case strings.Contains(cmd, "/state/identity.json"),
				strings.Contains(cmd, "/state/release.json"),
				strings.Contains(cmd, "/state/version.json"),
				strings.Contains(cmd, "/project/backup.sh"),
				strings.Contains(cmd, "/intent.json"),
				strings.Contains(cmd, "/runner.sh"),
				strings.Contains(cmd, "/env.file"),
				strings.Contains(cmd, "/archive.tar.gz"):
				return remote.CommandResult{Stdout: "FILE\n"}, nil
			case strings.Contains(cmd, "/work/receipt.json"):
				if receiptJSON == "" {
					return remote.CommandResult{Stdout: "NONE\n"}, nil
				}
				return remote.CommandResult{Stdout: "FILE\n"}, nil
			case strings.Contains(cmd, "/backup/"+req.AttemptID):
				if receiptJSON == "" && unitState == "" {
					return remote.CommandResult{Stdout: "NONE\n"}, nil
				}
				return remote.CommandResult{Stdout: "DIR\n"}, nil
			case strings.Contains(cmd, "/state"):
				return remote.CommandResult{Stdout: "DIR\n"}, nil
			default:
				return remote.CommandResult{Stdout: "NONE\n"}, nil
			}
		case strings.Contains(cmd, "cat -- ") && strings.Contains(cmd, "identity.json"):
			return remote.CommandResult{Stdout: string(identJSON)}, nil
		case strings.Contains(cmd, "cat -- ") && strings.Contains(cmd, "release.json"):
			return remote.CommandResult{Stdout: string(relJSON)}, nil
		case strings.Contains(cmd, "cat -- ") && strings.Contains(cmd, "version.json"):
			return remote.CommandResult{Stdout: string(verJSON)}, nil
		case strings.Contains(cmd, "cat -- ") && strings.Contains(cmd, "intent.json"):
			return remote.CommandResult{Stdout: string(intentJSON)}, nil
		case strings.Contains(cmd, "cat -- ") && strings.Contains(cmd, "receipt.json"):
			return remote.CommandResult{Stdout: receiptJSON}, nil
		case strings.Contains(cmd, "stat -c '%F|%h|%a'") && strings.Contains(cmd, "backup.sh"):
			return remote.CommandResult{Stdout: "regular file|1|755\n"}, nil
		case strings.Contains(cmd, "sha256sum -- ") && strings.Contains(cmd, "backup.sh"):
			return remote.CommandResult{Stdout: req.BackupScriptSHA + "  backup.sh\n"}, nil
		case strings.Contains(cmd, "sha256sum -- ") && strings.Contains(cmd, "archive.tar.gz"):
			return remote.CommandResult{Stdout: archiveSHA + "  archive.tar.gz\n"}, nil
		case strings.Contains(cmd, "stat -c '%F|%h|%u|%s'") && strings.Contains(cmd, "receipt.json"):
			if receiptJSON == "" {
				return remote.CommandResult{ExitCode: 1}, nil
			}
			return remote.CommandResult{Stdout: "regular file|1|1000|128\n"}, nil
		case strings.Contains(cmd, "stat -c '%F|%h|%u|%s'") && strings.Contains(cmd, "archive.tar.gz"):
			return remote.CommandResult{Stdout: "regular file|1|1000|" + jsonNumber(len(archiveData)) + "\n"}, nil
		case strings.Contains(cmd, "df -Pk"):
			return remote.CommandResult{Stdout: "1073741824\n"}, nil
		case strings.Contains(cmd, "id -u") && strings.Contains(cmd, "id -g"):
			return remote.CommandResult{Stdout: "1000 1000\n"}, nil
		case strings.Contains(cmd, "systemd-run --unit="):
			return remote.CommandResult{ExitCode: launchExit}, nil
		case strings.Contains(cmd, "systemctl show --no-pager -p LoadState"):
			return remote.CommandResult{Stdout: unitState}, nil
		default:
			return remote.CommandResult{ExitCode: 0}, nil
		}
	}
}

func jsonNumber(n int) string {
	b, _ := json.Marshal(n)
	return string(b)
}

func TestStartBackupExportUsesSystemdRunNoPythonAndDualIdentity(t *testing.T) {
	for _, tc := range []struct {
		name     string
		username string
		useSudo  bool
		wantSudo bool
	}{
		{"root", "root", false, false},
		{"non_root_sudo", "deploy", true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ref, req := sampleBackupFixture()
			ref.Target.Username = tc.username
			ref.Target.UseSudo = tc.useSudo
			fake := &fakeBackupExecutor{handle: makeBackupFakeHandler(req, "", "", nil, 0)}
			drv := NewSystemdDriver(fake, nil)

			res, err := drv.StartBackupExport(context.Background(), ref, req)
			if tc.useSudo {
				if err == nil || len(fake.allCmds()) != 0 {
					t.Fatal("non-root backup must fail before remote work")
				}
				return
			}
			if err != nil {
				t.Fatalf("StartBackupExport failed: %v", err)
			}
			if res.Status != "running" || res.SystemdUnit != BackupSystemdUnitName(req.AttemptID) {
				t.Fatalf("unexpected result: %+v", res)
			}
			cmds := fake.allCmds()
			var sawLaunch, sawRunner bool
			for _, c := range cmds {
				if strings.Contains(c, "python3") {
					t.Fatalf("unexpected python3 invocation: %s", c)
				}
				if tc.wantSudo && !strings.Contains(c, "sudo -n") {
					t.Errorf("expected sudo -n in %s", c)
				}
				if !tc.wantSudo && strings.Contains(c, "sudo -n") {
					t.Errorf("unexpected sudo -n in root mode: %s", c)
				}
				if strings.Contains(c, "systemd-run") && strings.Contains(c, "--unit=") {
					sawLaunch = true
					if strings.Contains(c, "--collect") {
						t.Errorf("unexpected --collect in launch command: %s", c)
					}
					for _, want := range []string{
						"--property=User=",
						"--property=WorkingDirectory=",
						"--property=RuntimeMaxSec=120",
						"--property=KillMode=control-group",
						"--property=TimeoutStopSec=15",
						"--property=EnvironmentFile=",
					} {
						if !strings.Contains(c, want) {
							t.Errorf("launch cmd missing %q: %s", want, c)
						}
					}
					if strings.Contains(c, "--wait") {
						t.Errorf("launch cmd must not pass --wait: %s", c)
					}
				}
				if strings.Contains(c, "runner.sh") && strings.Contains(c, "base64") {
					sawRunner = true
				}
			}
			if !sawLaunch || !sawRunner {
				t.Fatalf("sawLaunch=%v sawRunner=%v", sawLaunch, sawRunner)
			}
		})
	}
}

// This exercises StartBackupExport, not just an isolated calculation: no
// systemd unit may start when either required filesystem is short on space.
func TestStartBackupExportChecksPersistentCacheDiskSpace(t *testing.T) {
	const gib int64 = 1 << 30
	for _, tc := range []struct {
		name                          string
		cache, v4                     bool
		rootFree, cacheFree, existing int64
		wantStart                     bool
		wantCacheProbe                bool
	}{
		{"production_split_disks", true, true, 19 * gib, 1000 * gib, 0, true, true},
		{"reuse_existing_cache", true, true, 19 * gib, 90 * gib, 217 * gib, true, true},
		{"insufficient_cache_capacity", true, true, 19 * gib, 80 * gib, 217 * gib, false, true},
		{"no_cache_headroom", true, true, 19 * gib, 0, 300 * gib, false, true},
		{"insufficient_staging_metadata", true, true, 64 << 20, 1000 * gib, 0, false, false},
		{"ordinary_v4_still_checks_payload", false, true, 19 * gib, 1000 * gib, 0, false, false},
		{"legacy_cache_still_checks_archive_disk", true, false, 19 * gib, 1000 * gib, 0, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ref, req := sampleBackupFixture()
			req.CacheEnabled, req.StreamV4 = tc.cache, tc.v4
			req.CacheRoot, req.WorkloadID = "/data/stackpier-cache", "wl-1"
			req.MaxBytes = 300 * gib
			handle := makeBackupFakeHandler(req, "", "", nil, 0)
			var cacheProbe, launch bool
			ex := &fakeBackupExecutor{handle: func(cmd string) (remote.CommandResult, error) {
				switch {
				case strings.Contains(cmd, "df -Pk"):
					free := tc.rootFree
					if strings.Contains(cmd, "/data/stackpier-cache/wl-1/data") {
						cacheProbe = true
						free = tc.cacheFree
					}
					return remote.CommandResult{Stdout: strconv.FormatInt(free, 10) + "\n"}, nil
				case strings.Contains(cmd, "du -sx -B1"):
					return remote.CommandResult{Stdout: strconv.FormatInt(tc.existing, 10) + "\t/data/stackpier-cache/wl-1/data\n"}, nil
				case strings.Contains(cmd, "systemd-run --unit="):
					launch = true
				}
				return handle(cmd)
			}}
			drv := NewSystemdDriver(ex, nil)
			res, err := drv.StartBackupExport(t.Context(), ref, req)
			if err != nil {
				t.Fatal(err)
			}
			if launch != tc.wantStart || cacheProbe != tc.wantCacheProbe {
				t.Fatalf("launch=%v cacheProbe=%v result=%+v", launch, cacheProbe, res)
			}
			if !tc.wantStart && (res.Status != "not_started" || res.Reason != "insufficient_space") {
				t.Fatalf("unexpected refusal: %+v", res)
			}
		})
	}
}

func TestStartBackupExportFailureCleansUnitAndEnvFile(t *testing.T) {
	ref, req := sampleBackupFixture()
	fake := &fakeBackupExecutor{handle: makeBackupFakeHandler(req, "", "", nil, 1)}
	drv := NewSystemdDriver(fake, nil)

	res, err := drv.StartBackupExport(context.Background(), ref, req)
	if err != nil {
		t.Fatalf("expected failed status, got err: %v", err)
	}
	if res.Status != "failed" || res.Reason != "export_failed" {
		t.Fatalf("unexpected result: %+v", res)
	}
	var sawReset, sawEnvRM bool
	for _, c := range fake.allCmds() {
		if strings.Contains(c, "systemctl reset-failed") && strings.Contains(c, BackupSystemdUnitName(req.AttemptID)) {
			sawReset = true
		}
		if strings.Contains(c, "rm -f --") && strings.Contains(c, "env.file") {
			sawEnvRM = true
		}
	}
	if !sawReset || !sawEnvRM {
		t.Fatalf("failure teardown incomplete: sawReset=%v sawEnvRM=%v", sawReset, sawEnvRM)
	}
}

func TestBuildBackupRunnerScriptGuardsUnsafeEntries(t *testing.T) {
	s := buildBackupRunnerScript("/opt/stackpier/workloads/demo/project", "/tmp/w", "/tmp/w/export", "/tmp/w/archive.tar.gz", "/tmp/w/receipt.json", 1024, 10)
	for _, want := range []string{
		"-type l",
		"-type b",
		"-type c",
		"-type p",
		"-type s",
		"-links +1",
		"empty_backup",
		"unsafe_entry",
		"entry_limit",
		"size_limit",
		"tar -czf",
		"sha256sum",
	} {
		if !strings.Contains(s, want) {
			t.Errorf("runner script missing %q", want)
		}
	}
	if strings.Contains(s, "python") {
		t.Fatalf("runner script must not invoke python")
	}
}

func TestQueryBackupStatusStatesAndEnvRemoval(t *testing.T) {
	ref, req := sampleBackupFixture()
	archive := []byte("tar-gz-bytes")
	sum := sha256.Sum256(archive)
	archiveSHA := hex.EncodeToString(sum[:])

	sealedReceipt, _ := json.Marshal(backupReceipt{
		Status:           "sealed",
		ArchiveSHA256:    archiveSHA,
		ArchiveSize:      int64(len(archive)),
		UncompressedSize: 64,
		EntryCount:       2,
	})

	cases := []struct {
		name       string
		unitState  string
		receipt    string
		wantStatus string
		wantReason string
		wantEnvRM  bool
	}{
		{"running", "LoadState=loaded\nActiveState=active\nSubState=running\nResult=success\n", "", "running", "", false},
		{"sealed", "LoadState=loaded\nActiveState=inactive\nSubState=dead\nResult=success\n", string(sealedReceipt), "sealed", "", true},
		{"failed_empty", "LoadState=loaded\nActiveState=failed\nSubState=failed\nResult=exit-code\n", `{"status":"failed","reason":"empty_backup"}`, "failed", "empty_backup", true},
		{"failed_unsafe", "LoadState=loaded\nActiveState=failed\nSubState=failed\nResult=exit-code\n", `{"status":"failed","reason":"unsafe_entry"}`, "failed", "unsafe_entry", true},
		{"timeout_no_receipt", "LoadState=loaded\nActiveState=failed\nSubState=failed\nResult=timeout\n", "", "failed", "timeout", true},
		{"unknown_stopped", "LoadState=not-found\nActiveState=inactive\nSubState=dead\nResult=success\n", "", "unknown", "stopped_no_output", true},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			fake := &fakeBackupExecutor{handle: makeBackupFakeHandler(req, tc.unitState, tc.receipt, archive, 0)}
			drv := NewSystemdDriver(fake, nil)
			res, err := drv.QueryBackupStatus(context.Background(), ref, BackupStatusRequest{
				AttemptID:      req.AttemptID,
				RequestID:      req.RequestID,
				Identity:       req.Identity,
				ApprovalDigest: req.ApprovalDigest,
				ReleaseTask:    req.ReleaseTask,
				Version:        req.Version,
				Revision:       req.Revision,
				RunAs:          req.RunAs,
				MaxBytes:       req.MaxBytes,
			})
			if err != nil {
				t.Fatalf("QueryBackupStatus failed: %v", err)
			}
			if res.Status != tc.wantStatus || res.Reason != tc.wantReason {
				t.Fatalf("got status=%q reason=%q, want %q/%q", res.Status, res.Reason, tc.wantStatus, tc.wantReason)
			}
			var sawEnvRM bool
			for _, c := range fake.allCmds() {
				if strings.Contains(c, "rm -f --") && strings.Contains(c, "env.file") {
					sawEnvRM = true
				}
			}
			if sawEnvRM != tc.wantEnvRM {
				t.Errorf("sawEnvRM=%v want %v", sawEnvRM, tc.wantEnvRM)
			}
		})
	}
}

func TestFetchBackupArchiveVerificationAndIdleTimeout(t *testing.T) {
	ref, req := sampleBackupFixture()
	archive := []byte("hello-archive-body")
	sum := sha256.Sum256(archive)
	archiveSHA := hex.EncodeToString(sum[:])

	fetchReq := BackupFetchRequest{
		AttemptID:      req.AttemptID,
		RequestID:      req.RequestID,
		Identity:       req.Identity,
		ApprovalDigest: req.ApprovalDigest,
		ReleaseTask:    req.ReleaseTask,
		Version:        req.Version,
		Revision:       req.Revision,
		RunAs:          req.RunAs,
		ArchiveSHA:     archiveSHA,
		ArchiveSize:    int64(len(archive)),
		MaxBytes:       req.MaxBytes,
	}

	// Happy path
	fake := &fakeBackupExecutor{
		handle: makeBackupFakeHandler(req, "LoadState=loaded\nActiveState=inactive\n", "ok", archive, 0),
		stream: func(_ context.Context, _ string, stdout, _ io.Writer) (int, error) {
			_, err := stdout.Write(archive)
			return 0, err
		},
	}
	drv := NewSystemdDriver(fake, nil)
	var out bytes.Buffer
	var progress int64
	if err := drv.FetchBackupArchive(context.Background(), ref, fetchReq, &out, time.Second, func(n int64) { progress += n }); err != nil {
		t.Fatalf("FetchBackupArchive failed: %v", err)
	}
	if !bytes.Equal(out.Bytes(), archive) || progress != int64(len(archive)) {
		t.Fatalf("got body=%q progress=%d", out.String(), progress)
	}

	// Tampered stream (SHA mismatch)
	fakeBad := &fakeBackupExecutor{
		handle: makeBackupFakeHandler(req, "LoadState=loaded\nActiveState=inactive\n", "ok", archive, 0),
		stream: func(_ context.Context, _ string, stdout, _ io.Writer) (int, error) {
			bad := append([]byte(nil), archive...)
			bad[0] ^= 0xff
			_, err := stdout.Write(bad)
			return 0, err
		},
	}
	out.Reset()
	if err := NewSystemdDriver(fakeBad, nil).FetchBackupArchive(context.Background(), ref, fetchReq, &out, time.Second, nil); !errors.Is(err, errInvalidBackupArchive) {
		t.Fatalf("expected errInvalidBackupArchive on tampered body, got %v", err)
	}

	// Short stream (length mismatch)
	fakeShort := &fakeBackupExecutor{
		handle: makeBackupFakeHandler(req, "LoadState=loaded\nActiveState=inactive\n", "ok", archive, 0),
		stream: func(_ context.Context, _ string, stdout, _ io.Writer) (int, error) {
			_, err := stdout.Write(archive[:4])
			return 0, err
		},
	}
	out.Reset()
	if err := NewSystemdDriver(fakeShort, nil).FetchBackupArchive(context.Background(), ref, fetchReq, &out, time.Second, nil); !errors.Is(err, errInvalidBackupArchive) {
		t.Fatalf("expected errInvalidBackupArchive on short body, got %v", err)
	}

	// Idle timeout
	fakeSlow := &fakeBackupExecutor{
		handle: makeBackupFakeHandler(req, "LoadState=loaded\nActiveState=inactive\n", "ok", archive, 0),
		stream: func(ctx context.Context, _ string, _ io.Writer, _ io.Writer) (int, error) {
			<-ctx.Done()
			return 0, ctx.Err()
		},
	}
	out.Reset()
	if err := NewSystemdDriver(fakeSlow, nil).FetchBackupArchive(context.Background(), ref, fetchReq, &out, 30*time.Millisecond, nil); err == nil {
		t.Fatalf("expected idle timeout error")
	}
}

func TestAckBackupCleanupIdempotentAndResetsUnit(t *testing.T) {
	ref, req := sampleBackupFixture()
	fake := &fakeBackupExecutor{handle: makeBackupFakeHandler(req, "LoadState=loaded\nActiveState=inactive\n", "ok", []byte("x"), 0)}
	drv := NewSystemdDriver(fake, nil)

	ackReq := BackupAckRequest{
		AttemptID:      req.AttemptID,
		RequestID:      req.RequestID,
		Identity:       req.Identity,
		ApprovalDigest: req.ApprovalDigest,
		ReleaseTask:    req.ReleaseTask,
		Version:        req.Version,
		Revision:       req.Revision,
		BackupID:       "bk-1",
	}
	if err := drv.AckBackupCleanup(context.Background(), ref, ackReq); err != nil {
		t.Fatalf("AckBackupCleanup failed: %v", err)
	}
	var sawCleanup bool
	for _, c := range fake.allCmds() {
		if strings.Contains(c, "systemctl stop --") &&
			strings.Contains(c, "systemctl reset-failed --") &&
			strings.Contains(c, "rm -f --") &&
			strings.Contains(c, "env.file") &&
			strings.Contains(c, "rm -rf --") &&
			strings.Contains(c, "[ ! -e ") &&
			strings.Contains(c, req.AttemptID) &&
			strings.Contains(c, "rmdir --") {
			sawCleanup = true
		}
	}
	if !sawCleanup {
		t.Fatalf("expected complete cleanup sequence, got cmds: %v", fake.allCmds())
	}

	// Idempotent when attemptDir is already gone.
	fakeGone := &fakeBackupExecutor{handle: makeBackupFakeHandler(req, "", "", nil, 0)}
	if err := NewSystemdDriver(fakeGone, nil).AckBackupCleanup(context.Background(), ref, ackReq); err != nil {
		t.Fatalf("expected idempotent cleanup success, got %v", err)
	}
}

func TestBackupPreflightRequiresRunningAndTimerExclusion(t *testing.T) {
	type unitState struct {
		active       string
		fragmentPath string
	}
	const (
		svcName  = "stackpier-demo.service"
		svcPath  = "/etc/systemd/system/stackpier-demo.service"
		tmrName  = "stackpier-demo.timer"
		tmrPath  = "/etc/systemd/system/stackpier-demo.timer"
		altSvc   = "/usr/lib/systemd/system/stackpier-demo.service"
		altRunSv = "/run/systemd/system/stackpier-demo.service"
		altTmr   = "/usr/lib/systemd/system/stackpier-demo.timer"
	)

	cases := []struct {
		name            string
		workloadType    string
		requiresRunning bool
		units           map[string]unitState
		wantStatus      string
		wantReason      string
		wantErrContains string
		wantLaunch      bool
	}{
		{
			name:            "service_requires_running_active",
			workloadType:    "systemd_service",
			requiresRunning: true,
			units: map[string]unitState{
				svcName: {active: "active", fragmentPath: svcPath},
			},
			wantStatus: "running",
			wantLaunch: true,
		},
		{
			name:            "timer_requires_running_active",
			workloadType:    "systemd_timer",
			requiresRunning: true,
			units: map[string]unitState{
				svcName: {active: "inactive", fragmentPath: svcPath},
				tmrName: {active: "active", fragmentPath: tmrPath},
			},
			wantStatus: "running",
			wantLaunch: true,
		},
		{
			name:            "service_requires_running_stopped",
			workloadType:    "systemd_service",
			requiresRunning: true,
			units: map[string]unitState{
				svcName: {active: "inactive", fragmentPath: svcPath},
			},
			wantStatus: "not_started",
			wantReason: "workload_not_running",
		},
		{
			name:            "timer_requires_running_stopped",
			workloadType:    "systemd_timer",
			requiresRunning: true,
			units: map[string]unitState{
				svcName: {active: "inactive", fragmentPath: svcPath},
				tmrName: {active: "inactive", fragmentPath: tmrPath},
			},
			wantStatus: "not_started",
			wantReason: "workload_not_running",
		},
		{
			name:            "timer_exclusion_service_active",
			workloadType:    "systemd_timer",
			requiresRunning: false,
			units: map[string]unitState{
				svcName: {active: "active", fragmentPath: svcPath},
				tmrName: {active: "active", fragmentPath: tmrPath},
			},
			wantStatus: "not_started",
			wantReason: "timer_running",
		},
		{
			name:            "timer_exclusion_service_stopped",
			workloadType:    "systemd_timer",
			requiresRunning: false,
			units: map[string]unitState{
				svcName: {active: "inactive", fragmentPath: svcPath},
				tmrName: {active: "active", fragmentPath: tmrPath},
			},
			wantStatus: "running",
			wantLaunch: true,
		},
		{
			name:            "service_fragment_path_mismatch",
			workloadType:    "systemd_service",
			requiresRunning: true,
			units: map[string]unitState{
				svcName: {active: "active", fragmentPath: altSvc},
			},
			wantErrContains: "unit_identity",
		},
		{
			name:            "timer_fragment_path_mismatch",
			workloadType:    "systemd_timer",
			requiresRunning: true,
			units: map[string]unitState{
				svcName: {active: "inactive", fragmentPath: svcPath},
				tmrName: {active: "active", fragmentPath: altTmr},
			},
			wantErrContains: "unit_identity",
		},
		{
			name:            "timer_service_fragment_path_mismatch",
			workloadType:    "systemd_timer",
			requiresRunning: false,
			units: map[string]unitState{
				svcName: {active: "inactive", fragmentPath: altRunSv},
				tmrName: {active: "active", fragmentPath: tmrPath},
			},
			wantErrContains: "unit_identity",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ref, req := sampleBackupFixture()
			req.Identity.Type = tc.workloadType
			req.RequiresRunning = tc.requiresRunning
			base := makeBackupFakeHandler(req, "", "", nil, 0)

			fake := &fakeBackupExecutor{handle: func(cmd string) (remote.CommandResult, error) {
				norm := strings.ReplaceAll(cmd, `'\''`, `'`)
				if strings.Contains(norm, "echo LINK") && (strings.Contains(norm, svcName) || strings.Contains(norm, tmrName)) {
					if strings.Contains(norm, "p='"+svcPath+"'\n") || strings.Contains(norm, "p='"+tmrPath+"'\n") {
						return remote.CommandResult{Stdout: "FILE\n"}, nil
					}
					return remote.CommandResult{Stdout: "NONE\n"}, nil
				}
				if strings.Contains(norm, "systemctl show --all -p Id,LoadState,ActiveState,FragmentPath,UnitFileState,DropInPaths,NeedDaemonReload") {
					var unitName string
					switch {
					case strings.Contains(norm, "'"+tmrName+"'"):
						unitName = tmrName
					case strings.Contains(norm, "'"+svcName+"'"):
						unitName = svcName
					}
					st, ok := tc.units[unitName]
					if !ok {
						return remote.CommandResult{
							Stdout: "Id=" + unitName + "\nLoadState=not-found\nActiveState=inactive\nFragmentPath=\nUnitFileState=\nDropInPaths=\nNeedDaemonReload=no\n",
						}, nil
					}
					return remote.CommandResult{
						Stdout: "Id=" + unitName + "\nLoadState=loaded\nActiveState=" + st.active + "\nFragmentPath=" + st.fragmentPath + "\nUnitFileState=enabled\nDropInPaths=\nNeedDaemonReload=no\n",
					}, nil
				}
				return base(cmd)
			}}

			res, err := NewSystemdDriver(fake, nil).StartBackupExport(context.Background(), ref, req)
			var sawLaunch bool
			for _, c := range fake.allCmds() {
				if strings.Contains(c, "systemd-run --unit=") {
					sawLaunch = true
				}
			}
			if tc.wantErrContains != "" {
				if err == nil || !strings.Contains(err.Error(), tc.wantErrContains) {
					t.Fatalf("got err=%v (res=%+v), want error containing %q", err, res, tc.wantErrContains)
				}
				if sawLaunch {
					t.Fatalf("must not launch systemd-run on error %v", err)
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected err=%v", err)
			}
			if res.Status != tc.wantStatus || res.Reason != tc.wantReason {
				t.Fatalf("got status=%q reason=%q, want status=%q reason=%q", res.Status, res.Reason, tc.wantStatus, tc.wantReason)
			}
			if sawLaunch != tc.wantLaunch {
				t.Fatalf("sawLaunch=%v, want %v", sawLaunch, tc.wantLaunch)
			}
		})
	}
}

func TestStreamRemoteV4ConsumesPhysicalTarPadding(t *testing.T) {
	ref, req := sampleBackupFixture()
	fetchReq := BackupFetchRequest{
		AttemptID: req.AttemptID, RequestID: req.RequestID, Identity: req.Identity,
		ApprovalDigest: req.ApprovalDigest, ReleaseTask: req.ReleaseTask,
		Version: req.Version, Revision: req.Revision, RunAs: req.RunAs,
		ArchiveSHA: strings.Repeat("a", 64), MaxBytes: req.MaxBytes,
	}
	root, err := fetchReq.validate(ref)
	if err != nil {
		t.Fatal(err)
	}
	_, _, _, _, _, _, source, _, _ := backupAttemptPaths(root, req.AttemptID)
	var archive bytes.Buffer
	tw := tar.NewWriter(&archive)
	if err := tw.WriteHeader(&tar.Header{Name: "./marker.txt", Mode: 0600, Size: 4}); err != nil {
		t.Fatal(err)
	}
	if _, err := tw.Write([]byte("test")); err != nil {
		t.Fatal(err)
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	padded := append(append([]byte{}, archive.Bytes()...), make([]byte, 10240-archive.Len())...)
	bad := append([]byte{}, padded...)
	bad[len(bad)-512] = 1
	for _, idle := range []time.Duration{0, time.Second} {
		for _, tc := range []struct {
			name   string
			data   []byte
			code   int
			wantOK bool
		}{
			{"logical_end", archive.Bytes(), 0, true},
			{"gnu_record", padded, 0, true},
			{"nonzero_padding", bad, 0, false},
			{"partial_block", append(append([]byte{}, padded...), 0), 0, false},
			{"too_much_padding", append(append([]byte{}, padded...), make([]byte, 1<<20)...), 0, false},
			{"remote_nonzero_exit", padded, 2, false},
		} {
			t.Run(idle.String()+"/"+tc.name, func(t *testing.T) {
				fake := &fakeBackupExecutor{stream: func(_ context.Context, _ string, out, _ io.Writer) (int, error) {
					_, err := out.Write(tc.data)
					return tc.code, err
				}}
				var got bytes.Buffer
				ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
				defer cancel()
				err := NewSystemdDriver(fake, nil).StreamRemoteV4(ctx, ref, fetchReq, []backup.Entry{{Path: "marker.txt", Type: "file", Size: 4}}, source, idle, func(_ backup.Entry, r io.Reader) error {
					_, err := io.Copy(&got, r)
					return err
				})
				if (err == nil) != tc.wantOK {
					t.Fatalf("unexpected result: %v", err)
				}
				if tc.wantOK && got.String() != "test" {
					t.Fatalf("payload %q", got.String())
				}
			})
		}
	}
	t.Run("idle_during_padding", func(t *testing.T) {
		fake := &fakeBackupExecutor{stream: func(ctx context.Context, _ string, out, _ io.Writer) (int, error) {
			if _, err := out.Write(archive.Bytes()); err != nil {
				return 0, err
			}
			<-ctx.Done()
			return 0, ctx.Err()
		}}
		err := NewSystemdDriver(fake, nil).StreamRemoteV4(t.Context(), ref, fetchReq, []backup.Entry{{Path: "marker.txt", Type: "file", Size: 4}}, source, 50*time.Millisecond, func(_ backup.Entry, r io.Reader) error { _, err := io.Copy(io.Discard, r); return err })
		if err == nil {
			t.Fatal("stalled physical stream accepted")
		}
	})
}
