package backup

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"os"
	"strings"
	"testing"

	"github.com/google/uuid"
)

func buildTestTarGz(t *testing.T, items []struct {
	name     string
	typeflag byte
	body     string
	linkname string
	mode     int64
}) ([]byte, string) {
	t.Helper()
	var buf bytes.Buffer
	gzw := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gzw)
	for _, it := range items {
		mode := it.mode
		if mode == 0 {
			if it.typeflag == tar.TypeDir {
				mode = 0o755
			} else {
				mode = 0o644
			}
		}
		hdr := &tar.Header{
			Name:     it.name,
			Typeflag: it.typeflag,
			Mode:     mode,
			Size:     int64(len(it.body)),
			Linkname: it.linkname,
		}
		if it.typeflag != tar.TypeReg {
			hdr.Size = 0
		}
		if err := tw.WriteHeader(hdr); err != nil {
			t.Fatal(err)
		}
		if it.typeflag == tar.TypeReg && len(it.body) > 0 {
			if _, err := tw.Write([]byte(it.body)); err != nil {
				t.Fatal(err)
			}
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := gzw.Close(); err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(buf.Bytes())
	return buf.Bytes(), hex.EncodeToString(sum[:])
}

func TestSaveFromArchiveAndWriteTarGz(t *testing.T) {
	c, _, _, _ := planFixture(t)
	l := c.lib
	ctx := context.Background()
	var observations []ProgressObservation
	ctx = withProgress(ctx, func(p ProgressObservation, _ bool) { observations = append(observations, p) })

	archive, archiveSHA := buildTestTarGz(t, []struct {
		name     string
		typeflag byte
		body     string
		linkname string
		mode     int64
	}{
		{"./", tar.TypeDir, "", "", 0o755},
		{"./data", tar.TypeDir, "", "", 0o755},
		{"./data/app.db", tar.TypeReg, "sqlite-content", "", 0o640},
		{"./meta.txt", tar.TypeReg, "ok", "", 0o600},
	})

	rec := Record{
		AttemptID:        uuid.NewString(),
		BatchID:          uuid.NewString(),
		WorkloadID:       uuid.NewString(),
		ServerID:         uuid.NewString(),
		TemplateID:       uuid.NewString(),
		Version:          1,
		DeployedRevision: 1,
	}
	// A truncated transfer must not authorize cleanup of the remote archive.
	_, err := l.SaveFromArchive(ctx, rec, archiveSHA, int64(len(archive)), int64(len("sqlite-content")+len("ok")), 1024*1024, func(w io.Writer) error {
		_, err := w.Write(archive[:len(archive)-1])
		return err
	})
	if libraryReason(err) != "unsafe_entry" || ArchiveRejectionReason(err) != "" {
		t.Fatalf("truncated transfer should remain retryable: %v", err)
	}
	observations = nil
	saved, err := l.SaveFromArchive(ctx, rec, archiveSHA, int64(len(archive)), int64(len("sqlite-content")+len("ok")), 1024*1024, func(w io.Writer) error {
		_, err := w.Write(archive)
		return err
	})
	if err != nil {
		t.Fatalf("SaveFromArchive failed: %v", err)
	}
	var fetched, extracted bool
	for _, p := range observations {
		if p.Phase == "fetching" && p.BytesDone != nil && *p.BytesDone == int64(len(archive)) {
			fetched = true
		}
		if p.Phase == "extracting" && p.BytesDone != nil && *p.BytesDone == int64(len("sqlite-content")+len("ok")) {
			extracted = true
		}
	}
	if !fetched || !extracted || observations[len(observations)-1].Phase != "ingesting" {
		t.Fatalf("incomplete observations %+v", observations)
	}
	if saved.ArchiveDigest != archiveSHA {
		t.Fatalf("expected archive_digest %s, got %s", archiveSHA, saved.ArchiveDigest)
	}

	var storedDigest string
	if err := l.db.QueryRow("SELECT archive_digest FROM workload_backups WHERE id=?", saved.ID).Scan(&storedDigest); err != nil {
		t.Fatal(err)
	}
	if storedDigest != archiveSHA {
		t.Fatalf("db archive_digest=%s want %s", storedDigest, archiveSHA)
	}

	// Idempotent replay with same AttemptID
	replayed, err := l.SaveFromArchive(ctx, rec, archiveSHA, int64(len(archive)), int64(len("sqlite-content")+len("ok")), 1024*1024, func(w io.Writer) error {
		t.Fatalf("fetch should not be called on idempotent replay")
		return nil
	})
	if err != nil || replayed.ID != saved.ID {
		t.Fatalf("idempotent replay failed: id=%v err=%v", replayed, err)
	}

	// Round-trip WriteTarGz
	rd, err := l.Open(ctx, saved.ID)
	if err != nil {
		t.Fatal(err)
	}
	defer rd.Close()
	var packed bytes.Buffer
	packedSHA, packedSize, err := rd.WriteTarGz(&packed, 1024*1024)
	if err != nil {
		t.Fatalf("WriteTarGz failed: %v", err)
	}
	if packedSize != int64(packed.Len()) || packedSHA == "" {
		t.Fatalf("unexpected packed output: size=%d sha=%s", packedSize, packedSHA)
	}
}

func TestSaveFromArchiveRejectsUnsafeEntries(t *testing.T) {
	cases := []struct {
		name  string
		items []struct {
			name     string
			typeflag byte
			body     string
			linkname string
			mode     int64
		}
		maxBytes int64
		wantErr  string
	}{
		{"traversal", []struct {
			name     string
			typeflag byte
			body     string
			linkname string
			mode     int64
		}{{"../evil", tar.TypeReg, "x", "", 0o644}}, 1024 * 1024, "unsafe_entry"},
		{"absolute", []struct {
			name     string
			typeflag byte
			body     string
			linkname string
			mode     int64
		}{{"/etc/passwd", tar.TypeReg, "x", "", 0o644}}, 1024 * 1024, "unsafe_entry"},
		{"symlink", []struct {
			name     string
			typeflag byte
			body     string
			linkname string
			mode     int64
		}{{"link", tar.TypeSymlink, "", "/etc/shadow", 0o777}}, 1024 * 1024, "unsafe_entry"},
		{"hardlink", []struct {
			name     string
			typeflag byte
			body     string
			linkname string
			mode     int64
		}{{"hard", tar.TypeLink, "", "other", 0o644}}, 1024 * 1024, "unsafe_entry"},
		{"fifo", []struct {
			name     string
			typeflag byte
			body     string
			linkname string
			mode     int64
		}{{"pipe", tar.TypeFifo, "", "", 0o644}}, 1024 * 1024, "unsafe_entry"},
		{"device", []struct {
			name     string
			typeflag byte
			body     string
			linkname string
			mode     int64
		}{{"dev", tar.TypeChar, "", "", 0o600}}, 1024 * 1024, "unsafe_entry"},
		{"empty", []struct {
			name     string
			typeflag byte
			body     string
			linkname string
			mode     int64
		}{{"./", tar.TypeDir, "", "", 0o755}}, 1024 * 1024, "empty_backup"},
		{"decompression_bomb", []struct {
			name     string
			typeflag byte
			body     string
			linkname string
			mode     int64
		}{{"big.txt", tar.TypeReg, strings.Repeat("A", 4096), "", 0o644}}, 512, "size_limit"},
	}

	c, _, _, _ := planFixture(t)
	l := c.lib
	ctx := context.Background()
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			archive, sha := buildTestTarGz(t, tc.items)
			rec := Record{
				AttemptID:        uuid.NewString(),
				BatchID:          uuid.NewString(),
				WorkloadID:       uuid.NewString(),
				ServerID:         uuid.NewString(),
				TemplateID:       uuid.NewString(),
				Version:          1,
				DeployedRevision: 1,
			}
			var payloadSize int64
			for _, item := range tc.items {
				if item.typeflag == tar.TypeReg {
					payloadSize += int64(len(item.body))
				}
			}
			_, err := l.SaveFromArchive(ctx, rec, sha, int64(len(archive)), payloadSize, tc.maxBytes, func(w io.Writer) error {
				_, err := w.Write(archive)
				return err
			})
			if err == nil {
				t.Fatalf("expected error %q, got nil", tc.wantErr)
			}
			if got := libraryReason(err); got != tc.wantErr {
				t.Fatalf("got reason %q (err=%v), want %q", got, err, tc.wantErr)
			}
			if tc.wantErr == "unsafe_entry" && ArchiveRejectionReason(err) != tc.wantErr {
				t.Fatalf("unsafe entry did not produce a terminal rejection: %v", err)
			}
		})
	}
}

