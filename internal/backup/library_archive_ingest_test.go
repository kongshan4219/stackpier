package backup

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"io"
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
	_, err := l.SaveFromArchive(ctx, rec, archiveSHA, int64(len(archive)), 1024*1024, func(w io.Writer) error {
		_, err := w.Write(archive[:len(archive)-1])
		return err
	})
	if libraryReason(err) != "unsafe_entry" || ArchiveRejectionReason(err) != "" {
		t.Fatalf("truncated transfer should remain retryable: %v", err)
	}
	saved, err := l.SaveFromArchive(ctx, rec, archiveSHA, int64(len(archive)), 1024*1024, func(w io.Writer) error {
		_, err := w.Write(archive)
		return err
	})
	if err != nil {
		t.Fatalf("SaveFromArchive failed: %v", err)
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
	replayed, err := l.SaveFromArchive(ctx, rec, archiveSHA, int64(len(archive)), 1024*1024, func(w io.Writer) error {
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
			_, err := l.SaveFromArchive(ctx, rec, sha, int64(len(archive)), tc.maxBytes, func(w io.Writer) error {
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
