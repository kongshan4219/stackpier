//go:build linux

package driver

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/kongshan4219/stackpier/internal/remote"
)

type realSystemdExec struct{}

func (realSystemdExec) Exec(ctx context.Context, _ remote.Target, cmd string) (remote.CommandResult, error) {
	c := exec.CommandContext(ctx, "/bin/sh", "-c", cmd)
	c.Env = append(os.Environ(), "LC_ALL=C")
	var stdout, stderr bytes.Buffer
	c.Stdout = &stdout
	c.Stderr = &stderr
	err := c.Run()
	exitCode := 0
	if err != nil {
		var ee *exec.ExitError
		if errors.As(err, &ee) {
			exitCode = ee.ExitCode()
		} else {
			return remote.CommandResult{}, err
		}
	}
	return remote.CommandResult{
		Stdout:   stdout.String(),
		Stderr:   stderr.String(),
		ExitCode: exitCode,
	}, nil
}

func (realSystemdExec) FetchHostKey(context.Context, remote.Target) (string, error) {
	return "", nil
}

func randomHexBytes(t *testing.T, n int) string {
	t.Helper()
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		t.Fatal(err)
	}
	return hex.EncodeToString(b)
}

func TestBackupPreflightRealSystemd(t *testing.T) {
	if _, err := os.Stat("/run/systemd/system"); err != nil {
		t.Skip("real systemd runtime (/run/systemd/system) unavailable")
	}
	if _, err := exec.LookPath("systemctl"); err != nil {
		t.Skip("systemctl not found in PATH")
	}
	sleepPath, err := exec.LookPath("sleep")
	if err != nil {
		t.Skip("sleep not found in PATH")
	}

	needSudo := os.Geteuid() != 0
	if needSudo {
		check := exec.CommandContext(t.Context(), "sudo", "-n", "true")
		if err := check.Run(); err != nil {
			t.Skip("non-root without passwordless sudo -n")
		}
	}

	ctx := t.Context()
	ex := realSystemdExec{}
	drv := NewSystemdDriver(ex, nil)
	r := &systemdProjectRunner{
		d:        &drv.remoteDriver,
		needSudo: needSudo,
	}

	suffix := fmt.Sprintf("%d-%s", os.Getpid(), randomHexBytes(t, 4))
	slug := "bkreg-" + suffix
	badSlug := "bkbad-" + suffix

	svcName := ManagedUnitName(slug)
	svcPath := ManagedUnitPath(slug)
	tmrName := ManagedTimerUnitName(slug)
	tmrPath := ManagedTimerUnitPath(slug)
	badSvcName := ManagedUnitName(badSlug)
	badSvcPath := filepath.Join("/run/systemd/system", badSvcName)

	t.Cleanup(func() {
		cleanupCtx := context.Background()
		script := fmt.Sprintf(
			"systemctl stop -- %s %s %s >/dev/null 2>&1 || true; "+
				"systemctl reset-failed -- %s %s %s >/dev/null 2>&1 || true; "+
				"rm -f -- %s %s %s; "+
				"systemctl daemon-reload >/dev/null 2>&1 || true",
			ShellQuote(tmrName), ShellQuote(svcName), ShellQuote(badSvcName),
			ShellQuote(tmrName), ShellQuote(svcName), ShellQuote(badSvcName),
			ShellQuote(tmrPath), ShellQuote(svcPath), ShellQuote(badSvcPath),
		)
		_, _ = r.execPrivSh(cleanupCtx, script)
	})

	svcUnit := fmt.Sprintf("[Unit]\nDescription=StackPier backup preflight test %s\n\n[Service]\nType=simple\nExecStart=%s 300\n", slug, sleepPath)
	tmrUnit := fmt.Sprintf("[Unit]\nDescription=StackPier backup preflight timer test %s\n\n[Timer]\nOnActiveSec=1h\nUnit=%s\n", slug, svcName)
	badSvcUnit := fmt.Sprintf("[Unit]\nDescription=StackPier backup preflight mismatch test %s\n\n[Service]\nType=simple\nExecStart=%s 300\n", badSlug, sleepPath)

	writeUnit := func(unitPath, content string) {
		t.Helper()
		script := fmt.Sprintf("cat > %s <<'EOF'\n%sEOF\nchmod 0644 -- %s", ShellQuote(unitPath), content, ShellQuote(unitPath))
		res, err := r.execPrivSh(ctx, script)
		if err != nil || res.ExitCode != 0 {
			t.Fatalf("write unit %s failed: exit=%d stderr=%q err=%v", unitPath, res.ExitCode, res.Stderr, err)
		}
	}

	writeUnit(svcPath, svcUnit)
	writeUnit(tmrPath, tmrUnit)
	writeUnit(badSvcPath, badSvcUnit)

	if res, err := r.execPrivSh(ctx, "systemctl daemon-reload"); err != nil || res.ExitCode != 0 {
		t.Fatalf("systemctl daemon-reload failed: exit=%d stderr=%q err=%v", res.ExitCode, res.Stderr, err)
	}

	root := t.TempDir()
	stateDir := filepath.Join(root, "state")
	projectDir := filepath.Join(root, "project")
	if err := os.MkdirAll(stateDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(projectDir, 0o755); err != nil {
		t.Fatal(err)
	}

	scriptBytes := []byte("#!/bin/sh\nexit 0\n")
	scriptSum := sha256.Sum256(scriptBytes)
	scriptSHA := hex.EncodeToString(scriptSum[:])
	if err := os.WriteFile(filepath.Join(projectDir, backupScriptFilename), scriptBytes, 0o755); err != nil {
		t.Fatal(err)
	}

	makeReq := func(wlSlug, wlType string, requiresRunning bool) BackupExportRequest {
		rel := &Release{ID: "wl-test", Task: "rel-task-1", Version: 1, Revision: 1}
		relJSON, _ := json.Marshal(rel)
		verJSON, _ := json.Marshal(RemoteVersion{ID: "wl-test", Version: 1})
		if err := os.WriteFile(filepath.Join(stateDir, "release.json"), relJSON, 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(stateDir, "version.json"), verJSON, 0o600); err != nil {
			t.Fatal(err)
		}
		return BackupExportRequest{
			AttemptID:       "11111111-1111-4111-8111-111111111111",
			RequestID:       "req-real-1",
			Identity:        ProjectIdentity{Server: "srv-local", ID: "wl-test", Slug: wlSlug, TemplateID: "tpl-1", Type: wlType},
			ApprovalDigest:  strings.Repeat("a", 64),
			ReleaseTask:     "rel-task-1",
			Release:         rel,
			EnvSHA:          strings.Repeat("a", 64),
			Version:         1,
			Revision:        1,
			BackupScriptSHA: scriptSHA,
			RunAs:           "root",
			RequiresRunning: requiresRunning,
			TimeoutSec:      60,
			MaxBytes:        1024,
			MaxEntries:      10,
		}
	}

	mustSystemctl := func(args ...string) {
		t.Helper()
		quoted := make([]string, 0, len(args)+1)
		quoted = append(quoted, "systemctl")
		for _, a := range args {
			quoted = append(quoted, ShellQuote(a))
		}
		res, err := r.execPrivSh(ctx, strings.Join(quoted, " "))
		if err != nil || res.ExitCode != 0 {
			t.Fatalf("systemctl %v failed: exit=%d stderr=%q err=%v", args, res.ExitCode, res.Stderr, err)
		}
	}

	t.Run("service_running_passes_preflight", func(t *testing.T) {
		mustSystemctl("start", "--", svcName)
		reason, err := r.backupPreflight(ctx, root, makeReq(slug, "systemd_service", true))
		if err != nil || reason != "" {
			t.Fatalf("got reason=%q err=%v, want empty reason and nil err", reason, err)
		}
	})

	t.Run("service_stopped_returns_workload_not_running", func(t *testing.T) {
		mustSystemctl("stop", "--", svcName)
		reason, err := r.backupPreflight(ctx, root, makeReq(slug, "systemd_service", true))
		if err != nil || reason != "workload_not_running" {
			t.Fatalf("got reason=%q err=%v, want workload_not_running", reason, err)
		}
	})

	t.Run("timer_running_and_stopped_with_requires_running", func(t *testing.T) {
		mustSystemctl("stop", "--", svcName)
		mustSystemctl("start", "--", tmrName)
		reason, err := r.backupPreflight(ctx, root, makeReq(slug, "systemd_timer", true))
		if err != nil || reason != "" {
			t.Fatalf("active timer: got reason=%q err=%v, want empty reason and nil err", reason, err)
		}

		mustSystemctl("stop", "--", tmrName)
		reason, err = r.backupPreflight(ctx, root, makeReq(slug, "systemd_timer", true))
		if err != nil || reason != "workload_not_running" {
			t.Fatalf("stopped timer: got reason=%q err=%v, want workload_not_running", reason, err)
		}
	})

	t.Run("timer_mutual_exclusion", func(t *testing.T) {
		mustSystemctl("start", "--", svcName)
		reason, err := r.backupPreflight(ctx, root, makeReq(slug, "systemd_timer", false))
		if err != nil || reason != "timer_running" {
			t.Fatalf("service running: got reason=%q err=%v, want timer_running", reason, err)
		}

		mustSystemctl("stop", "--", svcName)
		reason, err = r.backupPreflight(ctx, root, makeReq(slug, "systemd_timer", false))
		if err != nil || reason != "" {
			t.Fatalf("service stopped: got reason=%q err=%v, want empty reason and nil err", reason, err)
		}
	})

	t.Run("fragment_path_mismatch_returns_unit_identity", func(t *testing.T) {
		mustSystemctl("start", "--", badSvcName)
		reason, err := r.backupPreflight(ctx, root, makeReq(badSlug, "systemd_service", true))
		var refused *projectRefused
		if !errors.As(err, &refused) || refused.reason != "unit_identity" {
			t.Fatalf("got reason=%q err=%v, want *projectRefused{reason: unit_identity}", reason, err)
		}
	})
}