// A highly compressible archive must reserve space for the unpacked payload,
// not merely the much smaller gzip file saved during transfer.
func TestSaveFromArchiveCompressedPayloadReservation(t *testing.T) {
	c, _, _, _ := planFixture(t)
	l := c.lib
	ctx := t.Context()
	body := strings.Repeat("stackpier-backup\n", 256*1024)
	archive, sha := buildTestTarGz(t, []struct {
		name     string
		typeflag byte
		body     string
		linkname string
		mode     int64
	}{
		{"./", tar.TypeDir, "", "", 0o755},
		{"data.txt", tar.TypeReg, body, "", 0o644},
	})
	if int64(len(archive))*10 >= int64(len(body)) {
		t.Fatalf("expected high compression ratio: archive=%d payload=%d", len(archive), len(body))
	}
	rec := Record{AttemptID: uuid.NewString(), BatchID: uuid.NewString(), WorkloadID: uuid.NewString(), ServerID: uuid.NewString(), TemplateID: uuid.NewString(), Version: 1, DeployedRevision: 1}
	fetch := func(w io.Writer) error {
		_, err := w.Write(archive)
		return err
	}
	assertNoRecordOrReservation := func() {
		t.Helper()
		var count int
		if err := l.db.QueryRow("SELECT count(*) FROM workload_backups WHERE attempt_id=?", rec.AttemptID).Scan(&count); err != nil || count != 0 {
			t.Fatalf("failed ingest was indexed: count=%d err=%v", count, err)
		}
		for device, reserved := range l.reserved {
			if reserved != 0 {
				t.Fatalf("reservation leaked on %s: %d", device, reserved)
			}
		}
	}
	// Low and high receipt sizes must not be accepted or authorize cleanup.
	for _, declared := range []int64{int64(len(body)) - 1, int64(len(body)) + 1} {
		_, err := l.SaveFromArchive(ctx, rec, sha, int64(len(archive)), declared, 8<<20, fetch)
		if err == nil || libraryReason(err) != "unsafe_entry" || ArchiveRejectionReason(err) != "" {
			t.Fatalf("inconsistent declared length %d should remain retryable: %v", declared, err)
		}
		assertNoRecordOrReservation()
	}
	// Simulate an occupied destination: the gzip size fits, the payload does not.
	v, err := l.primary.check()
	if err != nil {
		t.Fatal(err)
	}
	oldMinFree := l.primary.minFree
	l.primary.minFree = v.Free - int64(len(archive)) - (1 << 20)
	_, err = l.SaveFromArchive(ctx, rec, sha, int64(len(archive)), int64(len(body)), 8<<20, func(w io.Writer) error {
		t.Fatal("must reserve both stages before fetching")
		return nil
	})
	l.primary.minFree = oldMinFree
	if err == nil || libraryReason(err) != "insufficient_space" || ArchiveRejectionReason(err) != "" {
		t.Fatalf("actual insufficient space must remain retryable: %v", err)
	}
	assertNoRecordOrReservation()
	// After space becomes available, the same attempt can ingest and index.
	saved, err := l.SaveFromArchive(ctx, rec, sha, int64(len(archive)), int64(len(body)), 8<<20, fetch)
	if err != nil {
		t.Fatalf("compressed=%d uncompressed=%d: archive ingest failed: %v (%s)", len(archive), len(body), err, libraryReason(err))
	}
	if saved.SizeBytes != int64(len(body)) || saved.ArchiveDigest != sha || saved.EntryCount != 1 {
		t.Fatalf("unexpected record: %+v", saved)
	}
	reader, err := l.Open(ctx, saved.ID)
	if err != nil {
		t.Fatal(err)
	}
	defer reader.Close()
	f, err := reader.OpenFile("payload", "data.txt")
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	got, err := io.ReadAll(f)
	if err != nil || string(got) != body {
		t.Fatalf("payload readback mismatch: bytes=%d err=%v", len(got), err)
	}
	for device, reserved := range l.reserved {
		if reserved != 0 {
			t.Fatalf("reservation leaked on %s: %d", device, reserved)
		}
	}
}

