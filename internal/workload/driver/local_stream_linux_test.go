//go:build linux

package driver

import (
	"bytes"
	"context"
	"errors"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/kongshan4219/stackpier/internal/backup"
	"github.com/kongshan4219/stackpier/internal/remote"
)

type localShExec struct {
	failTar bool
}

func (e *localShExec) Exec(ctx context.Context, _ remote.Target, cmd string) (remote.CommandResult, error) {
	if e.failTar && strings.Contains(cmd, "tar -cf - -C ") {
		return remote.CommandResult{ExitCode: 1, Stderr: "simulated writer failure"}, nil
	}
	c := exec.CommandContext(ctx, "/bin/sh", "-c", cmd)
	var stdout, stderr bytes.Buffer
	c.Stdout = &stdout
	c.Stderr = &stderr
	err := c.Run()
	code := 0
	if err != nil {
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) {
			code = exitErr.ExitCode()
			err = nil
		}
	}
	return remote.CommandResult{Stdout: stdout.String(), Stderr: stderr.String(), ExitCode: code}, err
}

func (e *localShExec) FetchHostKey(_ context.Context, _ remote.Target) (string, error) {
	return "fp-local", nil
}

func snapshotModes(t *testing.T, root string) map[string]fs.FileMode {
	t.Helper()
	modes := map[string]fs.FileMode{}
	err := filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if p == root {
			return nil
		}
		fi, err := os.Lstat(p)
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(root, p)
		if err != nil {
			return err
		}
		modes[filepath.ToSlash(rel)] = fi.Mode().Perm()
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return modes
}

func TestWaitForLocalFIFOOpenWriterFinishesFirst(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	openCh := make(chan fifoOpenResult)
	writerCh := make(chan error)
	type result struct {
		opened  fifoOpenResult
		pending <-chan error
		err     error
	}
	done := make(chan result, 1)
	go func() {
		opened, pending, err := waitForLocalFIFOOpen(ctx, openCh, writerCh)
		done <- result{opened, pending, err}
	}()
	// The unbuffered send ensures writer success is observed before open.
	select {
	case writerCh <- nil:
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	f, err := os.CreateTemp(t.TempDir(), "reader")
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	select {
	case openCh <- fifoOpenResult{file: f}:
	case early := <-done:
		t.Fatalf("writer success discarded the reader: %+v", early)
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	select {
	case got := <-done:
		if got.err != nil || got.pending != nil || got.opened.file != f {
			t.Fatalf("unexpected open result: %+v", got)
		}
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
}

func TestStreamLocalViaFIFOPreservesModesAndAvoidsDeadlock(t *testing.T) {
	tmp := t.TempDir()
	attemptDir := filepath.Join(tmp, "attempt")
	cacheDataDir := filepath.Join(tmp, "cache", "data")
	subDir := filepath.Join(cacheDataDir, "思源笔记 测试")
	if err := os.MkdirAll(attemptDir, 0o711); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(subDir, 0o700); err != nil {
		t.Fatal(err)
	}
	// Explicitly chmod because umask may restrict mkdir mode.
	if err := os.Chmod(subDir, 0o700); err != nil {
		t.Fatal(err)
	}
	files := map[string]string{
		"secret.bin":        "alpha-secret-content",
		"思源笔记 测试/数据 文件.bin": "chinese-space-content",
	}
	entries := []backup.Entry{
		{Path: "思源笔记 测试", Type: "directory", Mode: 0o700},
	}
	for rel, content := range files {
		full := filepath.Join(cacheDataDir, filepath.FromSlash(rel))
		if err := os.WriteFile(full, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(full, 0o600); err != nil {
			t.Fatal(err)
		}
		entries = append(entries, backup.Entry{Path: rel, Type: "file", Size: int64(len(content)), Mode: 0o600})
	}

	beforeModes := snapshotModes(t, cacheDataDir)
	d := NewSystemdDriver(&localShExec{}, nil)
	r, err := d.newBackupRunner(WorkloadRef{Target: remote.Target{ServerID: "s1", Host: "127.0.0.1", Port: 22, Username: "root", HostKeyFingerprint: "fp-local"}})
	if err != nil {
		t.Fatal(err)
	}
	uid, gid := os.Geteuid(), os.Getegid()

	for run := 1; run <= 2; run++ {
		gotFiles := map[string]string{}
		gotModes := map[string]uint32{}
		err := streamLocalViaFIFO(t.Context(), r, attemptDir, cacheDataDir, uid, gid, entries, func(e backup.Entry, rd io.Reader) error {
			gotModes[e.Path] = e.Mode
			if e.Type == "file" {
				raw, err := io.ReadAll(rd)
				if err != nil {
					return err
				}
				gotFiles[e.Path] = string(raw)
			}
			return nil
		})
		if err != nil {
			t.Fatalf("run %d streamLocalViaFIFO failed: %v", run, err)
		}
		if !reflect.DeepEqual(gotFiles, files) {
			t.Fatalf("run %d content mismatch: got=%v want=%v", run, gotFiles, files)
		}
		if gotModes["secret.bin"] != 0o600 || gotModes["思源笔记 测试/数据 文件.bin"] != 0o600 || gotModes["思源笔记 测试"] != 0o700 {
			t.Fatalf("run %d unexpected modes: %v", run, gotModes)
		}
		afterModes := snapshotModes(t, cacheDataDir)
		if !reflect.DeepEqual(afterModes, beforeModes) {
			t.Fatalf("run %d drifted cache modes: before=%v after=%v", run, beforeModes, afterModes)
		}
		if _, statErr := os.Lstat(filepath.Join(attemptDir, ".local-stream.fifo")); !os.IsNotExist(statErr) {
			t.Fatalf("run %d left FIFO behind: %v", run, statErr)
		}
	}

	// Writer failure before opening FIFO must unblock reader without deadlock and clean up FIFO.
	failDriver := NewSystemdDriver(&localShExec{failTar: true}, nil)
	failRunner, err := failDriver.newBackupRunner(WorkloadRef{Target: remote.Target{ServerID: "s1", Host: "127.0.0.1", Port: 22, Username: "root", HostKeyFingerprint: "fp-local"}})
	if err != nil {
		t.Fatal(err)
	}
	failCtx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	if err := streamLocalViaFIFO(failCtx, failRunner, attemptDir, cacheDataDir, uid, gid, entries, func(backup.Entry, io.Reader) error { return nil }); err == nil {
		t.Fatal("expected writer failure error")
	}
	if _, statErr := os.Lstat(filepath.Join(attemptDir, ".local-stream.fifo")); !os.IsNotExist(statErr) {
		t.Fatalf("failed run left FIFO behind: %v", statErr)
	}
}
