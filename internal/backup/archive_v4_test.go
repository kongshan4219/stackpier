package backup_test

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/kongshan4219/stackpier/internal/backup"
	"github.com/kongshan4219/stackpier/internal/config"
	"github.com/kongshan4219/stackpier/internal/store"
)

func openV4Fixture(t *testing.T, dual bool) (*backup.Library, config.Config, string, string) {
	t.Helper()
	dir := t.TempDir()
	primary := filepath.Join(dir, "primary")
	indep := ""
	if err := os.MkdirAll(primary, 0o700); err != nil {
		t.Fatal(err)
	}
	cfg := config.Config{
		DataDir:           filepath.Join(dir, "data"),
		DBPath:            filepath.Join(dir, "data", "app.db"),
		WorkloadBackupDir: primary,
		BackupLimits:      config.DefaultBackupLimits(),
	}
	if dual {
		indep = filepath.Join(dir, "indep")
		if err := os.MkdirAll(indep, 0o700); err != nil {
			t.Fatal(err)
		}
		cfg.BackupIndependentDir = indep
	}
	if err := os.MkdirAll(cfg.DataDir, 0o700); err != nil {
		t.Fatal(err)
	}
	db, err := store.Open(t.Context(), cfg.DBPath)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	lib, err := backup.OpenLibrary(t.Context(), db, cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = lib.Close() })
	return lib, cfg, primary, indep
}

func sampleEmitter(files map[string][]byte) backup.V4EntryEmitter {
	return func(emit func(backup.Entry, io.Reader) error) error {
		for name, body := range files {
			sum := sha256.Sum256(body)
			if err := emit(backup.Entry{
				Path:   name,
				Type:   "file",
				Size:   int64(len(body)),
				SHA256: hex.EncodeToString(sum[:]),
				Mode:   0o600,
			}, bytes.NewReader(body)); err != nil {
				return err
			}
		}
		return nil
	}
}

