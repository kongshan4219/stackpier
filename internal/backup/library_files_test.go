package backup

import (
	"os"
	"path/filepath"
	"testing"
)

func TestPrivateStoreIdentity(t *testing.T) {
	dir := t.TempDir()
	if err := os.Chmod(dir, 0700); err != nil {
		t.Fatal(err)
	}
	volume, err := inspectVolume(dir)
	if err != nil || volume.Free <= 0 || volume.Identity == "" || volume.Mount == "" || volume.Device == "" {
		t.Fatalf("unavailable volume %v %v", volume, err)
	}
	from := filepath.Join(dir, "new")
	to := filepath.Join(dir, "existing")
	if err = os.WriteFile(from, []byte("first"), 0600); err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(to, []byte("second"), 0600); err != nil {
		t.Fatal(err)
	}
	if err = movePrivate(from, to); err == nil {
		t.Fatal("overwrote existing data")
	}
	if err = os.Link(to, filepath.Join(dir, "alias")); err != nil {
		t.Skip("filesystem lacks hard links")
	}
	if f, err := openPrivate(dir, "existing"); err == nil {
		f.Close()
		t.Fatal("accepted hard link")
	}
}
