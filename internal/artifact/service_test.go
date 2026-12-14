package artifact

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/kongshan4219/stackpier/internal/apperr"
	"github.com/kongshan4219/stackpier/internal/config"
	"github.com/kongshan4219/stackpier/internal/store"
)

type syncLogBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncLogBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncLogBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

func openTestService(t *testing.T, maxBytes int64) (*Service, string, *syncLogBuffer) {
	t.Helper()
	dir := t.TempDir()
	db, err := store.OpenM5Fixture(t.Context(), filepath.Join(dir, "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	var logs syncLogBuffer
	logger := slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug}))
	svc := NewService(db, dir, maxBytes)
	svc.SetLogger(logger)
	return svc, dir, &logs
}

func stageAndSave(t *testing.T, svc *Service, content, name, version, filename string) Artifact {
	t.Helper()
	p, err := svc.Stage(strings.NewReader(content))
	if err != nil {
		t.Fatalf("Stage failed: %v", err)
	}
	defer p.Discard()
	a, err := p.Save(t.Context(), name, version, filename)
	if err != nil {
		t.Fatalf("Save failed: %v", err)
	}
	return a
}

func assertDirEntries(t *testing.T, dir string, want int) []os.DirEntry {
	t.Helper()
	entries, err := os.ReadDir(filepath.Join(dir, "artifacts"))
	if err != nil {
		t.Fatalf("ReadDir failed: %v", err)
	}
	if len(entries) != want {
		names := make([]string, 0, len(entries))
		for _, e := range entries {
			names = append(names, e.Name())
		}
		t.Fatalf("artifacts dir entries = %v (len %d), want %d", names, len(entries), want)
	}
	return entries
}

func TestArtifactNewServiceMaxBytesFallback(t *testing.T) {
	for _, limit := range []int64{0, -1, -1024} {
		svc, _, _ := openTestService(t, limit)
		if svc.maxBytes != config.DefaultMaxArtifactSizeBytes {
			t.Fatalf("NewService(maxBytes=%d).maxBytes = %d, want %d", limit, svc.maxBytes, config.DefaultMaxArtifactSizeBytes)
		}
		a := stageAndSave(t, svc, "hello-world", "app", "v1", "app.bin")
		if a.SizeBytes != int64(len("hello-world")) {
			t.Fatalf("saved size = %d, want %d", a.SizeBytes, len("hello-world"))
		}
	}
}

func TestArtifactPendingSaveValidation(t *testing.T) {
	svc, dir, _ := openTestService(t, 1024)
	cases := []struct {
		label     string
		name      string
		version   string
		filename  string
		wantField string
	}{
		{"empty name", "", "v1", "app.bin", "name"},
		{"blank name", "   ", "v1", "app.bin", "name"},
		{"control name", "app\nname", "v1", "app.bin", "name"},
		{"empty version", "app", "", "app.bin", "version"},
		{"blank version", "app", "  ", "app.bin", "version"},
		{"control version", "app", "v1\x00", "app.bin", "version"},
		{"empty filename", "app", "v1", "", "filename"},
		{"blank filename", "app", "v1", "   ", "filename"},
		{"dot filename", "app", "v1", ".", "filename"},
		{"dotdot filename", "app", "v1", "..", "filename"},
		{"slash filename", "app", "v1", "sub/app.bin", "filename"},
		{"backslash filename", "app", "v1", `sub\app.bin`, "filename"},
		{"nul filename", "app", "v1", "app\x00.bin", "filename"},
		{"lf filename", "app", "v1", "app\n.bin", "filename"},
		{"cr filename", "app", "v1", "app\r.bin", "filename"},
		{"tab filename", "app", "v1", "app\t.bin", "filename"},
		{"del filename", "app", "v1", "app\x7f.bin", "filename"},
	}

	for _, tc := range cases {
		t.Run(tc.label, func(t *testing.T) {
			p, err := svc.Stage(strings.NewReader("payload"))
			if err != nil {
				t.Fatalf("Stage failed: %v", err)
			}
			_, err = p.Save(t.Context(), tc.name, tc.version, tc.filename)
			p.Discard()
			var appErr *apperr.AppError
			if !errors.As(err, &appErr) {
				t.Fatalf("Save(%q,%q,%q) err = %v, want *apperr.AppError", tc.name, tc.version, tc.filename, err)
			}
			if appErr.Status != http.StatusBadRequest || appErr.Code != apperr.CodeValidationError {
				t.Fatalf("err = (%d, %s), want (400, VALIDATION_ERROR)", appErr.Status, appErr.Code)
			}
			details, ok := appErr.Details.(map[string]string)
			if !ok || details["field"] != tc.wantField || details["reason"] == "" {
				t.Fatalf("details = %#v, want field=%q with non-empty reason", appErr.Details, tc.wantField)
			}
		})
	}

	items, err := svc.List(t.Context())
	if err != nil {
		t.Fatalf("List failed: %v", err)
	}
	if len(items) != 0 {
		t.Fatalf("items = %d, want 0", len(items))
	}
	assertDirEntries(t, dir, 0)
}

