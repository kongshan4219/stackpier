//go:build windows

package certsync_test

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"golang.org/x/sys/windows"
)

func writeDirFiles(t *testing.T, dir string, files map[string][]byte) string {
	t.Helper()
	_ = os.RemoveAll(dir)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	for name, data := range files {
		mode := os.FileMode(0o600)
		if name == "fullchain.pem" || name == "cert.pem" || name == "chain.pem" {
			mode = 0o644
		}
		if err := os.WriteFile(filepath.Join(dir, name), data, mode); err != nil {
			t.Fatal(err)
		}
	}
	f, err := os.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	var i windows.ByHandleFileInformation
	if err := windows.GetFileInformationByHandle(windows.Handle(f.Fd()), &i); err != nil {
		t.Fatal(err)
	}
	return fmt.Sprintf("%x/%x/%x", i.VolumeSerialNumber, i.FileIndexHigh, i.FileIndexLow)
}
