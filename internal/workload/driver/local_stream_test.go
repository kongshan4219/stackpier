package driver

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/kongshan4219/stackpier/internal/backup"
	"github.com/kongshan4219/stackpier/internal/remote"
)

func TestRenderSystemdEnvFileIncludesCacheDirOnlyWhenEnabled(t *testing.T) {
	noCache, err := renderSystemdEnvFile("/opt/p", "/opt/e", "", map[string]string{"FOO": "bar"})
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(noCache), "STACKPIER_BACKUP_CACHE_DIR") {
		t.Fatalf("unexpected cache env when disabled: %s", string(noCache))
	}
	withCache, err := renderSystemdEnvFile("/opt/p", "/opt/e", "", map[string]string{"FOO": "bar"}, "/data/stackpier-cache/wl-1/data")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(withCache), `STACKPIER_BACKUP_CACHE_DIR="/data/stackpier-cache/wl-1/data"`) {
		t.Fatalf("missing cache env: %s", string(withCache))
	}
}

func TestLocalStreamChallengeVerification(t *testing.T) {
	ch, err := GenerateLocalStreamChallenge()
	if err != nil || len(ch) != 64 {
		t.Fatalf("bad challenge: %q %v", ch, err)
	}
	dir := t.TempDir()
	probe := filepath.Join(dir, ".local-probe")
	if err := os.WriteFile(probe, []byte(ch+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := VerifyLocalChallengeFile(probe, ch); err != nil {
		t.Fatalf("expected valid challenge verification: %v", err)
	}
	if err := VerifyLocalChallengeFile(probe, strings.Repeat("0", 64)); err == nil {
		t.Fatal("expected mismatch error")
	}
	if err := VerifyLocalChallengeFile("relative/path", ch); err == nil {
		t.Fatal("expected relative path rejection")
	}
}

func TestBuildBackupRunnerScriptCacheContract(t *testing.T) {
	script := buildBackupRunnerScript(
		"/opt/stackpier/workloads/app/project",
		"/opt/stackpier/workloads/app/backup/a1/work",
		"/opt/stackpier/workloads/app/backup/a1/work/export",
		"/opt/stackpier/workloads/app/backup/a1/work/archive.tar.gz",
		"/opt/stackpier/workloads/app/backup/a1/work/receipt.json",
		1<<30,
		1000,
		"/data/stackpier-cache/wl-1/data",
		"/data/stackpier-cache/wl-1/.archive-lock",
	)
	for _, want := range []string{
		`CACHE_DATA_DIR='/data/stackpier-cache/wl-1/data'`,
		`CACHE_LOCK_FILE='/data/stackpier-cache/wl-1/.archive-lock'`,
		`SRC_DIR="$CACHE_DATA_DIR"`,
		`write_fail "cache_busy"`,
		`release_cache_lock`,
		`rm -rf -- "$EXPORT_DIR"`,
	} {
		if !strings.Contains(script, want) {
			t.Fatalf("runner script missing %q", want)
		}
	}
	if strings.Contains(script, `rm -rf -- "$CACHE_DATA_DIR"`) || strings.Contains(script, `rm -rf -- "$SRC_DIR"`) {
		t.Fatal("runner script must never delete persistent cache data")
	}
}

func TestBuildBackupRunnerScriptV4DashCompatible(t *testing.T) {
	script := buildBackupRunnerScriptV4(
		"/opt/stackpier/workloads/seaweed/project",
		"/opt/stackpier/workloads/seaweed/backup/a1/work",
		"/opt/stackpier/workloads/seaweed/backup/a1/work/export",
		"/opt/stackpier/workloads/seaweed/backup/a1/work/receipt.json",
		"a1",
		10<<30,
		100000,
		"/data/stackpier-cache/wl-1/data",
		"/data/stackpier-cache/wl-1/.archive-lock",
	)
	for _, bashism := range []string{"read -d", "read -r -d", "$'", "[[", "pipefail"} {
		if strings.Contains(script, bashism) {
			t.Fatalf("v4 runner script contains Bash-only construct %q", bashism)
		}
	}
	for _, want := range []string{
		"find . -mindepth 1 -print0",
		"LC_ALL=C sort -z",
		"xargs -0 -r /bin/sh -c",
		`write_fail "unsafe_entry"`,
		`write_fail "export_failed"`,
		`[ "${#sha}" -eq 64 ]`,
	} {
		if !strings.Contains(script, want) {
			t.Fatalf("v4 runner script missing POSIX construct %q", want)
		}
	}
}

type fakeLocalProbeExec struct {
	cmds []string
}

func (f *fakeLocalProbeExec) Exec(_ context.Context, _ remote.Target, cmd string) (remote.CommandResult, error) {
	norm := strings.ReplaceAll(cmd, `'\''`, `'`)
	f.cmds = append(f.cmds, norm)
	switch {
	case strings.Contains(norm, "echo LINK"):
		return remote.CommandResult{Stdout: "NONE\n"}, nil
	case strings.Contains(norm, "stat -c '%d:%i'"):
		return remote.CommandResult{Stdout: "42:9001\n"}, nil
	default:
		return remote.CommandResult{ExitCode: 0}, nil
	}
}

func (f *fakeLocalProbeExec) FetchHostKey(_ context.Context, _ remote.Target) (string, error) {
	return "fp-1", nil
}

func TestLocalStreamNonRootProbeAndReadOnlyFIFO(t *testing.T) {
	// 1. Command builders must enforce 0600 chown for non-root and never mutate sourceDir/cacheDir.
	probeNonRoot := buildLocalProbeStatCmd("/opt/stackpier/workloads/app/backup/a1/.local-probe", 999, 998)
	if !strings.Contains(probeNonRoot, "chown 999:998") || !strings.Contains(probeNonRoot, "chmod 0600") {
		t.Fatalf("unexpected non-root probe cmd: %s", probeNonRoot)
	}
	if strings.Contains(probeNonRoot, "0644") || strings.Contains(probeNonRoot, "0755") {
		t.Fatalf("probe cmd must not be world-readable: %s", probeNonRoot)
	}
	probeRoot := buildLocalProbeStatCmd("/opt/stackpier/workloads/app/backup/a1/.local-probe", 0, 0)
	if strings.Contains(probeRoot, "chown") {
		t.Fatalf("root probe cmd should not chown: %s", probeRoot)
	}

	fifoCreate := buildLocalFIFOCreateCmd("/opt/stackpier/workloads/app/backup/a1/.local-stream.fifo", 999, 998)
	for _, want := range []string{"mkfifo -m 0600", "chown 999:998", "stat -c '%d:%i'"} {
		if !strings.Contains(fifoCreate, want) {
			t.Fatalf("fifo create cmd missing %q: %s", want, fifoCreate)
		}
	}
	if strings.Contains(fifoCreate, "0644") || strings.Contains(fifoCreate, "0666") || strings.Contains(fifoCreate, "0755") {
		t.Fatalf("fifo create cmd must not be world-accessible: %s", fifoCreate)
	}

	fifoWrite := buildLocalFIFOWriteCmd("/data/cache/wl-1/data", "/opt/stackpier/workloads/app/backup/a1/.local-stream.fifo")
	for _, forbidden := range []string{"chmod", "chgrp", "chown", "setfacl"} {
		if strings.Contains(fifoWrite, forbidden) {
			t.Fatalf("fifo write cmd must be strictly read-only, found %q: %s", forbidden, fifoWrite)
		}
	}
	if !strings.Contains(fifoWrite, "tar -cf - -C ") || !strings.Contains(fifoWrite, ".local-stream.fifo") {
		t.Fatalf("unexpected fifo write cmd: %s", fifoWrite)
	}

	// 2. StreamLocalV4 must write .local-probe into attemptDir (not workDir), chown to
	//    non-root control-plane UID:GID, and NOT create FIFO or touch sourceDir if challenge fails.
	prevIDs := localProcessIDs
	localProcessIDs = func() (int, int) { return 999, 998 }
	t.Cleanup(func() { localProcessIDs = prevIDs })

	fake := &fakeLocalProbeExec{}
	d := NewSystemdDriver(fake, nil)
	attemptID := "11111111-1111-4111-8111-111111111111"
	sum := sha256.Sum256([]byte("manifest"))
	req := BackupFetchRequest{
		AttemptID:      attemptID,
		RequestID:      "22222222-2222-4222-8222-222222222222",
		Identity:       ProjectIdentity{Server: "s1", ID: "w1", Slug: "seaweed", Type: "docker_compose", TemplateID: "t1"},
		ApprovalDigest: hex.EncodeToString(sum[:]),
		ReleaseTask:    "rel-1",
		Version:        1,
		Revision:       1,
		RunAs:          "root",
		ArchiveSHA:     hex.EncodeToString(sum[:]),
		ArchiveSize:    16,
		MaxBytes:       1 << 20,
		CacheRoot:      "/data/cache",
		WorkloadID:     "wl-1",
	}
	ref := WorkloadRef{
		Target:      remote.Target{ServerID: "s1", Host: "127.0.0.1", Port: 22, Username: "root", HostKeyFingerprint: "fp-1"},
		ManagedRoot: "/opt/stackpier",
		Slug:        "seaweed",
	}
	err := d.StreamLocalV4(t.Context(), ref, req, []backup.Entry{{Path: "blob.bin", Type: "file", Size: 4}}, "/data/cache/wl-1/data", nil)
	if err == nil {
		t.Fatal("expected challenge failure in mock environment")
	}
	joined := strings.Join(fake.cmds, "\n")
	if !strings.Contains(joined, "/backup/"+attemptID+"/.local-probe") {
		t.Fatalf("probe must live in attemptDir, got cmds:\n%s", joined)
	}
	if strings.Contains(joined, "/backup/"+attemptID+"/work/.local-probe") {
		t.Fatalf("probe must NOT live in 0700 workDir, got cmds:\n%s", joined)
	}
	if !strings.Contains(joined, "chown 999:998") {
		t.Fatalf("expected chown 999:998 on probe file, got cmds:\n%s", joined)
	}
	for _, forbidden := range []string{"mkfifo", ".local-stream.fifo", "setfacl", "chgrp"} {
		if strings.Contains(joined, forbidden) {
			t.Fatalf("must NOT run %q when challenge verification fails:\n%s", forbidden, joined)
		}
	}
}
