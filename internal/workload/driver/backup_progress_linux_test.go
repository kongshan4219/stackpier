//go:build linux

package driver

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func TestBackupProgressProbeNoFollow(t *testing.T) {
	dir := t.TempDir()
	if err := os.Chmod(dir, 0700); err != nil {
		t.Fatal(err)
	}
	owner, err := exec.Command("id", "-un").Output()
	if err != nil {
		t.Fatal(err)
	}
	run := func() (string, *int64) {
		b, err := exec.Command("/bin/sh", "-c", backupProgressProbe(dir, strings.TrimSpace(string(owner)))).CombinedOutput()
		if err != nil {
			t.Fatalf("%s %v", b, err)
		}
		return parseBackupProgress(string(b), 1024)
	}
	if p, _ := run(); p != "" {
		t.Fatal(p)
	}
	if err := os.WriteFile(filepath.Join(dir, "progress.script"), nil, 0600); err != nil {
		t.Fatal(err)
	}
	if p, _ := run(); p != "remote_script" {
		t.Fatal(p)
	}
	if err := os.Symlink("progress.script", filepath.Join(dir, "progress.digest")); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "progress.compress"), nil, 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "archive.tar.gz.part"), []byte("12345"), 0600); err != nil {
		t.Fatal(err)
	}
	if p, n := run(); p != "remote_compress" || n == nil || *n != 5 {
		t.Fatalf("%s %v", p, n)
	}
	if err := os.Remove(filepath.Join(dir, "archive.tar.gz.part")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("/etc/passwd", filepath.Join(dir, "archive.tar.gz.part")); err != nil {
		t.Fatal(err)
	}
	if p, n := run(); p != "remote_compress" || n != nil {
		t.Fatalf("%s %v", p, n)
	}
}

func TestBackupRunnerWritesProgressAndSeals(t *testing.T) {
	root := t.TempDir()
	project := filepath.Join(root, "project")
	work := filepath.Join(root, "work")
	export := filepath.Join(work, "export")
	for _, dir := range []string{project, work, export} {
		if err := os.Mkdir(dir, 0700); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(project, "backup.sh"), []byte("#!/bin/sh\nprintf hello > "+ShellQuote(filepath.Join(export, "data"))+"\n"), 0700); err != nil {
		t.Fatal(err)
	}
	archive, receipt := filepath.Join(work, "archive.tar.gz"), filepath.Join(work, "receipt.json")
	runner := buildBackupRunnerScript(project, work, export, archive, receipt, 1<<20, 100)
	cmd := exec.Command("/bin/sh", "-c", runner)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("%s %v", out, err)
	}
	for _, phase := range []string{"script", "validate", "compress", "digest"} {
		st, err := os.Stat(filepath.Join(work, "progress."+phase))
		if err != nil || st.Mode().Perm() != 0600 || st.Size() != 0 {
			t.Fatalf("phase %s %v", phase, err)
		}
	}
	data, err := os.ReadFile(receipt)
	if err != nil || !strings.Contains(string(data), `"status":"sealed"`) {
		t.Fatalf("%s %v", data, err)
	}
	if _, err := os.Stat(archive); err != nil {
		t.Fatal(err)
	}
}
