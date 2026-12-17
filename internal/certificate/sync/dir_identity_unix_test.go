//go:build !windows

package certsync_test

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"golang.org/x/sys/unix"
)

func writeDirFiles(t *testing.T, dir string, files map[string][]byte) string {
	t.Helper()
	_ = os.RemoveAll(dir)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	_ = os.Chmod(dir, 0o700)
	for name, data := range files {
		mode := os.FileMode(0o600)
		if name == "fullchain.pem" || name == "cert.pem" || name == "chain.pem" {
			mode = 0o644
		}
		p := filepath.Join(dir, name)
		if err := os.WriteFile(p, data, mode); err != nil {
			t.Fatal(err)
		}
		_ = os.Chmod(p, mode)
	}
	f, err := os.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	var st unix.Stat_t
	if err := unix.Fstat(int(f.Fd()), &st); err != nil {
		t.Fatal(err)
	}
	return fmt.Sprintf("%x/%x", st.Dev, st.Ino)
}