func TestArtifactPendingSaveReuseCleansTempFileAndDiscardIdempotent(t *testing.T) {
	svc, dir, logs := openTestService(t, 1024)

	first := stageAndSave(t, svc, "same-bytes", "app", "v1", "app.bin")
	assertDirEntries(t, dir, 1)

	// Stage and Save identical content WITHOUT calling Discard() first:
	// Pending.Save must clean up its own .tmp-* file when reusing the existing digest file.
	p, err := svc.Stage(strings.NewReader("same-bytes"))
	if err != nil {
		t.Fatalf("second Stage failed: %v", err)
	}
	second, err := p.Save(t.Context(), "app", "v2", "app.bin")
	if err != nil {
		t.Fatalf("second Save failed: %v", err)
	}
	if second.SHA256 != first.SHA256 {
		t.Fatalf("digest mismatch: %s vs %s", second.SHA256, first.SHA256)
	}

	entries := assertDirEntries(t, dir, 1)
	if entries[0].Name() != first.SHA256 {
		t.Fatalf("unexpected remaining file %q, want %q", entries[0].Name(), first.SHA256)
	}

	// Discard must be idempotent and must not log spurious errors after Save.
	p.Discard()
	p.Discard()
	if logs.String() != "" {
		t.Fatalf("unexpected logs after idempotent Discard: %s", logs.String())
	}
}

