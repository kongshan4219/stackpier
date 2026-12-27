package driver

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"strings"
	"testing"

	"github.com/kongshan4219/stackpier/internal/artifact"
	"github.com/kongshan4219/stackpier/internal/remote"
)

func sampleRestoreFixture(wlType, mode string) (WorkloadRef, RestoreExecutionRequest, []byte) {
	archive := []byte("restore-tar-gz-bytes")
	sum := sha256.Sum256(archive)
	archiveSHA := hex.EncodeToString(sum[:])
	digest := strings.Repeat("a", 64)
	scriptSHA := strings.Repeat("c", 64)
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
	req := RestoreExecutionRequest{
		RestoreID:        "22222222-2222-4222-8222-222222222222",
		BackupID:         "bk-1",
		Version:          100,
		Revision:         1,
		TaskID:           "task-1",
		ManifestDigest:   digest,
		ApprovalDigest:   digest,
		Identity:         ProjectIdentity{Server: "srv-1", ID: "wl-1", Slug: "demo", TemplateID: "tpl-1", Type: wlType},
		RestoreMode:      mode,
		RestoreScriptSHA: scriptSHA,
		RunAs:            "appuser",
		TimeoutSec:       120,
		MaxBytes:         1024 * 1024,
		MaxEntries:       100,
		ArchiveSHA:       archiveSHA,
		ArchiveSize:      int64(len(archive)),
	}
	if mode == "script" {
		req.Env = map[string]string{"DB_HOST": "127.0.0.1"}
	} else {
		req.ExtractSubdir = "imported-data"
		req.ApprovalDigest = ""
		req.RestoreScriptSHA = ""
	}
	return ref, req, archive
}

func makeRestoreFakeHandler(req RestoreExecutionRequest, receiptJSON string, launchExit int, targetExists bool) func(string) (remote.CommandResult, error) {
	identClean := req.Identity
	identClean.RestoreID, identClean.RestoreBackupID = "", ""
	identJSON, _ := json.Marshal(identClean)
	verJSON, _ := json.Marshal(RemoteVersion{ID: req.Identity.ID, Version: req.Version})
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
			case strings.Contains(cmd, "/state/release.json"),
				strings.Contains(cmd, "/state/restore.json"):
				return remote.CommandResult{Stdout: "NONE\n"}, nil
			case strings.Contains(cmd, "/state/identity.json"),
				strings.Contains(cmd, "/state/version.json"),
				strings.Contains(cmd, "/project/restore.sh"),
				strings.Contains(cmd, "/env.file"),
				strings.Contains(cmd, "/runner.sh"),
				strings.Contains(cmd, "/work/receipt.json"):
				if strings.Contains(cmd, "/work/receipt.json") && receiptJSON == "" {
					return remote.CommandResult{Stdout: "NONE\n"}, nil
				}
				return remote.CommandResult{Stdout: "FILE\n"}, nil
			case strings.Contains(cmd, "/project/"+req.ExtractSubdir) && req.ExtractSubdir != "":
				if targetExists {
					return remote.CommandResult{Stdout: "DIR\n"}, nil
				}
				return remote.CommandResult{Stdout: "NONE\n"}, nil
			case strings.Contains(cmd, "/state'\n"):
				return remote.CommandResult{Stdout: "DIR\n"}, nil
			default:
				return remote.CommandResult{Stdout: "NONE\n"}, nil
			}
		case strings.Contains(cmd, "cat -- ") && strings.Contains(cmd, "identity.json"):
			return remote.CommandResult{Stdout: string(identJSON)}, nil
		case strings.Contains(cmd, "cat -- ") && strings.Contains(cmd, "version.json"):
			return remote.CommandResult{Stdout: string(verJSON)}, nil
		case strings.Contains(cmd, "cat -- ") && strings.Contains(cmd, "receipt.json"):
			return remote.CommandResult{Stdout: receiptJSON}, nil
		case strings.Contains(cmd, "stat -c '%F|%h|%a'") && strings.Contains(cmd, "restore.sh"):
			return remote.CommandResult{Stdout: "regular file|1|755\n"}, nil
		case strings.Contains(cmd, "sha256sum -- ") && strings.Contains(cmd, "restore.sh"):
			return remote.CommandResult{Stdout: req.RestoreScriptSHA + "  restore.sh\n"}, nil
		case strings.Contains(cmd, "id -u") && strings.Contains(cmd, "id -g"):
			return remote.CommandResult{Stdout: "1000 1000\n"}, nil
		case strings.Contains(cmd, "systemd-run --unit="):
			return remote.CommandResult{ExitCode: launchExit}, nil
		case strings.Contains(cmd, "systemctl show --no-pager -p LoadState"):
			return remote.CommandResult{Stdout: "LoadState=loaded\nActiveState=inactive\nSubState=dead\nResult=success\n"}, nil
		default:
			return remote.CommandResult{ExitCode: 0}, nil
		}
	}
}

