package backup

import (
	"archive/tar"
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"github.com/google/uuid"
	"github.com/kongshan4219/stackpier/internal/config"
	"github.com/kongshan4219/stackpier/internal/store"
	"io"
	"os"
	"path/filepath"
	"testing"
)

func TestV4VerifyReportsDistinctRealHashAndStructureProgress(t *testing.T) {
	dir := t.TempDir()
	var payload bytes.Buffer
	tw := tar.NewWriter(&payload)
	body := bytes.Repeat([]byte("a"), 128*1024)
	if err := tw.WriteHeader(&tar.Header{Name: "body", Mode: 0600, Typeflag: tar.TypeReg, Size: int64(len(body))}); err != nil {
		t.Fatal(err)
	}
	if _, err := tw.Write(body); err != nil {
		t.Fatal(err)
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(payload.Bytes())
	sha := hex.EncodeToString(sum[:])
	manifest := []byte("{}\n")
	md := libraryDigest(manifest)
	for name, b := range map[string][]byte{"manifest.json": manifest, "SHA256SUMS": formatSHA256Sums(sha, "payload.tar", md), "payload.tar": payload.Bytes()} {
		if err := os.WriteFile(filepath.Join(dir, name), b, 0600); err != nil {
			t.Fatal(err)
		}
	}
	var phases []ProgressObservation
	ctx := withProgress(t.Context(), func(p ProgressObservation, _ bool) { phases = append(phases, p) })
	if err := verifyV4MemberDirObserved(ctx, dir, md, "payload.tar", int64(payload.Len()), sha, "none", "v4_verify_independent"); err != nil {
		t.Fatal(err)
	}
	if len(phases) < 4 {
		t.Fatalf("missing phase observations: %+v", phases)
	}
	hash := phases[0]
	for _, sample := range phases {
		if sample.Phase == "v4_verify_independent_hash" {
			hash = sample
		}
	}
	if hash.Phase != "v4_verify_independent_hash" || hash.BytesDone == nil || *hash.BytesDone != int64(payload.Len()) || hash.BytesTotal == nil || *hash.BytesTotal != int64(payload.Len()) {
		t.Fatalf("incorrect hash progress: %+v", hash)
	}
	structure := phases[len(phases)-1]
	if structure.Phase != "v4_verify_independent_structure" || structure.BytesTotal != nil || structure.BytesDone == nil || *structure.BytesDone <= 0 {
		t.Fatalf("incorrect structure progress: %+v", structure)
	}
	bad := append([]byte(nil), payload.Bytes()...)
	bad[512] ^= 0xff
	if err := os.WriteFile(filepath.Join(dir, "payload.tar"), bad, 0600); err != nil {
		t.Fatal(err)
	}
	phases = nil
	if err := verifyV4MemberDirObserved(ctx, dir, md, "payload.tar", int64(payload.Len()), sha, "none", "v4_verify_independent"); err == nil {
		t.Fatal("tampered archive accepted")
	}
	for _, p := range phases {
		if p.Phase == "v4_verify_independent_structure" {
			t.Fatal("structure reported after failed digest")
		}
	}
}

func TestV4ProgressReportsUnknownWithoutClamping(t *testing.T) {
	var samples []ProgressObservation
	ctx := withProgress(t.Context(), func(p ProgressObservation, _ bool) { samples = append(samples, p) })
	pr := newV4PhaseProgress(ctx, "v4_archive_primary", 0)
	pr.add(512)
	pr.add(768)
	pr.finish()
	last := samples[len(samples)-1]
	if last.BytesTotal != nil || last.BytesDone == nil || *last.BytesDone != 1280 {
		t.Fatalf("bad progress: %+v", last)
	}
}

func TestV4DualDiskMeasuredProgress(t *testing.T) {
	dir := t.TempDir()
	pdir, idir := filepath.Join(dir, "primary"), filepath.Join(dir, "independent")
	for _, path := range []string{pdir, idir, filepath.Join(dir, "data")} {
		if err := os.MkdirAll(path, 0700); err != nil {
			t.Fatal(err)
		}
	}
	cfg := config.Config{DataDir: filepath.Join(dir, "data"), DBPath: filepath.Join(dir, "data", "app.db"), WorkloadBackupDir: pdir, BackupIndependentDir: idir, BackupLimits: config.DefaultBackupLimits()}
	// Small known fixture input does not require the default 4GiB conservative
	// unknown-size reservation on each disk. Production limits are unchanged.
	cfg.BackupLimits.MinFreeBytes = 1
	db, err := store.Open(t.Context(), cfg.DBPath)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	lib, err := OpenLibrary(t.Context(), db, cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer lib.Close()
	data := []byte("portable dual-disk progress fixture")
	var got []ProgressObservation
	ctx := withProgress(t.Context(), func(p ProgressObservation, _ bool) { got = append(got, p) })
	res, err := lib.IngestStreamV4(ctx, StreamV4Params{Record: Record{SourceKind: "workload", WorkloadID: "fixture", WorkloadName: "fixture", TemplateID: uuid.NewString(), Version: 1}, Compression: "none", EstimatedSize: int64(len(data)), MaxBytes: 1 << 20}, func(emit func(Entry, io.Reader) error) error {
		return emit(Entry{Path: "data.txt", Type: "file", Size: int64(len(data)), Mode: 0600}, bytes.NewReader(data))
	})
	if err != nil {
		t.Fatal(err)
	}
	if res.DualSyncStatus != "synced" || res.IndependentObject == nil || res.PrimaryObject == nil {
		t.Fatalf("missing synced copy: %+v", res)
	}
	phases := []string{"v4_archive_independent", "v4_verify_independent_hash", "v4_verify_independent_structure", "v4_publish_independent", "v4_copy_primary", "v4_verify_primary_hash", "v4_verify_primary_structure", "v4_publish_primary"}
	last := -1
	for _, want := range phases {
		found := false
		for i := last + 1; i < len(got); i++ {
			if got[i].Phase == want {
				last = i
				found = true
				break
			}
		}
		if !found {
			t.Fatalf("missing phase %s, observations %+v", want, got)
		}
	}
	for _, phase := range []string{"v4_verify_independent_hash", "v4_copy_primary", "v4_verify_primary_hash"} {
		var final *ProgressObservation
		for i := range got {
			if got[i].Phase == phase {
				final = &got[i]
			}
		}
		if final == nil || final.BytesDone == nil || final.BytesTotal == nil || *final.BytesDone != res.PayloadSize || *final.BytesTotal != res.PayloadSize {
			t.Fatalf("invalid real payload size for %s: %+v", phase, final)
		}
	}
	a, err := os.ReadFile(filepath.Join(idir, res.RecoveryPoint, filepath.Base(res.IndependentObject.Path), "payload.tar"))
	if err != nil {
		t.Fatal(err)
	}
	b, err := os.ReadFile(filepath.Join(pdir, res.RecoveryPoint, filepath.Base(res.PrimaryObject.Path), "payload.tar"))
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(a, b) {
		t.Fatal("dual archives differ")
	}
}