func TestArtifactTempCleanupFailureLoggedAndReclaimed(t *testing.T) {
	svc, dir, logs := openTestService(t, 16)

	var mu sync.Mutex
	failTempRemove := true
	svc.removeFile = func(path string) error {
		mu.Lock()
		shouldFail := failTempRemove && strings.HasPrefix(filepath.Base(path), ".tmp-")
		mu.Unlock()
		if shouldFail {
			return os.ErrPermission
		}
		return os.Remove(path)
	}

	// 1. Stage exceeds maxBytes and temp removal fails: original 413 error is preserved, warning is logged.
	_, err := svc.Stage(strings.NewReader(strings.Repeat("a", 17)))
	var appErr *apperr.AppError
	if !errors.As(err, &appErr) || appErr.Status != http.StatusRequestEntityTooLarge || appErr.Code != apperr.CodePayloadTooLarge {
		t.Fatalf("Stage oversize err = %v, want 413 PAYLOAD_TOO_LARGE", err)
	}
	if !strings.Contains(logs.String(), "stage_failed") {
		t.Fatalf("expected stage_failed warning log, got: %s", logs.String())
	}

	// 2. Discard fails to remove temp file: warning is logged.
	discarded, err := svc.Stage(strings.NewReader("short"))
	if err != nil {
		t.Fatalf("Stage failed: %v", err)
	}
	discarded.Discard()
	if !strings.Contains(logs.String(), "discard") {
		t.Fatalf("expected discard warning log, got: %s", logs.String())
	}

	// 3. Stage an active pending file that is still in flight; CleanupTempFiles must NOT remove it.
	active, err := svc.Stage(strings.NewReader("in-flight"))
	if err != nil {
		t.Fatalf("Stage active failed: %v", err)
	}

	// Currently 3 .tmp-* files exist on disk (2 leaked + 1 active).
	assertDirEntries(t, dir, 3)

	// Cleanup while removal still fails returns error and leaves files intact.
	if err := svc.CleanupTempFiles(t.Context()); err == nil {
		t.Fatal("CleanupTempFiles succeeded while removeFile failing, want error")
	}

	// Restore real file removal and run CleanupTempFiles:
	// the 2 leaked temp files must be reclaimed, while the active pending file remains untouched.
	mu.Lock()
	failTempRemove = false
	mu.Unlock()

	if err := svc.CleanupTempFiles(t.Context()); err != nil {
		t.Fatalf("CleanupTempFiles after recovery failed: %v", err)
	}
	entries := assertDirEntries(t, dir, 1)
	if entries[0].Name() != filepath.Base(active.path) {
		t.Fatalf("remaining entry = %q, want active temp file %q", entries[0].Name(), filepath.Base(active.path))
	}

	// Active pending can still be saved cleanly.
	saved, err := active.Save(t.Context(), "app", "v1", "active.bin")
	if err != nil {
		t.Fatalf("Save active after CleanupTempFiles failed: %v", err)
	}
	active.Discard()
	data, err := os.ReadFile(filepath.Join(dir, saved.StoragePath))
	if err != nil || string(data) != "in-flight" {
		t.Fatalf("saved content = %q, %v", data, err)
	}
}

func TestArtifactDeleteFileFailureRecoverable(t *testing.T) {
	svc, dir, logs := openTestService(t, 1024)

	a := stageAndSave(t, svc, "recoverable-payload", "app", "v1", "app.bin")
	targetPath := filepath.Join(dir, a.StoragePath)

	var mu sync.Mutex
	failRemove := true
	svc.removeFile = func(path string) error {
		mu.Lock()
		shouldFail := failRemove && path == targetPath
		mu.Unlock()
		if shouldFail {
			return os.ErrPermission
		}
		return os.Remove(path)
	}

	// First delete fails on disk unlink, but metadata deletion + pending delete record commit cleanly
	// so client does not receive 500 with already-deleted metadata.
	if err := svc.Delete(t.Context(), a.ID); err != nil {
		t.Fatalf("Delete when file removal deferred returned error: %v, want nil", err)
	}

	// Metadata must be gone (404).
	if _, err := svc.Get(t.Context(), a.ID); err == nil {
		t.Fatal("Get after Delete succeeded, want 404 NOT_FOUND")
	}
	// File is still on disk and digest is tracked in artifact_pending_deletes.
	if _, err := os.Stat(targetPath); err != nil {
		t.Fatalf("expected file to still exist before recovery, stat err = %v", err)
	}
	var pendingCount int
	if err := svc.db.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM artifact_pending_deletes WHERE sha256=?`, a.SHA256).Scan(&pendingCount); err != nil {
		t.Fatalf("query artifact_pending_deletes failed: %v", err)
	}
	if pendingCount != 1 {
		t.Fatalf("artifact_pending_deletes count = %d, want 1", pendingCount)
	}
	if !strings.Contains(logs.String(), a.SHA256) {
		t.Fatalf("expected warning log mentioning sha256 %s, got: %s", a.SHA256, logs.String())
	}

	// Cleanup while disk failure persists must return error and keep pending record.
	if err := svc.Cleanup(t.Context()); err == nil {
		t.Fatal("Cleanup while removeFile still fails returned nil, want error")
	}
	if _, err := os.Stat(targetPath); err != nil {
		t.Fatalf("file should still exist while removal fails: %v", err)
	}

	// After recovery, Cleanup reclaims the file and clears artifact_pending_deletes.
	mu.Lock()
	failRemove = false
	mu.Unlock()

	if err := svc.Cleanup(t.Context()); err != nil {
		t.Fatalf("Cleanup after recovery failed: %v", err)
	}
	if _, err := os.Stat(targetPath); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected file removed after Cleanup, stat err = %v", err)
	}
	if err := svc.db.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM artifact_pending_deletes`).Scan(&pendingCount); err != nil {
		t.Fatalf("query artifact_pending_deletes after recovery failed: %v", err)
	}
	if pendingCount != 0 {
		t.Fatalf("artifact_pending_deletes count after recovery = %d, want 0", pendingCount)
	}
	assertDirEntries(t, dir, 0)
}

