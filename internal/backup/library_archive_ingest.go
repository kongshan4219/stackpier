package backup

import (
	"archive/tar"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"io"
	"os"
	"path"
	"path/filepath"
	"strings"

	"github.com/kongshan4219/stackpier/internal/apperr"
)

func archiveReasonErr(status int, code, msg, reason string) error {
	return apperr.New(status, code, msg, map[string]any{"reason": reason})
}

// Only a rejection of the verified payload is final. A transport or digest
// failure can have the same public reason but must remain retryable.
type archiveRejection struct{ error }

func (e archiveRejection) Unwrap() error { return e.error }

func rejectUnsafeEntry(message string) error {
	return archiveRejection{archiveReasonErr(409, apperr.CodeConflict, message, "unsafe_entry")}
}

// ArchiveRejectionReason returns the reason that can be persisted before ACK.
func ArchiveRejectionReason(err error) string {
	var rejected archiveRejection
	if errors.As(err, &rejected) {
		return libraryReason(rejected)
	}
	return ""
}

func normalizeTarPath(raw string) (string, bool) {
	if raw == "" || strings.Contains(raw, "\\") || strings.ContainsRune(raw, 0) {
		return "", false
	}
	name := raw
	for strings.HasPrefix(name, "./") {
		name = strings.TrimPrefix(name, "./")
	}
	name = strings.TrimSuffix(name, "/")
	if name == "" || name == "." {
		return ".", true
	}
	if strings.HasPrefix(name, "/") || !safeLibraryPath(name) {
		return "", false
	}
	return name, true
}

