package driver

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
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