func TestArtifactDeleteFailureReuploadProtectsFile(t *testing.T) {
	svc, dir, _ := openTestService(t, 1024)

	const payload = "reupload-protected-payload"
	a := stageAndSave(t, svc, payload, "app", "v1", "app.bin")
	targetPath := filepath.Join(dir, a.StoragePath)

	var mu sync.Mutex
	failRemove := true
	svc.removeFile = func(path string) error {
		mu.Lock()
		shouldFail := failRemove && path == targetPath
		mu.Unlock()
		if shouldFail {
			return os.ErrPermission
		}
		return os.Remove(path)
	}

	if err := svc.Delete(t.Context(), a.ID); err != nil {
		t.Fatalf("Delete(a) failed: %v", err)
	}

	// Re-upload identical content before pending delete is reclaimed.
	b := stageAndSave(t, svc, payload, "app", "v2", "app.bin")
	if b.SHA256 != a.SHA256 {
		t.Fatalf("digest mismatch: %s vs %s", b.SHA256, a.SHA256)
	}

	// Unblock file removal and run Cleanup: file must NOT be deleted because b references it.
	mu.Lock()
	failRemove = false
	mu.Unlock()

	if err := svc.Cleanup(t.Context()); err != nil {
		t.Fatalf("Cleanup after re-upload failed: %v", err)
	}
	content, err := os.ReadFile(targetPath)
	if err != nil || string(content) != payload {
		t.Fatalf("file lost or corrupted after re-upload + Cleanup: %q, %v", content, err)
	}

	// Defensive check: even if a stale pending delete row exists while b still references sha256,
	// ReclaimPendingDeletes must re-verify references under the single DB connection and keep the file.
	if _, err := svc.db.ExecContext(t.Context(), `INSERT OR REPLACE INTO artifact_pending_deletes (sha256, created_at) VALUES (?, '2026-12-01T10:00:00+08:00')`, b.SHA256); err != nil {
		t.Fatalf("insert stale pending delete failed: %v", err)
	}
	if err := svc.ReclaimPendingDeletes(t.Context()); err != nil {
		t.Fatalf("ReclaimPendingDeletes failed: %v", err)
	}
	content, err = os.ReadFile(targetPath)
	if err != nil || string(content) != payload {
		t.Fatalf("file wrongly deleted despite active reference: %q, %v", content, err)
	}
	var pendingCount int
	if err := svc.db.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM artifact_pending_deletes`).Scan(&pendingCount); err != nil {
		t.Fatalf("count pending deletes failed: %v", err)
	}
	if pendingCount != 0 {
		t.Fatalf("stale pending delete row was not cleared: count = %d", pendingCount)
	}

	// Deleting b finally removes the file.
	if err := svc.Delete(t.Context(), b.ID); err != nil {
		t.Fatalf("Delete(b) failed: %v", err)
	}
	assertDirEntries(t, dir, 0)
}

func TestArtifactDeleteFailureRecoveredBySubsequentDelete(t *testing.T) {
	svc, dir, _ := openTestService(t, 1024)

	a := stageAndSave(t, svc, "first-payload", "app-a", "v1", "a.bin")
	b := stageAndSave(t, svc, "second-payload", "app-b", "v1", "b.bin")
	pathA := filepath.Join(dir, a.StoragePath)

	var mu sync.Mutex
	failA := true
	svc.removeFile = func(path string) error {
		mu.Lock()
		shouldFail := failA && path == pathA
		mu.Unlock()
		if shouldFail {
			return os.ErrPermission
		}
		return os.Remove(path)
	}

	if err := svc.Delete(t.Context(), a.ID); err != nil {
		t.Fatalf("Delete(a) failed: %v", err)
	}
	assertDirEntries(t, dir, 2)

	// After the lock/permission clears, a subsequent Delete opportunistically reclaims pending deletes too.
	mu.Lock()
	failA = false
	mu.Unlock()

	if err := svc.Delete(t.Context(), b.ID); err != nil {
		t.Fatalf("Delete(b) failed: %v", err)
	}
	assertDirEntries(t, dir, 0)
	var pendingCount int
	if err := svc.db.QueryRowContext(context.Background(), `SELECT COUNT(*) FROM artifact_pending_deletes`).Scan(&pendingCount); err != nil {
		t.Fatalf("count pending deletes failed: %v", err)
	}
	if pendingCount != 0 {
		t.Fatalf("pending deletes after subsequent delete = %d, want 0", pendingCount)
	}
}

func TestArtifactPersistentPendingDeleteBoundsScanAndDeduplicatesWarn(t *testing.T) {
	svc, dir, logs := openTestService(t, 1024)

	stuck := stageAndSave(t, svc, "stuck-payload", "stuck", "v1", "stuck.bin")
	stuckPath := filepath.Join(dir, stuck.StoragePath)

	var mu sync.Mutex
	stuckAttempts := 0
	failStuck := true
	svc.removeFile = func(path string) error {
		mu.Lock()
		isStuck := path == stuckPath
		shouldFail := failStuck && isStuck
		if isStuck {
			stuckAttempts++
		}
		mu.Unlock()
		if shouldFail {
			return os.ErrPermission
		}
		return os.Remove(path)
	}

	if err := svc.Delete(t.Context(), stuck.ID); err != nil {
		t.Fatalf("Delete(stuck) failed: %v", err)
	}
	if got := strings.Count(logs.String(), "level=WARN"); got != 1 {
		t.Fatalf("warn count after initial delete failure = %d, want 1; logs:\n%s", got, logs.String())
	}

	// Subsequent Saves of unrelated artifacts must not scan pending deletes or repeat Warn logs.
	mu.Lock()
	attemptsBeforeSaves := stuckAttempts
	mu.Unlock()
	for i := 0; i < 3; i++ {
		_ = stageAndSave(t, svc, fmt.Sprintf("other-save-%d", i), "other", fmt.Sprintf("v%d", i), "other.bin")
	}
	mu.Lock()
	attemptsAfterSaves := stuckAttempts
	mu.Unlock()
	if attemptsAfterSaves != attemptsBeforeSaves {
		t.Fatalf("Save scanned unrelated pending delete %d times, want 0", attemptsAfterSaves-attemptsBeforeSaves)
	}

	// Repeated Delete / Cleanup calls while the same permission error persists must not spam Warn.
	extra := stageAndSave(t, svc, "extra-delete", "extra", "v1", "extra.bin")
	if err := svc.Delete(t.Context(), extra.ID); err != nil {
		t.Fatalf("Delete(extra) failed: %v", err)
	}
	if err := svc.Cleanup(t.Context()); err == nil {
		t.Fatal("Cleanup while permission error persists returned nil, want error")
	}
	if err := svc.Cleanup(t.Context()); err == nil {
		t.Fatal("second Cleanup while permission error persists returned nil, want error")
	}
	if got := strings.Count(logs.String(), "level=WARN"); got != 1 {
		t.Fatalf("warn count after repeated persistent failures = %d, want 1; logs:\n%s", got, logs.String())
	}

	// Recover the stuck file and verify Cleanup clears it cleanly.
	mu.Lock()
	failStuck = false
	mu.Unlock()
	if err := svc.Cleanup(t.Context()); err != nil {
		t.Fatalf("Cleanup after recovery failed: %v", err)
	}
	if _, err := os.Stat(stuckPath); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("stuck file should be removed after recovery, stat err = %v", err)
	}
}

func TestArtifactDeleteBoundedOpportunisticReclaimRotatesBacklog(t *testing.T) {
	svc, dir, _ := openTestService(t, 1024)

	const backlogTotal = 20
	stuckPaths := make(map[string]bool, backlogTotal)
	for i := 0; i < backlogTotal; i++ {
		a := stageAndSave(t, svc, fmt.Sprintf("backlog-%02d", i), "backlog", fmt.Sprintf("v%d", i), "b.bin")
		stuckPaths[filepath.Join(dir, a.StoragePath)] = true
	}

	// Seed 20 stuck pending delete rows and delete their metadata rows.
	var mu sync.Mutex
	failAllStuck := true
	recoverablePath := ""
	svc.removeFile = func(path string) error {
		mu.Lock()
		isStuck := stuckPaths[path]
		shouldFail := failAllStuck && isStuck && path != recoverablePath
		mu.Unlock()
		if shouldFail {
			return os.ErrPermission
		}
		return os.Remove(path)
	}
	items, err := svc.List(t.Context())
	if err != nil {
		t.Fatalf("List failed: %v", err)
	}
	for _, it := range items {
		if err := svc.Delete(t.Context(), it.ID); err != nil {
			t.Fatalf("Delete(%s) failed: %v", it.ID, err)
		}
	}

	// Single subsequent Delete must bound opportunistic backlog scans instead of scanning all 20.
	probe := stageAndSave(t, svc, "probe-bounded", "probe", "v1", "p.bin")
	probePath := filepath.Join(dir, probe.StoragePath)
	backlogScanCount := 0
	svc.removeFile = func(path string) error {
		mu.Lock()
		isStuck := stuckPaths[path]
		if isStuck {
			backlogScanCount++
		}
		shouldFail := failAllStuck && isStuck && path != recoverablePath
		mu.Unlock()
		if shouldFail {
			return os.ErrPermission
		}
		return os.Remove(path)
	}
	if err := svc.Delete(t.Context(), probe.ID); err != nil {
		t.Fatalf("Delete(probe) failed: %v", err)
	}
	if _, err := os.Stat(probePath); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("probe file should be removed immediately, stat err = %v", err)
	}
	if backlogScanCount >= backlogTotal {
		t.Fatalf("single Delete scanned %d backlog items (full table of %d); expected bounded batch", backlogScanCount, backlogTotal)
	}

	// Pick the last pending digest and make it recoverable; subsequent Deletes must eventually rotate to it.
	var lastSHA string
	if err := svc.db.QueryRowContext(t.Context(), `SELECT sha256 FROM artifact_pending_deletes ORDER BY created_at DESC, sha256 DESC LIMIT 1`).Scan(&lastSHA); err != nil {
		t.Fatalf("query last pending sha failed: %v", err)
	}
	mu.Lock()
	recoverablePath = filepath.Join(dir, lastSHA)
	mu.Unlock()
	for i := 0; i < 3; i++ {
		tmp := stageAndSave(t, svc, fmt.Sprintf("rotate-%d", i), "rot", fmt.Sprintf("v%d", i), "r.bin")
		if err := svc.Delete(t.Context(), tmp.ID); err != nil {
			t.Fatalf("Delete(rotate-%d) failed: %v", i, err)
		}
		if _, err := os.Stat(recoverablePath); errors.Is(err, os.ErrNotExist) {
			break
		}
	}
	if _, err := os.Stat(recoverablePath); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected bounded cursor rotation to reclaim last recoverable pending delete, stat err = %v", err)
	}
}