// SaveFromArchive streams a remote archive.tar.gz into the primary store's
// private staging directory, performs a full secondary security scan while
// unpacking into payload/ (blocking traversal, absolute paths, symlinks, hard
// links, devices/FIFOs/sockets, empty archives, entry-count overflow, and
// decompression bombs), removes the temporary tarball, and seals the record.
func (l *Library) SaveFromArchive(ctx context.Context, r Record, expectedArchiveSHA string, expectedArchiveSize, expectedUncompressedSize, maxBytes int64, fetch func(io.Writer) error) (*Record, error) {
	if err := l.ensureActiveV2(ctx); err != nil {
		return nil, err
	}
	if err := l.Ready(); err != nil {
		return nil, err
	}
	if !libraryUUID(r.AttemptID) || !libraryUUID(r.BatchID) || !libraryUUID(r.TemplateID) || !libraryUUID(r.WorkloadID) || !libraryUUID(r.ServerID) || r.PlanID != "" && !libraryUUID(r.PlanID) || r.Version < 1 {
		return nil, invalidLibrary("source")
	}
	if _, err := hex.DecodeString(expectedArchiveSHA); err != nil || len(expectedArchiveSHA) != 64 || strings.ToLower(expectedArchiveSHA) != expectedArchiveSHA || expectedArchiveSize <= 0 || expectedUncompressedSize < 0 {
		return nil, invalidLibrary("archive")
	}
	limits := l.effectiveLimits()
	effectiveMax := limits.MaxItemBytes
	if maxBytes > 0 && (effectiveMax == 0 || maxBytes < effectiveMax) {
		effectiveMax = maxBytes
	}
	if expectedArchiveSize > effectiveMax || expectedUncompressedSize > effectiveMax {
		return nil, archiveReasonErr(413, apperr.CodePayloadTooLarge, "备份归档体积超过限制", "size_limit")
	}
	r.SourceKind, r.SourceVerified, r.ArchiveDigest = "workload", true, expectedArchiveSHA

	if _, busy := l.uploads.LoadOrStore(r.AttemptID, true); busy {
		return nil, conflictLibrary("backup_in_use")
	}
	defer l.uploads.Delete(r.AttemptID)

	var prior string
	err := l.db.QueryRowContext(ctx, "SELECT id FROM workload_backups WHERE attempt_id=?", r.AttemptID).Scan(&prior)
	if err == nil {
		rd, e := l.Open(ctx, prior)
		if e != nil {
			return nil, e
		}
		defer rd.Close()
		saved := rd.Record
		if saved.SizeBytes != expectedUncompressedSize || r.BatchID != saved.BatchID || r.PlanID != saved.PlanID || r.WorkloadID != saved.WorkloadID ||
			r.ServerID != saved.ServerID || r.TemplateID != saved.TemplateID || r.DeployedRevision != saved.DeployedRevision ||
			r.Version != saved.Version || saved.ArchiveDigest != expectedArchiveSHA {
			return nil, conflictLibrary("request_mismatch")
		}
		return saved, nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return nil, err
	}

	ReportProgress(ctx, ProgressObservation{Phase: "waiting_fetch"})
	select {
	case l.fetching <- struct{}{}:
		defer func() { <-l.fetching }()
	case <-ctx.Done():
		return nil, ctx.Err()
	}

	dir, err := makePrivateDir(l.primary.path, ".staging/"+r.AttemptID)
	if err != nil {
		return nil, err
	}
	// Fresh staging extract on retry ensures no partial leftover payload files remain.
	_ = removePrivateTree(dir, "payload")
	_ = os.Remove(filepath.Join(dir, ".archive.tar.gz"))

	// The compressed archive and expanded payload coexist on disk during
	// extraction. Reserve each independently, using the sealed receipt's
	// uncompressed byte count rather than the gzip length.
	archiveReserve, err := l.reserve(l.primary, expectedArchiveSize, false)
	if err != nil {
		return nil, err
	}
	defer archiveReserve.release()
	payloadReserve, err := l.reserve(l.primary, expectedUncompressedSize, false)
	if err != nil {
		return nil, err
	}
	defer payloadReserve.release()

	archivePath := filepath.Join(dir, ".archive.tar.gz")
	tmpFile, err := os.OpenFile(archivePath, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
	if err != nil {
		return nil, err
	}
	hasher := sha256.New()
	var written int64
	limitedWriter := &boundedHashWriter{
		w:     io.MultiWriter(tmpFile, hasher),
		limit: expectedArchiveSize,
		n:     &written,
	}
	ReportProgress(ctx, ProgressObservation{Phase: "fetch_precheck"})
	reportFetch := func(force bool) {
		reportProgress(ctx, ProgressObservation{Phase: "fetching", BytesDone: ptr64(written), BytesTotal: ptr64(expectedArchiveSize)}, force)
	}
	fetchErr := fetch(progressWriter{dst: limitedWriter, onWrite: func(int64) { reportFetch(false) }})
	if written > 0 || fetchErr == nil {
		reportFetch(true)
	}
	closeErr := tmpFile.Close()
	if fetchErr != nil {
		_ = os.Remove(archivePath)
		return nil, fetchErr
	}
	if closeErr != nil {
		_ = os.Remove(archivePath)
		return nil, closeErr
	}
	if written != expectedArchiveSize || hex.EncodeToString(hasher.Sum(nil)) != expectedArchiveSHA {
		_ = os.Remove(archivePath)
		return nil, archiveReasonErr(409, apperr.CodeConflict, "备份归档摘要或长度不匹配", "unsafe_entry")
	}

	ReportProgress(ctx, ProgressObservation{Phase: "extracting", BytesDone: ptr64(0), BytesTotal: ptr64(expectedUncompressedSize), EntriesDone: ptr64(0), EntriesTotal: expectedProgressEntries(ctx)})
	// The completed archive's bytes are now accounted for by filesystem free
	// space; release its outstanding reservation before writing the payload.
	archiveReserve.release()
	entries, err := extractVerifiedTarGz(ctx, archivePath, dir, effectiveMax, expectedUncompressedSize, limits.MaxEntries, payloadReserve.take)
	_ = os.Remove(archivePath)
	if err != nil {
		_ = removePrivateTree(dir, "payload")
		return nil, err
	}
	ReportProgress(ctx, ProgressObservation{Phase: "ingesting"})
	return l.seal(ctx, r.AttemptID, r, entries)
}

type boundedHashWriter struct {
	w     io.Writer
	limit int64
	n     *int64
}

func (b *boundedHashWriter) Write(p []byte) (int, error) {
	if int64(len(p)) > b.limit-*b.n {
		return 0, archiveReasonErr(413, apperr.CodePayloadTooLarge, "备份归档体积超过限制", "size_limit")
	}
	n, err := b.w.Write(p)
	*b.n += int64(n)
	return n, err
}

func extractVerifiedTarGz(ctx context.Context, archivePath, stageDir string, maxBytes, expectedUncompressedSize int64, maxEntries int, take func(int64) error) ([]Entry, error) {
	f, err := os.Open(archivePath)
	if err != nil {
		return nil, err
	}
	defer f.Close()

	gzr, err := gzip.NewReader(f)
	if err != nil {
		return nil, archiveReasonErr(409, apperr.CodeConflict, "无法解析备份归档", "unsafe_entry")
	}
	defer gzr.Close()

	tr := tar.NewReader(gzr)
	seen := make(map[string]string)
	entries := make([]Entry, 0)
	var totalBytes int64
	reportExtract := func(force bool) {
		reportProgress(ctx, ProgressObservation{Phase: "extracting", BytesDone: ptr64(totalBytes), BytesTotal: ptr64(expectedUncompressedSize), EntriesDone: ptr64(int64(len(entries))), EntriesTotal: expectedProgressEntries(ctx)}, force)
	}

	if _, err := makePrivateDir(stageDir, "payload"); err != nil {
		return nil, err
	}

	for {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		hdr, err := tr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return nil, archiveReasonErr(409, apperr.CodeConflict, "读取备份归档失败", "unsafe_entry")
		}
		rel, ok := normalizeTarPath(hdr.Name)
		if !ok {
			return nil, rejectUnsafeEntry("备份归档包含非法路径")
		}
		if rel == "." && hdr.Typeflag == tar.TypeDir {
			continue
		}
		if rel == "." || (hdr.Typeflag != tar.TypeReg && hdr.Typeflag != tar.TypeDir) {
			return nil, rejectUnsafeEntry("备份归档包含不安全条目类型")
		}
		if len(entries) >= maxEntries {
			return nil, archiveReasonErr(413, apperr.CodePayloadTooLarge, "备份文件数超过限制", "entry_limit")
		}
		key := strings.ToLower(rel)
		if seen[key] != "" {
			return nil, rejectUnsafeEntry("备份归档包含重复路径")
		}
		for parent := path.Dir(key); parent != "."; parent = path.Dir(parent) {
			if seen[parent] == "file" {
				return nil, rejectUnsafeEntry("备份归档路径结构冲突")
			}
		}

		mode := uint32(hdr.Mode & 0o777)
		switch hdr.Typeflag {
		case tar.TypeDir:
			if _, err := makePrivateDir(stageDir, "payload/"+rel); err != nil {
				return nil, err
			}
			seen[key] = "directory"
			entries = append(entries, Entry{Path: rel, Type: "directory", Mode: mode})
		case tar.TypeReg:
			if hdr.Size < 0 || hdr.Size > maxBytes-totalBytes {
				return nil, archiveReasonErr(413, apperr.CodePayloadTooLarge, "备份解压体积超过限制", "size_limit")
			}
			if hdr.Size > expectedUncompressedSize-totalBytes {
				// An inconsistent receipt must remain retryable and never authorize
				// remote cleanup, even when the compressed digest is correct.
				return nil, archiveReasonErr(409, apperr.CodeConflict, "备份归档解压长度与回执不匹配", "unsafe_entry")
			}
			parentDir, err := makePrivateDir(stageDir, path.Dir("payload/"+rel))
			if err != nil {
				return nil, err
			}
			dstPath := filepath.Join(parentDir, path.Base(rel))
			outFile, err := os.OpenFile(dstPath, os.O_CREATE|os.O_WRONLY|os.O_EXCL, 0o600)
			if err != nil {
				return nil, archiveReasonErr(409, apperr.CodeConflict, "备份归档写入失败", "unsafe_entry")
			}
			hasher := sha256.New()
			var fileBytes int64
			buf := make([]byte, 32*1024)
			for {
				nr, er := tr.Read(buf)
				if nr > 0 {
					if int64(nr) > maxBytes-totalBytes {
						outFile.Close()
						return nil, archiveReasonErr(413, apperr.CodePayloadTooLarge, "备份解压体积超过限制", "size_limit")
					}
					if take != nil {
						if te := take(int64(nr)); te != nil {
							outFile.Close()
							return nil, te
						}
					}
					if nw, ew := outFile.Write(buf[:nr]); ew != nil || nw != nr {
						outFile.Close()
						return nil, archiveReasonErr(500, apperr.CodeInternalError, "写入解压文件失败", "store_unavailable")
					}
					hasher.Write(buf[:nr])
					fileBytes += int64(nr)
					totalBytes += int64(nr)
					reportExtract(false)
				}
				if er != nil {
					if errors.Is(er, io.EOF) {
						break
					}
					outFile.Close()
					return nil, archiveReasonErr(409, apperr.CodeConflict, "解压备份归档失败", "unsafe_entry")
				}
			}
			if err := outFile.Close(); err != nil {
				return nil, err
			}
			seen[key] = "file"
			entries = append(entries, Entry{
				Path:   rel,
				Type:   "file",
				SHA256: hex.EncodeToString(hasher.Sum(nil)),
				Size:   fileBytes,
				Mode:   mode,
			})
		}
		reportExtract(false)
	}
	reportExtract(true)

	if len(entries) == 0 {
		return nil, archiveRejection{incompatibleLibrary("empty_backup")}
	}
	if totalBytes != expectedUncompressedSize {
		return nil, archiveReasonErr(409, apperr.CodeConflict, "备份归档解压长度与回执不匹配", "unsafe_entry")
	}
	return entries, nil
}

