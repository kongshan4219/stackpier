// Native Linux executable for live-backup.py. The manager may run on Windows.
package main

import (
	"os"
	"path/filepath"
)

func main() {
	out := os.Getenv("STACKPIER_BACKUP_DIR")
	if out == "" {
		os.Exit(1)
	}
	if err := os.WriteFile(filepath.Join(out, "marker.txt"), []byte(os.Getenv("CHECK_RELEASE")), 0600); err != nil {
		os.Exit(1)
	}
}
