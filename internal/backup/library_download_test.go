package backup

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
)

func TestLibraryDownloadSingleFileRawAndSpecialNames(t *testing.T) {
	ctx := t.Context()
	db, cfg := libraryFixture(t)
	l, err := OpenLibrary(ctx, db, cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()

	cases := []struct {
		name     string
		relPath  string
		wantName string
		content  []byte
	}{
		{
			name:     "sql file",
			relPath:  "dump.sql",
			wantName: "dump.sql",
			content:  []byte("CREATE TABLE t(id INT);\nINSERT INTO t VALUES (1);\n"),
		},
		{
			name:     "already compressed tar.gz not double compressed",
			relPath:  "nested/data.tar.gz",
			wantName: "data.tar.gz",
			content:  []byte{0x1f, 0x8b, 0x08, 0x00, 0x01, 0x02, 0x03, 0x04},
		},
		{
			name:     "chinese and spaces filename",
			relPath:  "导出/生产 备份 \"2026\".7z",
			wantName: `生产 备份 "2026".7z`,
			content:  []byte("7z\xbc\xaf\x27\x1craw-payload-bytes"),
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			sum := sha256.Sum256(tc.content)
			wantSHA := hex.EncodeToString(sum[:])
			entry := Entry{
				Type:   "file",
				Path:   tc.relPath,
				Size:   int64(len(tc.content)),
				SHA256: wantSHA,
				Mode:   0o640,
			}
			rec, err := l.Save(ctx, sampleSource("", uuid.NewString(), uuid.NewString()), []Entry{entry}, func(_ string, _ int, w io.Writer) error {
				_, e := w.Write(tc.content)
				return e
			})
			if err != nil {
				t.Fatal(err)
			}

			preview, err := l.PreviewDownload(ctx, rec.ID, DownloadInput{})
			if err != nil {
				t.Fatal(err)
			}
			scope := preview["scope"].(map[string]any)
			if scope["download_filename"] != tc.wantName {
				t.Fatalf("preview filename = %v, want %q", scope["download_filename"], tc.wantName)
			}
			if scope["download_format"] != DownloadFormatRaw {
				t.Fatalf("preview format = %v, want %q", scope["download_format"], DownloadFormatRaw)
			}
			if scope["download_size_bytes"] != int64(len(tc.content)) {
				t.Fatalf("preview size = %v, want %d", scope["download_size_bytes"], len(tc.content))
			}

			var out bytes.Buffer
			var gotTarget DownloadTarget
			err = l.Download(ctx, rec.ID, DownloadInput{Token: preview["confirm_token"].(string)}, func(target DownloadTarget) io.Writer {
				gotTarget = target
				return &out
			})
			if err != nil {
				t.Fatal(err)
			}
			if gotTarget.Filename != tc.wantName || gotTarget.Format != DownloadFormatRaw || gotTarget.ContentType != "application/octet-stream" || gotTarget.SizeBytes != int64(len(tc.content)) {
				t.Fatalf("unexpected target: %+v", gotTarget)
			}
			if !bytes.Equal(out.Bytes(), tc.content) {
				t.Fatalf("content mismatch: got %x want %x", out.Bytes(), tc.content)
			}
		})
	}
}

