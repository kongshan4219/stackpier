package backup

import (
	"archive/tar"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"
	"unicode"

	"github.com/google/uuid"
)

const streamBufSize = 256 * 1024

var (
	recoveryPointPattern = regexp.MustCompile(`^\d{8}_\d{6}(-\d{2,})?$`)
	memberDirPattern     = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]{0,80}$`)
)

func isRecoveryPointDir(name string) bool {
	return recoveryPointPattern.MatchString(name)
}

func isMemberDirName(name string) bool {
	return memberDirPattern.MatchString(name)
}

func v4PayloadName(compression string) string {
	if compression == "none" {
		return "payload.tar"
	}
	return "payload.tar.gz"
}

func normalizeCompression(raw string) (string, error) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "", "gzip", "tar.gz":
		return "gzip", nil
	case "none", "tar":
		return "none", nil
	default:
		return "", invalidLibrary("compression")
	}
}

// SafeMemberDirName builds a human-readable, filesystem-safe, collision-resistant
// member directory name for recovery_point_v4 layouts. Display names alone are
// never relied upon for global uniqueness.
func SafeMemberDirName(slugOrName, workloadID, backupID string, used map[string]bool) string {
	var b strings.Builder
	lastSep := false
	for _, r := range strings.ToLower(strings.TrimSpace(slugOrName)) {
		if b.Len() >= 48 {
			break
		}
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') {
			b.WriteRune(r)
			lastSep = false
		} else if !lastSep && b.Len() > 0 && (r == '-' || r == '_' || r == ' ' || r == '.' || r == '/' || unicode.IsSpace(r)) {
			b.WriteByte('-')
			lastSep = true
		}
	}
	base := strings.Trim(b.String(), "-_")
	if base == "" {
		base = "workload"
	}
	short := workloadID
	if short == "" {
		short = backupID
	}
	short = strings.ReplaceAll(strings.ToLower(short), "-", "")
	if len(short) > 8 {
		short = short[:8]
	}
	cand := base
	if used[cand] || !isMemberDirName(cand) {
		cand = fmt.Sprintf("%s-%s", base, short)
	}
	if used[cand] || !isMemberDirName(cand) {
		bs := strings.ReplaceAll(strings.ToLower(backupID), "-", "")
		if len(bs) > 8 {
			bs = bs[:8]
		}
		cand = fmt.Sprintf("%s-%s-%s", base, short, bs)
	}
	if len(cand) > 80 {
		cand = cand[:80]
	}
	if used != nil {
		used[cand] = true
	}
	return cand
}

// RecoveryPointMember summarizes one archived workload member in the top-level
// recovery point manifest.json.
type RecoveryPointMember struct {
	ObjectID         string `json:"object_id"`
	BackupID         string `json:"backup_id"`
	WorkloadID       string `json:"workload_id,omitempty"`
	WorkloadName     string `json:"workload_name,omitempty"`
	ServerID         string `json:"server_id,omitempty"`
	TemplateID       string `json:"template_id,omitempty"`
	TemplateVersion  int64  `json:"template_version,omitempty"`
	DeployedRevision int64  `json:"deployed_revision,omitempty"`
	MemberDir        string `json:"member_dir"`
	PayloadName      string `json:"payload_name"`
	Compression      string `json:"compression"`
	PayloadSize      int64  `json:"payload_size"`
	PayloadSHA256    string `json:"payload_sha256"`
	ManifestDigest   string `json:"manifest_digest"`
	SizeBytes        int64  `json:"size_bytes"`
	EntryCount       int    `json:"entry_count"`
}

// RecoveryPointManifest is stored at <store_root>/<recovery_point>/manifest.json.
type RecoveryPointManifest struct {
	FormatVersion int                   `json:"format_version"`
	Layout        string                `json:"layout"`
	StoreID       string                `json:"store_id"`
	RecoveryPoint string                `json:"recovery_point"`
	BatchID       string                `json:"batch_id,omitempty"`
	PlanID        string                `json:"plan_id,omitempty"`
	Timezone      string                `json:"timezone,omitempty"`
	CreatedAt     string                `json:"created_at"`
	Members       []RecoveryPointMember `json:"members"`
}

// V4MemberManifest is stored at <store_root>/<recovery_point>/<member_dir>/manifest.json.
type V4MemberManifest struct {
	FormatVersion int     `json:"format_version"`
	Layout        string  `json:"layout"`
	StoreID       string  `json:"store_id"`
	RecoveryPoint string  `json:"recovery_point"`
	MemberDir     string  `json:"member_dir"`
	Compression   string  `json:"compression"`
	PayloadName   string  `json:"payload_name"`
	PayloadSize   int64   `json:"payload_size"`
	PayloadSHA256 string  `json:"payload_sha256"`
	Record        Record  `json:"record"`
	Entries       []Entry `json:"entries"`
}

// StreamV4Params describes a single workload archive ingestion into the v4
// recovery point layout.
type StreamV4Params struct {
	OperationID   string
	Record        Record
	RecoveryPoint string
	MemberDir     string
	Compression   string // "gzip" (default) | "none"
	Timezone      string
	MaxBytes      int64
	MaxEntries    int
	EstimatedSize int64
}

// StreamV4Result contains the published object(s) and stage metrics.
type StreamV4Result struct {
	Record            Record
	RecoveryPoint     string
	StorageMode       string // "single" | "dual"
	PrimaryObject     *Object
	IndependentObject *Object
	PayloadSHA256     string
	PayloadSize       int64
	ReadBytes         int64
	ReadDurationMs    int64
	ArchiveDurationMs int64
	VerifyDurationMs  int64
	CopyDurationMs    int64
	DualSyncStatus    string // "" | "synced" | "copy_failed"
	CopyErr           error
}

// AllocateRecoveryPoint reserves a collision-free YYYYMMDD_HHMMSS recovery
// point directory name across both primary and independent stores (when configured).
func (l *Library) AllocateRecoveryPoint(at time.Time, zone string) (string, error) {
	loc := time.Local
	if zone != "" {
		parsed, err := time.LoadLocation(zone)
		if err != nil {
			return "", invalidLibrary("timezone")
		}
		loc = parsed
	}
	base := at.In(loc).Format("20060102_150405")
	exists := func(name string) bool {
		var found bool
		_ = l.db.QueryRow("SELECT EXISTS(SELECT 1 FROM backup_objects WHERE recovery_point=? AND status!='deleted')", name).Scan(&found)
		if found {
			return true
		}
		if _, err := os.Lstat(filepath.Join(l.primary.path, name)); err == nil {
			return true
		}
		if l.independent != nil && l.independent.err == nil {
			if _, err := os.Lstat(filepath.Join(l.independent.path, name)); err == nil {
				return true
			}
		}
		return false
	}
	if !exists(base) {
		return base, nil
	}
	for n := 1; n < 10000; n++ {
		cand := fmt.Sprintf("%s-%02d", base, n)
		if !exists(cand) {
			return cand, nil
		}
	}
	return "", conflictLibrary("recovery_point_exhausted")
}

// V4EntryEmitter streams validated entries directly into IngestStreamV4 without
// staging an intermediate full copy on disk.
type V4EntryEmitter func(emit func(Entry, io.Reader) error) error

func formatSHA256Sums(payloadSHA, payloadName, manifestSHA string) []byte {
	return []byte(fmt.Sprintf("%s  %s\n%s  manifest.json\n", payloadSHA, payloadName, manifestSHA))
}

// IngestStreamV4 writes a workload's business data stream exactly once into a
// recovery_point_v4 member directory (payload.tar[.gz] + manifest.json + SHA256SUMS).
// In dual-disk mode it writes directly to the independent store first and then
// copies the exact bytes back to the primary store. It never silently falls
// back from an unavailable independent store to the primary store.
func (l *Library) IngestStreamV4(ctx context.Context, p StreamV4Params, emitter V4EntryEmitter) (*StreamV4Result, error) {
	if err := l.ensureActiveV2(ctx); err != nil {
		return nil, err
	}
	if err := l.Ready(); err != nil {
		return nil, err
	}
	comp, err := normalizeCompression(p.Compression)
	if err != nil {
		return nil, err
	}
	p.Compression = comp
	if p.OperationID == "" {
		p.OperationID = uuid.NewString()
	}
	if !libraryUUID(p.OperationID) {
		return nil, invalidLibrary("operation_id")
	}
	if p.Record.ID == "" {
		p.Record.ID = uuid.NewString()
	}
	if !libraryUUID(p.Record.ID) {
		return nil, invalidLibrary("record.id")
	}
	if p.RecoveryPoint == "" {
		now := time.Now()
		if p.Record.DataAt != nil {
			now = *p.Record.DataAt
		}
		rp, err := l.AllocateRecoveryPoint(now, p.Timezone)
		if err != nil {
			return nil, err
		}
		p.RecoveryPoint = rp
	}
	if !isRecoveryPointDir(p.RecoveryPoint) {
		return nil, invalidLibrary("recovery_point")
	}
	if p.MemberDir == "" {
		p.MemberDir = SafeMemberDirName(p.Record.WorkloadName, p.Record.WorkloadID, p.Record.ID, nil)
	}
	if !isMemberDirName(p.MemberDir) {
		return nil, invalidLibrary("member_dir")
	}
	maxBytes := p.MaxBytes
	if maxBytes <= 0 {
		maxBytes = l.cfg.BackupLimits.MaxItemBytes
	}
	maxEntries := p.MaxEntries
	if maxEntries <= 0 {
		maxEntries = l.cfg.BackupLimits.MaxEntries
	}

	dual := l.DualDisk()
	targetRoot := l.primary
	storageMode := "single"
	targetTier := "primary"
	targetDestID := ""
	if dual {
		if err := l.IndependentReady(); err != nil {
			return nil, err
		}
		targetRoot = l.independent
		storageMode = "dual"
		targetTier = "independent"
		targetDestID = IndependentDestinationID
	}

	// Reserve conservative space up front on target (and primary in dual mode)
	// so insufficient space blocks cleanly before writing or pruning anything.
	est := p.EstimatedSize
	if est <= 0 {
		est = maxBytes
	}
	reserveBytes := est + est/64 + 1<<20
	if reserveBytes < est {
		reserveBytes = est
	}
	targetRes, err := l.reserve(targetRoot, reserveBytes, false)
	if err != nil {
		return nil, err
	}
	defer targetRes.release()
	var primaryPreRes *reservation
	if dual {
		primaryPreRes, err = l.reserve(l.primary, reserveBytes, false)
		if err != nil {
			return nil, err
		}
	}
	defer func() {
		if primaryPreRes != nil {
			primaryPreRes.release()
		}
	}()

	stageRel := ".staging/" + p.OperationID
	stageDir, err := makePrivateDir(targetRoot.path, stageRel)
	if err != nil {
		return nil, err
	}
	committed := false
	defer func() {
		if !committed {
			_ = removePrivateTree(targetRoot.path, stageRel)
		}
	}()

	payloadName := v4PayloadName(p.Compression)
	payloadPath := filepath.Join(stageDir, payloadName)
	pf, err := os.OpenFile(payloadPath, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return nil, err
	}
	payloadClosed := false
	defer func() {
		if !payloadClosed {
			_ = pf.Close()
		}
	}()

	archStart := time.Now()
	phase := "v4_archive_primary"
	if dual {
		phase = "v4_archive_independent"
	}
	// Source bytes, not compressed output or manifest bytes: known from the sealed export.
	archiveProgress := newV4PhaseProgress(ctx, phase, p.EstimatedSize)
	buf := make([]byte, streamBufSize)
	hasher := sha256.New()
	counter := &v4CountingWriter{
		w:   io.MultiWriter(pf, hasher),
		res: targetRes,
	}
	var gz *gzip.Writer
	var tw *tar.Writer
	if p.Compression == "gzip" {
		gz = gzip.NewWriter(counter)
		tw = tar.NewWriter(gz)
	} else {
		tw = tar.NewWriter(counter)
	}

	var entries []Entry
	var totalUncompressed int64
	seen := map[string]string{}
	err = emitter(func(e Entry, r io.Reader) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		if len(entries) >= maxEntries {
			return incompatibleLibrary("too_many_entries")
		}
		key := strings.ToLower(e.Path)
		if !safeLibraryPath(e.Path) || seen[key] != "" || e.Mode&^0o777 != 0 {
			return incompatibleLibrary("unsafe_entry")
		}
		seen[key] = e.Type
		switch e.Type {
		case "directory":
			mode := int64(e.Mode & 0o777)
			if mode == 0 {
				mode = 0o700
			}
			if err := tw.WriteHeader(&tar.Header{
				Name:     e.Path + "/",
				Typeflag: tar.TypeDir,
				Mode:     mode,
			}); err != nil {
				return err
			}
			entries = append(entries, Entry{Path: e.Path, Type: "directory", Mode: uint32(mode)})
			return nil
		case "file":
			if e.Size < 0 || e.Size > maxBytes-totalUncompressed {
				return incompatibleLibrary("max_bytes_exceeded")
			}
			mode := int64(e.Mode & 0o777)
			if mode == 0 {
				mode = 0o600
			}
			if err := tw.WriteHeader(&tar.Header{
				Name:     e.Path,
				Typeflag: tar.TypeReg,
				Size:     e.Size,
				Mode:     mode,
			}); err != nil {
				return err
			}
			fh := sha256.New()
			n, copyErr := io.CopyBuffer(progressWriter{dst: io.MultiWriter(tw, fh), onWrite: archiveProgress.add}, &contextReader{ctx: ctx, r: io.LimitReader(r, e.Size+1)}, buf)
			if copyErr != nil {
				return copyErr
			}
			if n != e.Size {
				return incompatibleLibrary("size_mismatch")
			}
			gotSHA := hex.EncodeToString(fh.Sum(nil))
			if e.SHA256 != "" && gotSHA != strings.ToLower(e.SHA256) {
				return incompatibleLibrary("sha256_mismatch")
			}
			totalUncompressed += n
			entries = append(entries, Entry{
				Path:   e.Path,
				Type:   "file",
				Size:   n,
				SHA256: gotSHA,
				Mode:   uint32(mode),
			})
			return nil
		default:
			return incompatibleLibrary("unsafe_entry")
		}
	})
	if err != nil {
		return nil, err
	}
	if len(entries) == 0 {
		return nil, incompatibleLibrary("empty_backup")
	}
	slices.SortFunc(entries, func(a, b Entry) int { return strings.Compare(a.Path, b.Path) })
	if err = tw.Close(); err != nil {
		return nil, err
	}
	if gz != nil {
		if err = gz.Close(); err != nil {
			return nil, err
		}
	}
	if err = pf.Sync(); err != nil {
		return nil, err
	}
	payloadClosed = true
	if err = pf.Close(); err != nil {
		return nil, err
	}
	archiveProgress.finish()
	archDur := time.Since(archStart).Milliseconds()

	payloadSize := counter.n
	payloadSHA := hex.EncodeToString(hasher.Sum(nil))

	// Finalize record metadata.
	rec := p.Record
	if rec.SourceKind == "" {
		rec.SourceKind = "workload"
		rec.SourceVerified = true
	}
	if rec.SavedAt.IsZero() {
		rec.SavedAt = time.Now().UTC()
	}
	rec.SizeBytes = totalUncompressed
	rec.EntryCount = len(entries)
	rec.ArchiveDigest = payloadSHA
	rec.Compression = p.Compression
	rec.RecoveryPoint = p.RecoveryPoint
	rec.StorageMode = storageMode
	rec.CleanupState = "clean"
	if dual {
		rec.DualSyncStatus = "pending_copy"
	} else {
		rec.DualSyncStatus = ""
	}
	// Match existing seal() convention: serialize manifest.json with an empty
	// Record.ManifestDigest so sha256(manifest.json) equals both DB columns
	// workload_backups.manifest_digest and backup_objects.digest.
	rec.ManifestDigest = ""
	m := V4MemberManifest{
		FormatVersion: archiveFormatVersionV4,
		Layout:        ArchiveLayoutRecoveryV4,
		StoreID:       l.primary.ID,
		RecoveryPoint: p.RecoveryPoint,
		MemberDir:     p.MemberDir,
		Compression:   p.Compression,
		PayloadName:   payloadName,
		PayloadSize:   payloadSize,
		PayloadSHA256: payloadSHA,
		Record:        rec,
		Entries:       entries,
	}
	rawManifest, err := json.MarshalIndent(m, "", "  ")
	if err != nil {
		return nil, err
	}
	rawManifest = append(rawManifest, '\n')
	manifestDigest := libraryDigest(rawManifest)
	rec.ManifestDigest = manifestDigest

	if err = writePrivate(stageDir, "manifest.json", rawManifest); err != nil {
		return nil, err
	}
	if err = writePrivate(stageDir, "SHA256SUMS", formatSHA256Sums(payloadSHA, payloadName, manifestDigest)); err != nil {
		return nil, err
	}

	verifyStart := time.Now()
	if err = verifyV4MemberDirObserved(ctx, stageDir, manifestDigest, payloadName, payloadSize, payloadSHA, p.Compression, "v4_verify_"+targetTier); err != nil {
		return nil, err
	}
	verifyDur := time.Since(verifyStart).Milliseconds()

	objRel := p.RecoveryPoint + "/" + p.MemberDir
	obj := Object{
		ID:            uuid.NewString(),
		Kind:          "archive",
		StoreID:       targetRoot.ID,
		DestinationID: targetDestID,
		Status:        "available",
		Digest:        manifestDigest,
		SizeBytes:     payloadSize,
		BackupIDs:     []string{rec.ID},
		Layout:        ArchiveLayoutRecoveryV4,
		Compression:   p.Compression,
		StorageTier:   targetTier,
		RecoveryPoint: p.RecoveryPoint,
		Path:          objRel,
	}
	ReportProgress(ctx, ProgressObservation{Phase: "v4_publish_" + targetTier})
	if err = l.publish(ctx, targetRoot, p.OperationID, obj, &rec); err != nil {
		return nil, err
	}
	committed = true

	// Update top-level recovery point manifest atomically under serial lock.
	l.serial.Lock()
	_ = l.upsertRecoveryPointManifestLocked(targetRoot, p.RecoveryPoint, rec.BatchID, rec.PlanID, p.Timezone, RecoveryPointMember{
		ObjectID:         obj.ID,
		BackupID:         rec.ID,
		WorkloadID:       rec.WorkloadID,
		WorkloadName:     rec.WorkloadName,
		ServerID:         rec.ServerID,
		TemplateID:       rec.TemplateID,
		TemplateVersion:  rec.Version,
		DeployedRevision: rec.DeployedRevision,
		MemberDir:        p.MemberDir,
		PayloadName:      payloadName,
		Compression:      p.Compression,
		PayloadSize:      payloadSize,
		PayloadSHA256:    payloadSHA,
		ManifestDigest:   manifestDigest,
		SizeBytes:        totalUncompressed,
		EntryCount:       len(entries),
	})
	l.serial.Unlock()

	res := &StreamV4Result{
		Record:            rec,
		RecoveryPoint:     p.RecoveryPoint,
		StorageMode:       storageMode,
		PayloadSHA256:     payloadSHA,
		PayloadSize:       payloadSize,
		ReadBytes:         totalUncompressed,
		ReadDurationMs:    archDur,
		ArchiveDurationMs: archDur,
		VerifyDurationMs:  verifyDur,
		DualSyncStatus:    rec.DualSyncStatus,
	}
	if !dual {
		res.PrimaryObject = &obj
		return res, nil
	}

	res.IndependentObject = &obj
	// Release the pre-reservation right before CopyV4ToPrimary takes its exact reservation.
	primaryPreRes.release()
	primaryPreRes = nil

	copyStart := time.Now()
	primObj, copyErr := l.CopyV4ToPrimary(ctx, obj.ID)
	res.CopyDurationMs = time.Since(copyStart).Milliseconds()
	if copyErr != nil {
		res.DualSyncStatus = "copy_failed"
		res.CopyErr = copyErr
		res.Record.DualSyncStatus = "copy_failed"
		_, _ = l.db.ExecContext(context.WithoutCancel(ctx), "UPDATE workload_backups SET dual_sync_status='copy_failed' WHERE id=?", rec.ID)
		return res, nil
	}
	res.PrimaryObject = primObj
	res.DualSyncStatus = "synced"
	res.Record.DualSyncStatus = "synced"
	return res, nil
}

type v4CountingWriter struct {
	w   io.Writer
	n   int64
	res *reservation
}

func (c *v4CountingWriter) Write(p []byte) (int, error) {
	if c.res != nil {
		if err := c.res.take(int64(len(p))); err != nil {
			return 0, err
		}
	}
	n, err := c.w.Write(p)
	c.n += int64(n)
	return n, err
}

// CopyV4ToPrimary copies a verified recovery_point_v4 member byte-for-byte from
// the independent store to the primary store without decompressing or
// recompressing, verifying exact SHA-256 parity before atomic publish.
func (l *Library) CopyV4ToPrimary(ctx context.Context, independentObjectID string) (*Object, error) {
	if err := l.ensureActiveV2(ctx); err != nil {
		return nil, err
	}
	if err := l.Ready(); err != nil {
		return nil, err
	}
	if err := l.IndependentReady(); err != nil {
		return nil, err
	}
	srcObj, err := l.Object(ctx, independentObjectID)
	if err != nil {
		return nil, err
	}
	if srcObj.Status != "available" || srcObj.StorageTier != "independent" || srcObj.RecoveryPoint == "" {
		return nil, incompatibleLibrary("source_unverified")
	}
	if len(srcObj.BackupIDs) != 1 {
		return nil, incompatibleLibrary("source_unverified")
	}
	backupID := srcObj.BackupIDs[0]

	// Idempotent reuse when a verified primary copy already exists.
	var existingID string
	_ = l.db.QueryRowContext(ctx, `SELECT id FROM backup_objects WHERE parent_id=? AND store_id=? AND status='available'`, srcObj.ID, l.primary.ID).Scan(&existingID)
	if existingID != "" {
		if ex, e := l.Object(ctx, existingID); e == nil && l.checkObjectManifest(*ex) == nil {
			_, _ = l.db.ExecContext(ctx, "UPDATE workload_backups SET dual_sync_status='synced' WHERE id=?", backupID)
			return ex, nil
		}
	}

	holder := uuid.NewString()
	if err = l.hold(ctx, "copy", holder, backupID, srcObj.ID); err != nil {
		return nil, err
	}
	defer func() { _ = l.release("copy", holder) }()

	srcDir, err := l.objectDirectory(*srcObj)
	if err != nil {
		return nil, err
	}
	rawManifest, err := readPrivate(srcDir, "manifest.json", maxLibraryManifest)
	if err != nil || libraryDigest(rawManifest) != srcObj.Digest {
		return nil, incompatibleLibrary("source_unverified")
	}
	var m V4MemberManifest
	if err = json.Unmarshal(rawManifest, &m); err != nil || m.FormatVersion != archiveFormatVersionV4 || m.Layout != ArchiveLayoutRecoveryV4 {
		return nil, incompatibleLibrary("source_unverified")
	}
	rawSums, err := readPrivate(srcDir, "SHA256SUMS", 4096)
	if err != nil || string(rawSums) != string(formatSHA256Sums(m.PayloadSHA256, m.PayloadName, srcObj.Digest)) {
		return nil, incompatibleLibrary("source_unverified")
	}

	// Reserve space for the primary copy + small metadata overhead.
	res, err := l.reserve(l.primary, m.PayloadSize+int64(len(rawManifest))+int64(len(rawSums))+65536, false)
	if err != nil {
		return nil, err
	}
	defer res.release()

	op := uuid.NewString()
	stageRel := ".staging/" + op
	stageDir, err := makePrivateDir(l.primary.path, stageRel)
	if err != nil {
		return nil, err
	}
	committed := false
	defer func() {
		if !committed {
			_ = removePrivateTree(l.primary.path, stageRel)
		}
	}()

	// Stream-copy payload byte-for-byte with 256 KiB bounded buffer.
	srcPayload, err := openPrivate(srcDir, m.PayloadName)
	if err != nil {
		return nil, err
	}
	defer srcPayload.Close()
	dstPayload, err := os.OpenFile(filepath.Join(stageDir, m.PayloadName), os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return nil, err
	}
	h := sha256.New()
	buf := make([]byte, streamBufSize)
	copyProgress := newV4PhaseProgress(ctx, "v4_copy_primary", m.PayloadSize)
	n, copyErr := io.CopyBuffer(progressWriter{dst: io.MultiWriter(&v4CountingWriter{w: dstPayload, res: res}, h), onWrite: copyProgress.add}, &contextReader{ctx: ctx, r: io.LimitReader(srcPayload, m.PayloadSize+1)}, buf)
	syncErr := dstPayload.Sync()
	closeErr := dstPayload.Close()
	if copyErr != nil || syncErr != nil || closeErr != nil {
		return nil, errors.Join(copyErr, syncErr, closeErr)
	}
	if n != m.PayloadSize || hex.EncodeToString(h.Sum(nil)) != m.PayloadSHA256 {
		return nil, incompatibleLibrary("copy_checksum_mismatch")
	}
	copyProgress.finish()
	if err = writePrivate(stageDir, "manifest.json", rawManifest); err != nil {
		return nil, err
	}
	if err = writePrivate(stageDir, "SHA256SUMS", rawSums); err != nil {
		return nil, err
	}
	if err = verifyV4MemberDirObserved(ctx, stageDir, srcObj.Digest, m.PayloadName, m.PayloadSize, m.PayloadSHA256, m.Compression, "v4_verify_primary"); err != nil {
		return nil, err
	}

	primObj := Object{
		ID:            uuid.NewString(),
		Kind:          "copy",
		StoreID:       l.primary.ID,
		DestinationID: "",
		ParentID:      srcObj.ID,
		Status:        "available",
		Digest:        srcObj.Digest,
		SizeBytes:     m.PayloadSize,
		BackupIDs:     []string{backupID},
		Layout:        ArchiveLayoutRecoveryV4,
		Compression:   m.Compression,
		StorageTier:   "primary",
		RecoveryPoint: srcObj.RecoveryPoint,
		Path:          srcObj.Path,
	}
	ReportProgress(ctx, ProgressObservation{Phase: "v4_publish_primary"})
	if err = l.publish(ctx, l.primary, op, primObj, nil); err != nil {
		return nil, err
	}
	committed = true

	l.serial.Lock()
	_ = l.upsertRecoveryPointManifestLocked(l.primary, srcObj.RecoveryPoint, m.Record.BatchID, m.Record.PlanID, "", RecoveryPointMember{
		ObjectID:         primObj.ID,
		BackupID:         backupID,
		WorkloadID:       m.Record.WorkloadID,
		WorkloadName:     m.Record.WorkloadName,
		ServerID:         m.Record.ServerID,
		TemplateID:       m.Record.TemplateID,
		TemplateVersion:  m.Record.Version,
		DeployedRevision: m.Record.DeployedRevision,
		MemberDir:        m.MemberDir,
		PayloadName:      m.PayloadName,
		Compression:      m.Compression,
		PayloadSize:      m.PayloadSize,
		PayloadSHA256:    m.PayloadSHA256,
		ManifestDigest:   srcObj.Digest,
		SizeBytes:        m.Record.SizeBytes,
		EntryCount:       m.Record.EntryCount,
	})
	l.serial.Unlock()

	if _, err = l.db.ExecContext(context.WithoutCancel(ctx), "UPDATE workload_backups SET dual_sync_status='synced' WHERE id=?", backupID); err != nil {
		return nil, err
	}
	return &primObj, nil
}

// v4PhaseProgress measures real bytes for a single stage. ReportProgress already
// throttles DB writes; the observer does not participate in authorization.
type v4PhaseProgress struct {
	ctx   context.Context
	phase string
	done  int64
	total *int64
	last  time.Time
}

func newV4PhaseProgress(ctx context.Context, phase string, total int64) *v4PhaseProgress {
	p := &v4PhaseProgress{ctx: ctx, phase: phase}
	if total > 0 {
		p.total = ptr64(total)
	}
	p.publish(true)
	return p
}
func (p *v4PhaseProgress) publish(force bool) {
	if p.phase == "" {
		return
	}
	if !force && time.Since(p.last) < time.Second {
		return
	}
	p.last = time.Now()
	reportProgress(p.ctx, ProgressObservation{Phase: p.phase, BytesDone: ptr64(p.done), BytesTotal: p.total}, force)
}
func (p *v4PhaseProgress) add(n int64) { p.done += n; p.publish(false) }
func (p *v4PhaseProgress) finish()     { p.publish(true) }

type v4ObservedReader struct {
	r io.Reader
	p *v4PhaseProgress
}

func (r v4ObservedReader) Read(b []byte) (int, error) {
	n, e := r.r.Read(b)
	if n > 0 {
		r.p.add(int64(n))
	}
	return n, e
}
func verifyV4MemberDir(ctx context.Context, dir, wantManifestDigest, payloadName string, wantSize int64, wantSHA, compression string) error {
	return verifyV4MemberDirObserved(ctx, dir, wantManifestDigest, payloadName, wantSize, wantSHA, compression, "")
}
func verifyV4MemberDirObserved(ctx context.Context, dir, wantManifestDigest, payloadName string, wantSize int64, wantSHA, compression, phase string) error {
	rawManifest, err := readPrivate(dir, "manifest.json", maxLibraryManifest)
	if err != nil || libraryDigest(rawManifest) != wantManifestDigest {
		return incompatibleLibrary("source_unverified")
	}
	rawSums, err := readPrivate(dir, "SHA256SUMS", 4096)
	if err != nil || string(rawSums) != string(formatSHA256Sums(wantSHA, payloadName, wantManifestDigest)) {
		return incompatibleLibrary("source_unverified")
	}
	f, err := openPrivate(dir, payloadName)
	if err != nil {
		return incompatibleLibrary("source_unverified")
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil || !st.Mode().IsRegular() || st.Size() != wantSize {
		return incompatibleLibrary("source_unverified")
	}
	h := sha256.New()
	buf := make([]byte, streamBufSize)
	hashPhase, structurePhase := "", ""
	if phase != "" {
		hashPhase = phase + "_hash"
		structurePhase = phase + "_structure"
	}
	hashProgress := newV4PhaseProgress(ctx, hashPhase, wantSize)
	n, err := io.CopyBuffer(progressWriter{dst: h, onWrite: hashProgress.add}, &contextReader{ctx: ctx, r: io.LimitReader(f, wantSize+1)}, buf)
	if err != nil || n != wantSize || hex.EncodeToString(h.Sum(nil)) != wantSHA {
		return incompatibleLibrary("source_unverified")
	}
	hashProgress.finish()
	if _, err = f.Seek(0, io.SeekStart); err != nil {
		return err
	}
	// TAR parsing can stop before padding/trailer; report real bytes read, not
	// a fictional 100% of the archive. The prior SHA pass covered every byte.
	structureProgress := newV4PhaseProgress(ctx, structurePhase, 0)
	var src io.Reader = v4ObservedReader{r: &contextReader{ctx: ctx, r: f}, p: structureProgress}
	if compression == "gzip" {
		gz, e := gzip.NewReader(src)
		if e != nil {
			return incompatibleLibrary("source_unverified")
		}
		defer gz.Close()
		src = gz
	}
	tr := tar.NewReader(src)
	for {
		hdr, e := tr.Next()
		if errors.Is(e, io.EOF) {
			break
		}
		if e != nil {
			return incompatibleLibrary("source_unverified")
		}
		if hdr.Typeflag != tar.TypeDir && hdr.Typeflag != tar.TypeReg {
			return incompatibleLibrary("unsafe_entry")
		}
	}
	structureProgress.finish()
	return nil
}

func (l *Library) upsertRecoveryPointManifestLocked(root *libraryRoot, rp, batchID, planID, tz string, member RecoveryPointMember) error {
	if root == nil || !isRecoveryPointDir(rp) {
		return nil
	}
	dir := filepath.Join(root.path, rp)
	rpm := RecoveryPointManifest{
		FormatVersion: archiveFormatVersionV4,
		Layout:        ArchiveLayoutRecoveryV4,
		StoreID:       root.ID,
		RecoveryPoint: rp,
		BatchID:       batchID,
		PlanID:        planID,
		Timezone:      tz,
		CreatedAt:     time.Now().UTC().Format(time.RFC3339),
		Members:       []RecoveryPointMember{},
	}
	if existing, err := readPrivate(dir, "manifest.json", maxLibraryManifest); err == nil {
		_ = json.Unmarshal(existing, &rpm)
	}
	rpm.FormatVersion = archiveFormatVersionV4
	rpm.Layout = ArchiveLayoutRecoveryV4
	rpm.StoreID = root.ID
	rpm.RecoveryPoint = rp
	found := false
	for i := range rpm.Members {
		if rpm.Members[i].ObjectID == member.ObjectID || rpm.Members[i].MemberDir == member.MemberDir {
			rpm.Members[i] = member
			found = true
			break
		}
	}
	if !found {
		rpm.Members = append(rpm.Members, member)
	}
	slices.SortFunc(rpm.Members, func(a, b RecoveryPointMember) int {
		return strings.Compare(a.MemberDir, b.MemberDir)
	})
	raw, err := json.MarshalIndent(rpm, "", "  ")
	if err != nil {
		return err
	}
	raw = append(raw, '\n')
	if _, statErr := os.Lstat(filepath.Join(dir, "manifest.json")); os.IsNotExist(statErr) {
		return writePrivate(dir, "manifest.json", raw)
	}
	return replacePrivate(dir, "manifest.json", raw)
}

func (l *Library) pruneRecoveryPointDirLocked(ctx context.Context, root *libraryRoot, rp, removedObjectID string) error {
	if root == nil || !isRecoveryPointDir(rp) {
		return nil
	}
	dir := filepath.Join(root.path, rp)
	if existing, err := readPrivate(dir, "manifest.json", maxLibraryManifest); err == nil {
		var rpm RecoveryPointManifest
		if json.Unmarshal(existing, &rpm) == nil {
			kept := make([]RecoveryPointMember, 0, len(rpm.Members))
			for _, m := range rpm.Members {
				if m.ObjectID != removedObjectID {
					kept = append(kept, m)
				}
			}
			if len(kept) > 0 {
				rpm.Members = kept
				if raw, e := json.MarshalIndent(rpm, "", "  "); e == nil {
					_ = replacePrivate(dir, "manifest.json", append(raw, '\n'))
				}
				return nil
			}
		}
	}
	// Only remove the recovery point directory when no live member remains in DB
	// and no undeleted subdirectory exists on disk.
	var live int
	if err := l.db.QueryRowContext(ctx, "SELECT count(*) FROM backup_objects WHERE store_id=? AND recovery_point=? AND id!=? AND status!='deleted'", root.ID, rp, removedObjectID).Scan(&live); err != nil || live > 0 {
		return err
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil
	}
	for _, e := range entries {
		if e.Name() != "manifest.json" {
			return nil
		}
	}
	return removePrivateTree(root.path, rp)
}

func (l *Library) loadV4Manifest(o Object) (*V4MemberManifest, string, error) {
	dir, err := l.objectDirectory(o)
	if err != nil {
		return nil, "", err
	}
	raw, err := readPrivate(dir, "manifest.json", maxLibraryManifest)
	if err != nil || libraryDigest(raw) != o.Digest {
		return nil, "", incompatibleLibrary("source_unverified")
	}
	var m V4MemberManifest
	if err = json.Unmarshal(raw, &m); err != nil || m.FormatVersion != archiveFormatVersionV4 || m.Layout != ArchiveLayoutRecoveryV4 {
		return nil, "", incompatibleLibrary("source_unverified")
	}
	return &m, dir, nil
}

func (l *Library) verifyV4Object(ctx context.Context, o Object, selected, extract string) (*manifest, error) {
	m, dir, err := l.loadV4Manifest(o)
	if err != nil {
		return nil, err
	}
	if selected != "" && m.Record.ID != selected {
		return nil, incompatibleLibrary("source_unverified")
	}
	if err = verifyV4MemberDir(ctx, dir, o.Digest, m.PayloadName, m.PayloadSize, m.PayloadSHA256, m.Compression); err != nil {
		return nil, err
	}
	if extract != "" {
		f, err := openPrivate(dir, m.PayloadName)
		if err != nil {
			return nil, err
		}
		defer f.Close()
		var src io.Reader = &contextReader{ctx: ctx, r: f}
		if m.Compression == "gzip" {
			gz, e := gzip.NewReader(src)
			if e != nil {
				return nil, incompatibleLibrary("source_unverified")
			}
			defer gz.Close()
			src = gz
		}
		payloadDir, err := makePrivateDir(extract, "payload")
		if err != nil {
			return nil, err
		}
		tr := tar.NewReader(src)
		buf := make([]byte, streamBufSize)
		for {
			hdr, e := tr.Next()
			if errors.Is(e, io.EOF) {
				break
			}
			if e != nil {
				return nil, incompatibleLibrary("source_unverified")
			}
			name := strings.TrimSuffix(hdr.Name, "/")
			if name == "" || !safeLibraryPath(name) {
				return nil, incompatibleLibrary("unsafe_entry")
			}
			if hdr.Typeflag == tar.TypeDir {
				if _, e = makePrivateDir(payloadDir, name); e != nil {
					return nil, e
				}
				continue
			}
			if hdr.Typeflag != tar.TypeReg {
				return nil, incompatibleLibrary("unsafe_entry")
			}
			parent := filepath.Dir(filepath.FromSlash(name))
			if parent != "." {
				if _, e = makePrivateDir(payloadDir, filepath.ToSlash(parent)); e != nil {
					return nil, e
				}
			}
			target := filepath.Join(payloadDir, filepath.FromSlash(name))
			mode := fs.FileMode(hdr.Mode & 0o777)
			if mode == 0 {
				mode = 0o600
			}
			out, e := os.OpenFile(target, os.O_CREATE|os.O_EXCL|os.O_WRONLY, mode&0o700)
			if e != nil {
				return nil, e
			}
			_, copyErr := io.CopyBuffer(out, &contextReader{ctx: ctx, r: io.LimitReader(tr, hdr.Size+1)}, buf)
			closeErr := out.Close()
			if copyErr != nil || closeErr != nil {
				return nil, errors.Join(copyErr, closeErr)
			}
		}
	}
	return &manifest{
		FormatVersion: archiveFormatVersionV4,
		StoreID:       m.StoreID,
		Record:        m.Record,
		Entries:       m.Entries,
	}, nil
}

func (l *Library) downloadV4Member(ctx context.Context, r *Record, o Object, target DownloadTarget, begin func(DownloadTarget) io.Writer) (err error) {
	holder := uuid.NewString()
	if err = l.hold(ctx, "download", holder, r.ID, o.ID); err != nil {
		return err
	}
	defer func() { err = errors.Join(err, l.release("download", holder)) }()
	m, dir, err := l.loadV4Manifest(o)
	if err != nil {
		return err
	}
	if m.Record.ID != r.ID {
		return incompatibleLibrary("source_unverified")
	}
	f, err := openPrivate(dir, m.PayloadName)
	if err != nil {
		return incompatibleLibrary("source_unverified")
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil || !st.Mode().IsRegular() || st.Size() != m.PayloadSize {
		return incompatibleLibrary("source_unverified")
	}
	dst := begin(target)
	if dst == nil {
		return invalidLibrary("download")
	}
	raw := &downloadTailWriter{dst: &contextWriter{ctx: ctx, w: dst}}
	h := sha256.New()
	buf := make([]byte, streamBufSize)
	n, err := io.CopyBuffer(io.MultiWriter(raw, h), &contextReader{ctx: ctx, r: io.LimitReader(f, m.PayloadSize+1)}, buf)
	if err != nil {
		return err
	}
	if n != m.PayloadSize || hex.EncodeToString(h.Sum(nil)) != m.PayloadSHA256 {
		return incompatibleLibrary("source_unverified")
	}
	if err = ctx.Err(); err != nil {
		return err
	}
	return raw.finish()
}

func (l *Library) downloadV4Files(ctx context.Context, r *Record, o Object, target DownloadTarget, begin func(DownloadTarget) io.Writer) (err error) {
	holder := uuid.NewString()
	if err = l.hold(ctx, "download", holder, r.ID, o.ID); err != nil {
		return err
	}
	defer func() { err = errors.Join(err, l.release("download", holder)) }()
	m, dir, err := l.loadV4Manifest(o)
	if err != nil {
		return err
	}
	f, err := openPrivate(dir, m.PayloadName)
	if err != nil {
		return incompatibleLibrary("source_unverified")
	}
	defer f.Close()
	var src io.Reader = &contextReader{ctx: ctx, r: f}
	if m.Compression == "gzip" {
		gz, e := gzip.NewReader(src)
		if e != nil {
			return incompatibleLibrary("source_unverified")
		}
		defer gz.Close()
		src = gz
	}
	dst := begin(target)
	if dst == nil {
		return invalidLibrary("download")
	}
	buf := make([]byte, streamBufSize)
	if target.Format == DownloadFormatRaw {
		tr := tar.NewReader(src)
		raw := &downloadTailWriter{dst: &contextWriter{ctx: ctx, w: dst}}
		for {
			hdr, e := tr.Next()
			if errors.Is(e, io.EOF) {
				break
			}
			if e != nil {
				return incompatibleLibrary("source_unverified")
			}
			if hdr.Typeflag == tar.TypeReg {
				if _, e = io.CopyBuffer(raw, tr, buf); e != nil {
					return e
				}
				return raw.finish()
			}
		}
		return incompatibleLibrary("source_unverified")
	}
	gzOut := gzip.NewWriter(&contextWriter{ctx: ctx, w: dst})
	twOut := tar.NewWriter(gzOut)
	tr := tar.NewReader(src)
	for {
		hdr, e := tr.Next()
		if errors.Is(e, io.EOF) {
			break
		}
		if e != nil {
			return incompatibleLibrary("source_unverified")
		}
		if err = twOut.WriteHeader(hdr); err != nil {
			return err
		}
		if hdr.Typeflag == tar.TypeReg {
			if _, e = io.CopyBuffer(twOut, tr, buf); e != nil {
				return e
			}
		}
	}
	if err = twOut.Close(); err != nil {
		return err
	}
	return gzOut.Close()
}