func TestV4DualDiskIngestAndMixedCompression(t *testing.T) {
	lib, _, primary, indep := openV4Fixture(t, true)
	if !lib.DualDisk() {
		t.Fatal("expected dual-disk mode")
	}
	at := time.Date(2027, 1, 1, 2, 0, 0, 0, time.UTC)
	rp, err := lib.AllocateRecoveryPoint(at, "UTC")
	if err != nil || rp != "20270101_020000" {
		t.Fatalf("unexpected recovery point: %q %v", rp, err)
	}

	used := map[string]bool{}
	resGz, err := lib.IngestStreamV4(t.Context(), backup.StreamV4Params{
		Record: backup.Record{
			ID:           uuid.NewString(),
			SourceKind:   "workload",
			WorkloadID:   "wl-nginx",
			WorkloadName: "nginx",
			TemplateID:   uuid.NewString(),
			Version:      1,
			DataAt:       &at,
			SavedAt:      at,
		},
		RecoveryPoint: rp,
		MemberDir:     backup.SafeMemberDirName("nginx", "wl-nginx", "b1", used),
		Compression:   "gzip",
		Timezone:      "UTC",
	}, sampleEmitter(map[string][]byte{"conf/nginx.conf": []byte("server { listen 80; }\n")}))
	if err != nil {
		t.Fatalf("gzip ingest failed: %v", err)
	}
	if resGz.DualSyncStatus != "synced" || resGz.IndependentObject == nil || resGz.PrimaryObject == nil {
		t.Fatalf("expected dual synced objects: %+v", resGz)
	}

	resTar, err := lib.IngestStreamV4(t.Context(), backup.StreamV4Params{
		Record: backup.Record{
			ID:           uuid.NewString(),
			SourceKind:   "workload",
			WorkloadID:   "wl-seaweed",
			WorkloadName: "seaweedfs",
			TemplateID:   uuid.NewString(),
			Version:      1,
			DataAt:       &at,
			SavedAt:      at,
		},
		RecoveryPoint: rp,
		MemberDir:     backup.SafeMemberDirName("seaweedfs", "wl-seaweed", "b2", used),
		Compression:   "none",
		Timezone:      "UTC",
	}, sampleEmitter(map[string][]byte{"data/blob.bin": bytes.Repeat([]byte("S"), 64*1024)}))
	if err != nil {
		t.Fatalf("tar ingest failed: %v", err)
	}
	if resTar.DualSyncStatus != "synced" {
		t.Fatalf("expected synced tar: %+v", resTar)
	}

	// Verify byte-for-byte parity between independent and primary payloads.
	indPayload, err := os.ReadFile(filepath.Join(indep, rp, "nginx", "payload.tar.gz"))
	if err != nil {
		t.Fatal(err)
	}
	priPayload, err := os.ReadFile(filepath.Join(primary, rp, "nginx", "payload.tar.gz"))
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(indPayload, priPayload) {
		t.Fatal("independent and primary payload.tar.gz differ")
	}
	if _, err = os.Stat(filepath.Join(primary, rp, "seaweedfs", "payload.tar")); err != nil {
		t.Fatalf("expected uncompressed payload.tar: %v", err)
	}
	if _, err = os.Stat(filepath.Join(indep, rp, "manifest.json")); err != nil {
		t.Fatalf("expected top-level recovery point manifest: %v", err)
	}

	// Same-second collision must produce a distinct directory name.
	rp2, err := lib.AllocateRecoveryPoint(at, "UTC")
	if err != nil || rp2 == rp || !strings.HasPrefix(rp2, rp+"-") {
		t.Fatalf("expected collision suffix, got %q %v", rp2, err)
	}

	// Verify download modes (archive_member and files) work from primary copy.
	prev, err := lib.PreviewDownload(t.Context(), resGz.Record.ID, backup.DownloadInput{
		ObjectID: resGz.PrimaryObject.ID,
		Mode:     backup.DownloadModeArchiveMember,
	})
	if err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	err = lib.Download(t.Context(), resGz.Record.ID, backup.DownloadInput{
		ObjectID: resGz.PrimaryObject.ID,
		Mode:     backup.DownloadModeArchiveMember,
		Token:    prev["confirm_token"].(string),
	}, func(backup.DownloadTarget) io.Writer { return &out })
	if err != nil {
		t.Fatalf("download v4 member failed: %v", err)
	}
	if !bytes.Equal(out.Bytes(), priPayload) {
		t.Fatal("downloaded member bytes do not match payload.tar.gz")
	}
	// Verify valid gzip tar stream.
	gzr, err := gzip.NewReader(bytes.NewReader(out.Bytes()))
	if err != nil {
		t.Fatal(err)
	}
	tr := tar.NewReader(gzr)
	hdr, err := tr.Next()
	if err != nil || hdr.Name != "conf/nginx.conf" {
		t.Fatalf("unexpected tar header: %v %v", hdr, err)
	}
	_ = gzr.Close()

	// Verify Library.Open (used by restore) succeeds even after independent file is removed.
	if err = os.Remove(filepath.Join(indep, rp, "nginx", "payload.tar.gz")); err != nil {
		t.Fatal(err)
	}
	rd, err := lib.Open(t.Context(), resGz.Record.ID)
	if err != nil {
		t.Fatalf("expected Open to restore from primary copy after independent removal: %v", err)
	}
	defer rd.Close()
	f, err := rd.OpenFile("payload", "conf/nginx.conf")
	if err != nil {
		t.Fatal(err)
	}
	got, _ := io.ReadAll(f)
	_ = f.Close()
	if string(got) != "server { listen 80; }\n" {
		t.Fatalf("unexpected restored file content: %q", got)
	}
}