func TestLibraryDownloadMultiFileTarGzAcrossPrimaryArchiveAndCopy(t *testing.T) {
	ctx := t.Context()
	db, cfg := libraryFixture(t)
	l, err := OpenLibrary(ctx, db, cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()

	files := map[string][]byte{
		"conf/nginx.conf": []byte("worker_processes auto;\n"),
		"data/中文 文件.txt":  []byte("hello 中文 backup payload\n"),
		"scripts/run.sh":  []byte("#!/bin/sh\necho ok\n"),
	}
	entries := []Entry{
		{Type: "directory", Path: "conf", Mode: 0o750},
		{Type: "directory", Path: "empty_dir", Mode: 0o700},
		{Type: "directory", Path: "empty_dir/nested_empty", Mode: 0o755},
		{Type: "file", Path: "conf/nginx.conf", Size: int64(len(files["conf/nginx.conf"])), SHA256: libraryDigest(files["conf/nginx.conf"]), Mode: 0o640},
		{Type: "file", Path: "data/中文 文件.txt", Size: int64(len(files["data/中文 文件.txt"])), SHA256: libraryDigest(files["data/中文 文件.txt"]), Mode: 0o600},
		{Type: "file", Path: "scripts/run.sh", Size: int64(len(files["scripts/run.sh"])), SHA256: libraryDigest(files["scripts/run.sh"]), Mode: 0o755},
	}

	plan, batch := uuid.NewString(), uuid.NewString()
	rec, err := l.Save(ctx, sampleSource(plan, batch, uuid.NewString()), entries, func(_ string, idx int, w io.Writer) error {
		_, e := w.Write(files[entries[idx].Path])
		return e
	})
	if err != nil {
		t.Fatal(err)
	}
	origDigest := rec.ManifestDigest
	origArchiveDigest := rec.ArchiveDigest
	origSize := rec.SizeBytes

	rule := Rule{ID: uuid.NewString(), MemberIDs: []string{"app"}, Compression: "gzip", DestinationIDs: []string{"disk"}}
	arch, err := l.Archive(ctx, plan, batch, rule, map[string]string{"app": rec.ID})
	if err != nil {
		t.Fatal(err)
	}
	replica, err := l.Copy(ctx, arch.ID, "disk")
	if err != nil {
		t.Fatal(err)
	}

	verifyTarGzDownload := func(t *testing.T, objectID string) {
		t.Helper()
		preview, err := l.PreviewDownload(ctx, rec.ID, DownloadInput{ObjectID: objectID})
		if err != nil {
			t.Fatal(err)
		}
		scope := preview["scope"].(map[string]any)
		wantName := rec.ID + ".tar.gz"
		if scope["download_filename"] != wantName {
			t.Fatalf("download_filename = %v, want %q", scope["download_filename"], wantName)
		}
		if scope["download_format"] != DownloadFormatTarGz {
			t.Fatalf("download_format = %v, want %q", scope["download_format"], DownloadFormatTarGz)
		}
		if _, exists := scope["download_size_bytes"]; exists {
			t.Fatalf("tar_gz preview should omit download_size_bytes, got %v", scope["download_size_bytes"])
		}

		var out bytes.Buffer
		var gotTarget DownloadTarget
		err = l.Download(ctx, rec.ID, DownloadInput{ObjectID: objectID, Token: preview["confirm_token"].(string)}, func(target DownloadTarget) io.Writer {
			gotTarget = target
			staged, e := os.ReadDir(filepath.Join(cfg.WorkloadBackupDir, ".staging"))
			if e != nil || len(staged) != 0 {
				t.Fatalf("download expanded payload on disk: %v, %v", staged, e)
			}
			return &out
		})
		if err != nil {
			t.Fatal(err)
		}
		if gotTarget.Filename != wantName || gotTarget.Format != DownloadFormatTarGz || gotTarget.ContentType != "application/gzip" || gotTarget.SizeBytes != -1 {
			t.Fatalf("unexpected target: %+v", gotTarget)
		}
		raw := out.Bytes()
		if len(raw) < 2 || raw[0] != 0x1f || raw[1] != 0x8b {
			t.Fatalf("missing gzip magic bytes: %x", raw[:min(len(raw), 4)])
		}
		gz, err := gzip.NewReader(bytes.NewReader(raw))
		if err != nil {
			t.Fatal(err)
		}
		defer gz.Close()
		tr := tar.NewReader(gz)
		seenDirs := map[string]int64{}
		seenFiles := map[string][]byte{}
		seenModes := map[string]int64{}
		for {
			h, e := tr.Next()
			if errors.Is(e, io.EOF) {
				break
			}
			if e != nil {
				t.Fatal(e)
			}
			switch h.Typeflag {
			case tar.TypeDir:
				seenDirs[h.Name] = h.Mode
			case tar.TypeReg:
				data, e := io.ReadAll(tr)
				if e != nil {
					t.Fatal(e)
				}
				seenFiles[h.Name] = data
				seenModes[h.Name] = h.Mode
			default:
				t.Fatalf("unexpected tar entry type %v for %s", h.Typeflag, h.Name)
			}
		}
		for _, wantDir := range []string{"conf/", "empty_dir/", "empty_dir/nested_empty/"} {
			if _, ok := seenDirs[wantDir]; !ok {
				t.Fatalf("missing directory %q in tar.gz, got %v", wantDir, seenDirs)
			}
		}
		if seenModes["scripts/run.sh"] != 0o755 {
			t.Fatalf("scripts/run.sh mode = %o, want 755", seenModes["scripts/run.sh"])
		}
		if len(seenFiles) != len(files) {
			t.Fatalf("file count = %d, want %d", len(seenFiles), len(files))
		}
		for p, want := range files {
			if !bytes.Equal(seenFiles[p], want) {
				t.Fatalf("file %s content mismatch", p)
			}
		}
	}

	t.Run("primary original", func(t *testing.T) { verifyTarGzDownload(t, rec.Objects[0].ID) })
	t.Run("archive object", func(t *testing.T) { verifyTarGzDownload(t, arch.ID) })
	t.Run("archive and copy with no writable space budget", func(t *testing.T) {
		// Model a primary volume that can still be read but cannot reserve even
		// one additional payload byte. No mutation of the real filesystem quota.
		old := l.primary.minFree
		l.primary.minFree = 1 << 62
		defer func() { l.primary.minFree = old }()
		if err := l.CheckDestination("", rec.SizeBytes); libraryReason(err) != "insufficient_space" {
			t.Fatalf("fixture still permits staging: %v", err)
		}
		verifyTarGzDownload(t, arch.ID)
		verifyTarGzDownload(t, replica.ID)
	})
	t.Run("copy replica", func(t *testing.T) { verifyTarGzDownload(t, replica.ID) })

	// Verify copy replica preview & download even when original object is unavailable.
	t.Run("copy replica without original available", func(t *testing.T) {
		if _, err := db.ExecContext(ctx, "UPDATE backup_objects SET status='deleted' WHERE id=?", rec.Objects[0].ID); err != nil {
			t.Fatal(err)
		}
		verifyTarGzDownload(t, replica.ID)
	})

	// Record digests and size must remain completely unchanged.
	after, err := l.Record(ctx, rec.ID)
	if err != nil {
		t.Fatal(err)
	}
	if after.ManifestDigest != origDigest || after.ArchiveDigest != origArchiveDigest || after.SizeBytes != origSize {
		t.Fatalf("record mutated by download: %+v", after)
	}
}

func TestLibraryDownloadIncompressibleExceedsPayloadSize(t *testing.T) {
	ctx := t.Context()
	db, cfg := libraryFixture(t)
	l, err := OpenLibrary(ctx, db, cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()

	// Multiple tiny random files where tar headers + gzip framing exceed raw payload size.
	const count = 32
	blobs := make([][]byte, count)
	entries := make([]Entry, count)
	for i := range count {
		b := make([]byte, 128)
		if _, err := rand.Read(b); err != nil {
			t.Fatal(err)
		}
		blobs[i] = b
		entries[i] = Entry{
			Type:   "file",
			Path:   filepath.ToSlash(filepath.Join("rand", uuid.NewString()+".bin")),
			Size:   int64(len(b)),
			SHA256: libraryDigest(b),
			Mode:   0o600,
		}
	}
	rec, err := l.Save(ctx, sampleSource("", uuid.NewString(), uuid.NewString()), entries, func(_ string, idx int, w io.Writer) error {
		_, e := w.Write(blobs[idx])
		return e
	})
	if err != nil {
		t.Fatal(err)
	}
	preview, err := l.PreviewDownload(ctx, rec.ID, DownloadInput{})
	if err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	if err = l.Download(ctx, rec.ID, DownloadInput{Token: preview["confirm_token"].(string)}, func(DownloadTarget) io.Writer {
		return &out
	}); err != nil {
		t.Fatalf("download rejected when compressed output > payload size: %v", err)
	}
	if int64(out.Len()) <= rec.SizeBytes {
		t.Fatalf("expected compressed tar.gz (%d) > payload (%d) for tiny random files", out.Len(), rec.SizeBytes)
	}
}

func TestLibraryDownloadFaultsCancelConflictAndRetry(t *testing.T) {
	ctx := t.Context()
	db, cfg := libraryFixture(t)
	l, err := OpenLibrary(ctx, db, cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()

	chunkA := bytes.Repeat([]byte("A"), 256*1024)
	chunkB := bytes.Repeat([]byte("B"), 256*1024)
	entries := []Entry{
		{Type: "file", Path: "a.bin", Size: int64(len(chunkA)), SHA256: libraryDigest(chunkA), Mode: 0o600},
		{Type: "file", Path: "b.bin", Size: int64(len(chunkB)), SHA256: libraryDigest(chunkB), Mode: 0o600},
	}
	rec, err := l.Save(ctx, sampleSource("", uuid.NewString(), uuid.NewString()), entries, func(_ string, idx int, w io.Writer) error {
		if idx == 0 {
			_, e := w.Write(chunkA)
			return e
		}
		_, e := w.Write(chunkB)
		return e
	})
	if err != nil {
		t.Fatal(err)
	}

	preview, err := l.PreviewDownload(ctx, rec.ID, DownloadInput{})
	if err != nil {
		t.Fatal(err)
	}
	token := preview["confirm_token"].(string)

	// 1. Slow client + concurrent delete conflict + context cancellation mid-stream.
	dlCtx, cancel := context.WithCancel(ctx)
	started := make(chan struct{})
	release := make(chan struct{})
	var once sync.Once
	bw := &blockingWriter{
		onWrite: func() {
			once.Do(func() { close(started) })
			<-release
		},
	}
	dlErrCh := make(chan error, 1)
	go func() {
		dlErrCh <- l.Download(dlCtx, rec.ID, DownloadInput{Token: token}, func(DownloadTarget) io.Writer { return bw })
	}()
	<-started

	// Concurrent delete preview must see active download reference (backup_in_use).
	delPreview, err := l.PreviewDelete(ctx, rec.ID)
	if err != nil {
		t.Fatal(err)
	}
	if _, hasToken := delPreview["confirm_token"]; hasToken {
		t.Fatalf("delete preview allowed while download holds ref: %+v", delPreview)
	}

	// Cancel client and unblock writer.
	cancel()
	close(release)
	if err := <-dlErrCh; err == nil {
		t.Fatal("expected download error on context cancel")
	}

	// References must be released immediately after cancel.
	var refCount int
	if err := db.QueryRow("SELECT count(*) FROM backup_refs WHERE holder_kind='download'").Scan(&refCount); err != nil || refCount != 0 {
		t.Fatalf("leaked download refs: count=%d err=%v", refCount, err)
	}

	// Audit event must record failed, not completed.
	events, _, err := l.Events(ctx, rec.ID, 10, 0)
	if err != nil {
		t.Fatal(err)
	}
	if len(events) == 0 || events[0].Kind != "download" || events[0].Reason != "failed" {
		t.Fatalf("expected latest download event to be failed, got %+v", events)
	}

	// 2. Re-preview and retry succeeds.
	preview2, err := l.PreviewDownload(ctx, rec.ID, DownloadInput{})
	if err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	if err := l.Download(ctx, rec.ID, DownloadInput{Token: preview2["confirm_token"].(string)}, func(DownloadTarget) io.Writer { return &out }); err != nil {
		t.Fatalf("retry after cancel failed: %v", err)
	}
	events, _, err = l.Events(ctx, rec.ID, 10, 0)
	if err != nil {
		t.Fatal(err)
	}
	if len(events) == 0 || events[0].Kind != "download" || events[0].Reason != "completed" {
		t.Fatalf("expected latest download event to be completed, got %+v", events)
	}

	// 3. Corrupted source file on disk is rejected before streaming starts.
	origPath := filepath.Join(cfg.WorkloadBackupDir, rec.Objects[0].Path, "payload", "a.bin")
	if err := os.WriteFile(origPath, bytes.Repeat([]byte("X"), len(chunkA)), 0o600); err != nil {
		t.Fatal(err)
	}
	var called bool
	err = l.Download(ctx, rec.ID, DownloadInput{Token: preview2["confirm_token"].(string)}, func(DownloadTarget) io.Writer {
		called = true
		return io.Discard
	})
	if err == nil || called {
		t.Fatalf("expected pre-stream verification failure on corrupted file: err=%v called=%v", err, called)
	}
}

type blockingWriter struct {
	onWrite func()
}

func (b *blockingWriter) Write(p []byte) (int, error) {
	if b.onWrite != nil {
		b.onWrite()
	}
	time.Sleep(1 * time.Millisecond)
	return len(p), nil
}

func TestSafeDownloadFilenameRejectsInjection(t *testing.T) {
	bad := []string{"", ".", "..", "a/b.sql", `a\b.sql`, "a\r\nb.sql", "a\x00b.sql", "a\nb.sql", string([]byte{0xff, 0xfe})}
	for _, name := range bad {
		if _, err := safeDownloadFilename(name); err == nil {
			t.Fatalf("expected error for unsafe filename %q", name)
		}
	}
	good := []string{"dump.sql", "backup.tar.gz", "中文 备份 \"v1\".7z", strings.Repeat("a", 120) + ".sql"}
	for _, name := range good {
		got, err := safeDownloadFilename(name)
		if err != nil || got != name {
			t.Fatalf("safeDownloadFilename(%q) = %q, %v", name, got, err)
		}
	}
}

func TestLibraryDownloadGroupedArchiveRawNoStaging(t *testing.T) {
	for _, compression := range []string{"gzip", "none"} {
		t.Run(compression, func(t *testing.T) {
			ctx := t.Context()
			db, cfg := libraryFixture(t)
			l, err := OpenLibrary(ctx, db, cfg)
			if err != nil {
				t.Fatal(err)
			}
			defer l.Close()
			plan, batch := uuid.NewString(), uuid.NewString()
			var records []*Record
			data := map[string][]byte{}
			for _, content := range [][]byte{[]byte("member one SQL"), []byte("member two SQL"), {}} {
				entry := Entry{Type: "file", Path: "data/生产 备份.sql", Mode: 0600, Size: int64(len(content)), SHA256: libraryDigest(content)}
				r, err := l.Save(ctx, sampleSource(plan, batch, uuid.NewString()), []Entry{entry}, func(_ string, _ int, w io.Writer) error { _, e := w.Write(content); return e })
				if err != nil {
					t.Fatal(err)
				}
				records = append(records, r)
				data[r.ID] = content
			}
			rule := Rule{ID: uuid.NewString(), MemberIDs: []string{"one", "two", "empty"}, Compression: compression, DestinationIDs: []string{"disk"}}
			o, err := l.Archive(ctx, plan, batch, rule, map[string]string{"one": records[0].ID, "two": records[1].ID, "empty": records[2].ID})
			if err != nil {
				t.Fatal(err)
			}
			copyObj, err := l.Copy(ctx, o.ID, "disk")
			if err != nil {
				t.Fatal(err)
			}
			for _, rec := range records {
				if _, err := db.ExecContext(ctx, "UPDATE backup_objects SET status='deleted' WHERE id=?", rec.Objects[0].ID); err != nil {
					t.Fatal(err)
				}
			}
			l.primary.minFree = 1 << 62
			for _, id := range []string{o.ID, copyObj.ID} {
				for _, rec := range records {
					p, err := l.PreviewDownload(ctx, rec.ID, DownloadInput{ObjectID: id})
					if err != nil {
						t.Fatal(err)
					}
					token, ok := p["confirm_token"].(string)
					if !ok || token == "" {
						t.Fatalf("preview: %+v", p)
					}
					var out bytes.Buffer
					err = l.Download(ctx, rec.ID, DownloadInput{ObjectID: id, Token: token}, func(target DownloadTarget) io.Writer {
						if target.Format != DownloadFormatRaw || target.Filename != "生产 备份.sql" || target.SizeBytes != int64(len(data[rec.ID])) {
							t.Fatalf("wrong target: %+v", target)
						}
						staged, e := os.ReadDir(filepath.Join(cfg.WorkloadBackupDir, ".staging"))
						if e != nil || len(staged) != 0 {
							t.Fatalf("staging: %v %v", staged, e)
						}
						return &out
					})
					if err != nil || !bytes.Equal(out.Bytes(), data[rec.ID]) {
						t.Fatalf("raw grouped member: %v %q", err, out.Bytes())
					}
				}
			}
			var refs int
			if err := db.QueryRowContext(ctx, "SELECT COUNT(*) FROM backup_refs").Scan(&refs); err != nil || refs != 0 {
				t.Fatalf("refs: %d %v", refs, err)
			}
		})
	}
}

func TestLibraryDownloadArchiveRawLateCorruptionDoesNotComplete(t *testing.T) {
	ctx := t.Context()
	db, cfg := libraryFixture(t)
	l, err := OpenLibrary(ctx, db, cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	plan, batch := uuid.NewString(), uuid.NewString()
	data := map[string][]byte{}
	members := map[string]string{}
	for _, key := range []string{"a", "b"} {
		payload := bytes.Repeat([]byte(key), 65536)
		rec, err := l.Save(ctx, sampleSource(plan, batch, uuid.NewString()), []Entry{{Type: "file", Path: "data.bin", Size: int64(len(payload)), Mode: 0600, SHA256: libraryDigest(payload)}}, func(_ string, _ int, w io.Writer) error { _, e := w.Write(payload); return e })
		if err != nil {
			t.Fatal(err)
		}
		members[key] = rec.ID
		data[rec.ID] = payload
	}
	o, err := l.Archive(ctx, plan, batch, Rule{ID: uuid.NewString(), MemberIDs: []string{"a", "b"}, Compression: "none"}, members)
	if err != nil {
		t.Fatal(err)
	}
	id := o.BackupIDs[0]
	archivePath := filepath.Join(cfg.WorkloadBackupDir, o.Path, memberArchivePath(id, "none"))
	archiveBytes, err := os.ReadFile(archivePath)
	if err != nil {
		t.Fatal(err)
	}
	offset := bytes.Index(archiveBytes, data[id])
	if offset < 0 {
		t.Fatal("fixture missing member payload")
	}
	offset += len(data[id]) - 16
	preview, err := l.PreviewDownload(ctx, id, DownloadInput{ObjectID: o.ID})
	if err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	err = l.Download(ctx, id, DownloadInput{ObjectID: o.ID, Token: preview["confirm_token"].(string)}, func(_ DownloadTarget) io.Writer {
		f, e := os.OpenFile(archivePath, os.O_WRONLY, 0600)
		if e != nil {
			t.Fatal(e)
		}
		_, e = f.WriteAt([]byte{'X'}, int64(offset))
		f.Close()
		if e != nil {
			t.Fatal(e)
		}
		return &out
	})
	if err == nil || out.Len() >= len(data[id]) {
		t.Fatalf("corrupt later member yielded complete raw response: len=%d err=%v", out.Len(), err)
	}
	var refs int
	if err := db.QueryRowContext(ctx, "SELECT COUNT(*) FROM backup_refs").Scan(&refs); err != nil || refs != 0 {
		t.Fatalf("refs: %d %v", refs, err)
	}
	if err := os.WriteFile(archivePath, archiveBytes, 0600); err != nil {
		t.Fatal(err)
	}
	out.Reset()
	preview, err = l.PreviewDownload(ctx, id, DownloadInput{ObjectID: o.ID})
	if err != nil {
		t.Fatal(err)
	}
	err = l.Download(ctx, id, DownloadInput{ObjectID: o.ID, Token: preview["confirm_token"].(string)}, func(_ DownloadTarget) io.Writer { return &out })
	if err != nil || !bytes.Equal(out.Bytes(), data[id]) {
		t.Fatalf("retry: %v", err)
	}
}