// WriteTarGz deterministically packs the reader's verified payload/ entries
// into a gzip-compressed tar stream, returning its SHA-256 hex digest and size.
func (r *Reader) WriteTarGz(dst io.Writer, maxBytes int64) (string, int64, error) {
	return r.writeTarGz(context.Background(), dst, maxBytes, false, true)
}

func (r *Reader) writeTarGz(ctx context.Context, dst io.Writer, maxBytes int64, verifyEntrySHA256, needOutputDigest bool) (string, int64, error) {
	if r == nil || dst == nil {
		return "", 0, invalidLibrary("archive")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return "", 0, err
	}
	var out io.Writer = &contextWriter{ctx: ctx, w: dst}
	var hasher io.Writer
	var sumHash interface{ Sum([]byte) []byte }
	if needOutputDigest {
		h := sha256.New()
		hasher = h
		sumHash = h
		out = io.MultiWriter(out, hasher)
	}
	var written int64
	counter := &countingWriter{w: out, limit: maxBytes, n: &written}
	gzw := gzip.NewWriter(counter)
	tw := tar.NewWriter(gzw)

	sorted := sortEntries(r.Entries)
	copyBuf := make([]byte, 32*1024)
	fileHash := sha256.New()
	for _, e := range sorted {
		if err := ctx.Err(); err != nil {
			return "", 0, err
		}
		if e.Type == "directory" {
			mode := int64(e.Mode & 0o777)
			if mode == 0 {
				mode = 0o700
			}
			if err := tw.WriteHeader(&tar.Header{
				Name:     e.Path + "/",
				Mode:     mode,
				Typeflag: tar.TypeDir,
			}); err != nil {
				return "", 0, err
			}
			continue
		}
		f, err := r.OpenFile("payload", e.Path)
		if err != nil {
			return "", 0, err
		}
		mode := int64(e.Mode & 0o777)
		if mode == 0 {
			mode = 0o600
		}
		if err := tw.WriteHeader(&tar.Header{
			Name:     e.Path,
			Size:     e.Size,
			Mode:     mode,
			Typeflag: tar.TypeReg,
		}); err != nil {
			f.Close()
			return "", 0, err
		}
		var targetWriter io.Writer = tw
		if verifyEntrySHA256 {
			fileHash.Reset()
			targetWriter = io.MultiWriter(tw, fileHash)
		}
		n, copyErr := io.CopyBuffer(targetWriter, &contextReader{ctx: ctx, r: io.LimitReader(f, e.Size+1)}, copyBuf)
		closeErr := f.Close()
		if copyErr != nil {
			return "", 0, copyErr
		}
		if closeErr != nil {
			return "", 0, closeErr
		}
		if n != e.Size {
			return "", 0, incompatibleLibrary("source_unverified")
		}
		if verifyEntrySHA256 && hex.EncodeToString(fileHash.Sum(nil)) != e.SHA256 {
			return "", 0, incompatibleLibrary("source_unverified")
		}
	}
	if err := ctx.Err(); err != nil {
		return "", 0, err
	}
	if err := tw.Close(); err != nil {
		return "", 0, err
	}
	if err := gzw.Close(); err != nil {
		return "", 0, err
	}
	if sumHash == nil {
		return "", written, nil
	}
	return hex.EncodeToString(sumHash.Sum(nil)), written, nil
}

type contextWriter struct {
	ctx context.Context
	w   io.Writer
}

func (c *contextWriter) Write(p []byte) (int, error) {
	if err := c.ctx.Err(); err != nil {
		return 0, err
	}
	return c.w.Write(p)
}

type contextReader struct {
	ctx context.Context
	r   io.Reader
}

func (c *contextReader) Read(p []byte) (int, error) {
	if err := c.ctx.Err(); err != nil {
		return 0, err
	}
	return c.r.Read(p)
}

type countingWriter struct {
	w     io.Writer
	limit int64
	n     *int64
}

func (c *countingWriter) Write(p []byte) (int, error) {
	if c.limit > 0 && int64(len(p)) > c.limit-*c.n {
		return 0, archiveReasonErr(413, apperr.CodePayloadTooLarge, "备份归档体积超过限制", "size_limit")
	}
	n, err := c.w.Write(p)
	*c.n += int64(n)
	return n, err
}
