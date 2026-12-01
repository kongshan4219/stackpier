package driver

import (
	"os"
	"os/exec"
	"path/filepath"
	"testing"
)

func TestRemotePathChecks(t *testing.T) {
	sh, err := exec.LookPath("sh")
	if err != nil {
		t.Skip("requires POSIX sh")
	}
	dir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dir, "managed", "workloads", "demo", "config"), 0755); err != nil {
		t.Fatal(err)
	}
	// Use synthetic ownership for the temporary fixture so this exercises the
	// remote shell without requiring root or changing real directory ownership.
	const run = `
stat() {
 case "$4" in
  "$PWD/managed") printf '%s\n' "$META" ;;
  *) printf '%s\n' 0:755 ;;
 esac
}
check_file "$PWD/managed/workloads/demo/config/file"
`
	check := func(meta string, wantSafe bool) {
		t.Helper()
		cmd := exec.Command(sh, "-c", pathChecks+run)
		cmd.Dir = dir
		cmd.Env = append(os.Environ(), "META="+meta)
		out, err := cmd.CombinedOutput()
		if (err == nil) != wantSafe {
			t.Fatalf("meta %s: err=%v, output=%s", meta, err, out)
		}
	}
	check("0:755", true)
	check("0:775", false)
	check("0:1777", false)
	check("1000:555", false)
	t.Run("intermediate symlink", func(t *testing.T) {
		config := filepath.Join(dir, "managed", "workloads", "demo", "config")
		if err := os.Remove(config); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(dir, config); err != nil {
			t.Skipf("cannot create directory symlink: %v", err)
		}
		check("0:755", false)
	})
}