func TestRestorePublishInventory(t *testing.T) {
	for _, tc := range []struct {
		mode, before, after string
		reject              bool
	}{
		{"script", "", "FILE|restored|600|1", false},
		{"extract", "", "DIR|imported-data|700", false},
		{"script", "FILE|external|600|1", "FILE|external|600|1", true},
		{"extract", "", "DIR|imported-data|700\nFILE|external|600|1", true},
		{"script", "FILE|app|755|1", "FILE|app|777|1", true},
		{"script", "FILE|app|755|1", "", true},
	} {
		t.Run(tc.mode+"/"+tc.after, func(t *testing.T) {
			ref, req, _ := sampleRestoreFixture("binary", tc.mode)
			base := makeRestoreFakeHandler(req, `{"status":"restored"}`, 0, false)
			inventory := tc.before
			fake := &fakeBackupExecutor{handle: func(cmd string) (remote.CommandResult, error) {
				if strings.Contains(cmd, "base=$(basename") {
					out := inventory
					inventory = tc.after
					return remote.CommandResult{Stdout: out}, nil
				}
				return base(cmd)
			}}
			site := Site{Exists: true, Manifest: &RemoteVersion{Version: req.Version}}
			if strings.Contains(tc.before, "FILE|app") {
				site.Entries = []artifact.Entry{{Path: "app", Type: "file", Mode: 0755}}
			}
			req.Project = &site
			d := NewSystemdDriver(fake, nil)
			run := d.ExecuteRestoreScript
			if tc.mode == "extract" {
				run = d.ExecuteRestoreExtract
			}
			err := run(t.Context(), ref, req)
			if tc.reject {
				if err == nil {
					t.Fatal("accepted external change")
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			want := artifact.Entry{Path: "restored", Type: "file", Mode: 0600}
			if tc.mode == "extract" {
				want = artifact.Entry{Path: req.ExtractSubdir, Type: "directory", Mode: 0700}
			}
			r := systemdProjectRunner{}
			cmd := ProjectCommand{Op: "publish", Expected: &site}
			actual := Site{Entries: []artifact.Entry{want}}
			if err := r.checkSyncPreconditions(t.Context(), cmd, "", "", "", actual); err != nil {
				t.Fatal(err)
			}
			actual.Entries = append(actual.Entries, artifact.Entry{Path: "external", Type: "file"})
			if err := r.checkSyncPreconditions(t.Context(), cmd, "", "", "", actual); err == nil {
				t.Fatal("accepted late change")
			}
		})
	}
}

func TestRestoreExecutionRequestValidate(t *testing.T) {
	ref, req, _ := sampleRestoreFixture("binary", "script")
	if err := req.Validate(ref); err != nil {
		t.Fatalf("expected valid request, got %v", err)
	}
	cases := []struct {
		name string
		mut  func(*RestoreExecutionRequest)
	}{
		{"bad_id", func(r *RestoreExecutionRequest) { r.RestoreID = "bad" }},
		{"env_stackpier", func(r *RestoreExecutionRequest) { r.Env = map[string]string{"STACKPIER_X": "1"} }},
		{"env_ld", func(r *RestoreExecutionRequest) { r.Env = map[string]string{"LD_PRELOAD": "/x"} }},
		{"container_access_binary", func(r *RestoreExecutionRequest) { r.ContainerAccess = true }},
		{"extract_traversal", func(r *RestoreExecutionRequest) { r.RestoreMode = "extract"; r.ExtractSubdir = "../bad"; r.Env = nil }},
		{"extract_abs", func(r *RestoreExecutionRequest) { r.RestoreMode = "extract"; r.ExtractSubdir = "/abs"; r.Env = nil }},
		{"extract_empty", func(r *RestoreExecutionRequest) { r.RestoreMode = "extract"; r.ExtractSubdir = ""; r.Env = nil }},
	}
	for _, tc := range cases {
		_, r, _ := sampleRestoreFixture("binary", "script")
		tc.mut(&r)
		if err := r.Validate(ref); err == nil {
			t.Errorf("%s: expected error", tc.name)
		}
	}
}

func TestExecuteRestoreScriptDualIdentityAndCleanup(t *testing.T) {
	for _, tc := range []struct {
		name     string
		username string
		useSudo  bool
	}{
		{"root", "root", false},
		{"non_root_sudo", "deploy", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ref, req, archive := sampleRestoreFixture("binary", "script")
			ref.Target.Username = tc.username
			ref.Target.UseSudo = tc.useSudo
			fake := &fakeBackupExecutor{handle: makeRestoreFakeHandler(req, `{"status":"restored","reason":""}`, 0, false)}
			drv := NewSystemdDriver(fake, nil)

			if tc.useSudo {
				if err := drv.UploadRestoreArchive(context.Background(), ref, req, bytes.NewReader(archive)); err == nil {
					t.Fatal("non-root restore accepted")
				}
				return
			}
			if err := drv.UploadRestoreArchive(context.Background(), ref, req, bytes.NewReader(archive)); err != nil {
				t.Fatalf("UploadRestoreArchive failed: %v", err)
			}
			if err := drv.ExecuteRestoreScript(context.Background(), ref, req); err != nil {
				t.Fatalf("ExecuteRestoreScript failed: %v", err)
			}
			var sawLaunch, sawCleanup bool
			for _, c := range fake.allCmds() {
				if strings.Contains(c, "python3") {
					t.Fatalf("unexpected python3 invocation: %s", c)
				}
				if strings.Contains(c, "systemd-run") && strings.Contains(c, RestoreSystemdUnitName(req.RestoreID)) {
					sawLaunch = true
					if strings.Contains(c, "--collect") {
						t.Errorf("unexpected --collect in launch command: %s", c)
					}
					for _, want := range []string{"--property=User=", "--property=RuntimeMaxSec=120", "--property=KillMode=control-group", "--property=EnvironmentFile="} {
						if !strings.Contains(c, want) {
							t.Errorf("launch cmd missing %q: %s", want, c)
						}
					}
				}
				if strings.Contains(c, "systemctl reset-failed") && strings.Contains(c, "env.file") && strings.Contains(c, "rm -rf --") {
					sawCleanup = true
				}
			}
			if !sawLaunch || !sawCleanup {
				t.Fatalf("sawLaunch=%v sawCleanup=%v", sawLaunch, sawCleanup)
			}
		})
	}
}

func TestComposeRestoreFailureCleanupBoundary(t *testing.T) {
	ref, req, _ := sampleRestoreFixture("docker_compose", "script")
	req.ContainerAccess = true
	req.ComposeProject = "stackpier-demo"
	req.ComposeEndpoint = "unix:///var/run/docker.sock"

	fake := &fakeBackupExecutor{handle: makeRestoreFakeHandler(req, `{"status":"failed","reason":"restore_failed"}`, 0, false)}
	drv := NewSystemdDriver(fake, nil)

	if err := drv.ExecuteRestoreScript(context.Background(), ref, req); err == nil {
		t.Fatalf("expected restore failure")
	}

	var sawProjectCleanup bool
	for _, c := range fake.allCmds() {
		norm := strings.ReplaceAll(c, `'\''`, `'`)
		if strings.Contains(norm, "volume rm") || strings.Contains(norm, "down -v") || strings.Contains(norm, "rm -fv") || strings.Contains(norm, "rm -f -v") {
			t.Fatalf("FORBIDDEN volume deletion command detected: %s", norm)
		}
		if strings.Contains(norm, "label=com.docker.compose.project=stackpier-demo") &&
			strings.Contains(norm, "rm -f --") &&
			strings.Contains(norm, "network rm --") {
			sawProjectCleanup = true
		}
	}
	if !sawProjectCleanup {
		t.Fatalf("expected strict project-scoped container+network cleanup on Compose restore failure")
	}
}

func TestExecuteRestoreExtractSecurityAndRefusal(t *testing.T) {
	ref, req, _ := sampleRestoreFixture("binary", "extract")

	// Existing directory must be refused.
	fakeExists := &fakeBackupExecutor{handle: makeRestoreFakeHandler(req, "", 0, true)}
	if err := NewSystemdDriver(fakeExists, nil).ExecuteRestoreExtract(context.Background(), ref, req); err == nil {
		t.Fatalf("expected refusal when target subdir already exists")
	}

	// Valid extract applies 0700 to dirs, strips execute bits from files, chowns to run_user, no python.
	fakeOK := &fakeBackupExecutor{handle: makeRestoreFakeHandler(req, "", 0, false)}
	if err := NewSystemdDriver(fakeOK, nil).ExecuteRestoreExtract(context.Background(), ref, req); err != nil {
		t.Fatalf("ExecuteRestoreExtract failed: %v", err)
	}
	var sawModes, sawChown bool
	for _, c := range fakeOK.allCmds() {
		if strings.Contains(c, "python3") {
			t.Fatalf("unexpected python3 invocation: %s", c)
		}
		if strings.Contains(c, "chmod 0700") && strings.Contains(c, "chmod a-x,go-rwx") {
			sawModes = true
		}
		if strings.Contains(c, "chown -hR") {
			sawChown = true
		}
	}
	if !sawModes || !sawChown {
		t.Fatalf("extract security flags missing: sawModes=%v sawChown=%v", sawModes, sawChown)
	}
}