func TestV4SingleDiskAndUnavailableIndependentRefusesFallback(t *testing.T) {
	// Single-disk mode.
	lib, _, primary, _ := openV4Fixture(t, false)
	if lib.DualDisk() {
		t.Fatal("expected single-disk mode")
	}
	at := time.Date(2027, 1, 2, 3, 0, 0, 0, time.UTC)
	res, err := lib.IngestStreamV4(t.Context(), backup.StreamV4Params{
		Record: backup.Record{
			ID:           uuid.NewString(),
			SourceKind:   "workload",
			WorkloadID:   "wl-app",
			WorkloadName: "app",
			TemplateID:   uuid.NewString(),
			Version:      1,
			DataAt:       &at,
			SavedAt:      at,
		},
		Compression: "gzip",
		Timezone:    "UTC",
	}, sampleEmitter(map[string][]byte{"dump.sql": []byte("SELECT 1;\n")}))
	if err != nil || res.StorageMode != "single" || res.PrimaryObject == nil || res.IndependentObject != nil {
		t.Fatalf("unexpected single-disk result: %+v err=%v", res, err)
	}
	if _, err = os.Stat(filepath.Join(primary, res.RecoveryPoint, "app", "payload.tar.gz")); err != nil {
		t.Fatal(err)
	}

	// Configured but unavailable independent directory must fail loudly without falling back.
	dir := t.TempDir()
	p2 := filepath.Join(dir, "primary")
	_ = os.MkdirAll(p2, 0o700)
	missingIndep := filepath.Join(dir, "missing-mount")
	cfg := config.Config{
		DataDir:              filepath.Join(dir, "data"),
		DBPath:               filepath.Join(dir, "data", "app.db"),
		WorkloadBackupDir:    p2,
		BackupIndependentDir: missingIndep,
		BackupLimits:         config.DefaultBackupLimits(),
	}
	_ = os.MkdirAll(cfg.DataDir, 0o700)
	db, err := store.Open(t.Context(), cfg.DBPath)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	lib2, err := backup.OpenLibrary(context.Background(), db, cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer lib2.Close()
	_, err = lib2.IngestStreamV4(t.Context(), backup.StreamV4Params{
		Record: backup.Record{
			ID:           uuid.NewString(),
			SourceKind:   "workload",
			WorkloadID:   "wl-x",
			WorkloadName: "x",
			TemplateID:   uuid.NewString(),
			Version:      1,
			DataAt:       &at,
			SavedAt:      at,
		},
		Compression: "gzip",
		Timezone:    "UTC",
	}, sampleEmitter(map[string][]byte{"a.txt": []byte("hi")}))
	if err == nil {
		t.Fatal("expected error when independent directory is missing, must not fall back to primary")
	}
}

func TestInspectBackupPathsReportsReport(t *testing.T) {
	dir := t.TempDir()
	p := filepath.Join(dir, "p")
	i := filepath.Join(dir, "i")
	_ = os.MkdirAll(p, 0o700)
	_ = os.MkdirAll(i, 0o700)
	single := backup.InspectBackupPaths(p, "")
	if single.StorageMode != "single" || single.Independent != nil || single.Primary.FreeBytes <= 0 {
		t.Fatalf("unexpected single inspection: %+v", single)
	}
	dual := backup.InspectBackupPaths(p, i)
	if dual.StorageMode != "dual" || dual.Independent == nil || dual.SamePhysicalDisk == "" {
		t.Fatalf("unexpected dual inspection: %+v", dual)
	}
}

func TestV4LargeUncompressibleStream(t *testing.T) {
	lib, _, primary, indep := openV4Fixture(t, true)
	const size = 16 << 20 // 16 MiB uncompressible payload
	raw := make([]byte, size)
	for i := range raw {
		raw[i] = byte((i*31 + 17) ^ (i >> 8))
	}
	sum := sha256.Sum256(raw)
	at := time.Date(2027, 3, 1, 2, 0, 0, 0, time.UTC)
	res, err := lib.IngestStreamV4(t.Context(), backup.StreamV4Params{
		Record: backup.Record{
			ID:           uuid.NewString(),
			SourceKind:   "workload",
			WorkloadID:   "wl-big",
			WorkloadName: "bigdata",
			TemplateID:   uuid.NewString(),
			Version:      1,
			DataAt:       &at,
			SavedAt:      at,
		},
		Compression:   "none",
		Timezone:      "UTC",
		MaxBytes:      32 << 20, // Override lower default
		EstimatedSize: size,
	}, func(emit func(backup.Entry, io.Reader) error) error {
		return emit(backup.Entry{
			Path:   "volumes/blob.dat",
			Type:   "file",
			Size:   size,
			SHA256: hex.EncodeToString(sum[:]),
			Mode:   0o600,
		}, bytes.NewReader(raw))
	})
	if err != nil {
		t.Fatalf("large stream ingest failed: %v", err)
	}
	if res.DualSyncStatus != "synced" || res.ReadBytes != size {
		t.Fatalf("unexpected large stream result: %+v", res)
	}
	// Ensure no stale .staging files remain on either disk.
	for _, root := range []string{indep, primary} {
		entries, _ := os.ReadDir(filepath.Join(root, ".staging"))
		if len(entries) != 0 {
			t.Fatalf("unexpected staging leftovers in %s: %v", root, entries)
		}
	}
}