// Opt-in disk-scale regression matching a real static website backup. The
// repeated payload is written directly into gzip to avoid holding the full
// uncompressed tree in memory.
func TestSaveFromArchiveLargeCompressedPayload(t *testing.T) {
	if os.Getenv("STACKPIER_TEST_LARGE_STREAM") != "1" {
		t.Skip("set STACKPIER_TEST_LARGE_STREAM=1 for large archive acceptance")
	}
	c, _, _, _ := planFixture(t)
	l := c.lib
	const files = 7320
	block := bytes.Repeat([]byte("x"), 64<<10)
	payloadSize := int64(files * len(block))
	var compressed bytes.Buffer
	gz := gzip.NewWriter(&compressed)
	tw := tar.NewWriter(gz)
	if err := tw.WriteHeader(&tar.Header{Name: "data/", Typeflag: tar.TypeDir, Mode: 0o755}); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < files; i++ {
		if err := tw.WriteHeader(&tar.Header{Name: fmt.Sprintf("data/file-%05d.txt", i), Typeflag: tar.TypeReg, Size: int64(len(block)), Mode: 0o644}); err != nil {
			t.Fatal(err)
		}
		if _, err := tw.Write(block); err != nil {
			t.Fatal(err)
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := gz.Close(); err != nil {
		t.Fatal(err)
	}
	sha := sha256.Sum256(compressed.Bytes())
	rec := Record{AttemptID: uuid.NewString(), BatchID: uuid.NewString(), WorkloadID: uuid.NewString(), ServerID: uuid.NewString(), TemplateID: uuid.NewString(), Version: 1, DeployedRevision: 1}
	saved, err := l.SaveFromArchive(t.Context(), rec, hex.EncodeToString(sha[:]), int64(compressed.Len()), payloadSize, 1<<30, func(w io.Writer) error { _, e := w.Write(compressed.Bytes()); return e })
	if err != nil {
		t.Fatal(err)
	}
	if saved.SizeBytes != payloadSize || saved.EntryCount != files+1 || saved.ArchiveDigest != hex.EncodeToString(sha[:]) {
		t.Fatalf("unexpected record: %+v", saved)
	}
	rd, err := l.Open(t.Context(), saved.ID)
	if err != nil {
		t.Fatal(err)
	}
	defer rd.Close()
	f, err := rd.OpenFile("payload", fmt.Sprintf("data/file-%05d.txt", files-1))
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	got, err := io.ReadAll(f)
	if err != nil || !bytes.Equal(got, block) {
		t.Fatalf("last file mismatch: bytes=%d err=%v", len(got), err)
	}
	t.Logf("compressed=%d expanded=%d entries=%d; archive indexed and file readback verified", compressed.Len(), payloadSize, saved.EntryCount)
}
