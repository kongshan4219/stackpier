package backup

import (
	"archive/tar"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"os"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/google/uuid"
)

// downloadArchive keeps the existing business-file export semantics for both
// legacy combined archives and new independent-member archives, without
// expanding payloads into .staging.
func (l *Library) downloadArchive(ctx context.Context, r *Record, o Object, target DownloadTarget, begin func(DownloadTarget) io.Writer) (err error) {
	holder := uuid.NewString()
	if err = l.hold(ctx, "download", holder, r.ID, o.ID); err != nil {
		return err
	}
	defer func() { err = errors.Join(err, l.release("download", holder)) }()
	dir, err := l.objectDirectory(o)
	if err != nil {
		return err
	}

	var raw *downloadTailWriter
	var gz *gzip.Writer
	var tw *tar.Writer
	// The full compressed digest has already been verified before this
	// callback. Recheck the selected manifest against the token target.
	visitor := &archiveVisitor{
		manifest: func(m *manifest) error {
			actual, e := resolveDownloadTarget(r.ID, m.Entries)
			if e != nil {
				return e
			}
			if actual != target {
				return incompatibleLibrary("source_unverified")
			}
			if target.Format == DownloadFormatRaw && target.SizeBytes == 0 {
				// A zero-length response must not start before verification.
				return nil
			}
			dst := begin(actual)
			if dst == nil {
				return invalidLibrary("download")
			}
			stream := &contextWriter{ctx: ctx, w: dst}
			if actual.Format == DownloadFormatRaw {
				raw = &downloadTailWriter{dst: stream}
			} else {
				gz = gzip.NewWriter(stream)
				tw = tar.NewWriter(gz)
			}
			return nil
		},
		entry: func(e Entry) (io.Writer, error) {
			if target.Format == DownloadFormatRaw {
				if raw == nil {
					return io.Discard, nil
				}
				return raw, nil
			}
			mode := int64(e.Mode & 0o777)
			header := &tar.Header{Name: e.Path, Mode: mode, Size: e.Size, Typeflag: tar.TypeReg}
			if e.Type == "directory" {
				header.Name += "/"
				header.Typeflag = tar.TypeDir
				if header.Mode == 0 {
					header.Mode = 0o700
				}
			} else if header.Mode == 0 {
				header.Mode = 0o600
			}
			if err := tw.WriteHeader(header); err != nil {
				return nil, err
			}
			return tw, nil
		},
	}
	if _, err = l.scanArchive(ctx, dir, o, r.ID, "", visitor); err != nil {
		return err
	}
	if err = ctx.Err(); err != nil {
		return err
	}
	if raw != nil {
		return raw.finish()
	}
	if target.Format == DownloadFormatRaw {
		if begin(target) == nil {
			return invalidLibrary("download")
		}
		return nil
	}
	if err = tw.Close(); err != nil {
		return err
	}
	return gz.Close()
}

func sanitizeMemberFilename(workloadName, backupID, compression string) (string, error) {
	ext := memberArchiveExt(compression)
	var b strings.Builder
	lastDash := false
	runes := 0
	for _, r := range strings.TrimSpace(workloadName) {
		if runes >= 64 {
			break
		}
		if r == '/' || r == '\\' || r == ':' || r == '*' || r == '?' || r == '"' || r == '<' || r == '>' || r == '|' || unicode.IsControl(r) {
			if !lastDash && b.Len() > 0 {
				b.WriteByte('-')
				lastDash = true
				runes++
			}
			continue
		}
		b.WriteRune(r)
		lastDash = r == '-'
		runes++
	}
	clean := strings.Trim(b.String(), " .-")
	shortID := backupID
	if len(shortID) > 8 {
		shortID = shortID[:8]
	}
	candidate := backupID + ext
	if clean != "" && utf8.ValidString(clean) {
		candidate = clean + "-" + shortID + ext
	}
	return safeDownloadFilename(candidate)
}

func resolveArchiveMemberTarget(r *Record, item archiveMember) (DownloadTarget, error) {
	workloadName := item.WorkloadName
	if workloadName == "" {
		workloadName = r.WorkloadName
	}
	name, err := sanitizeMemberFilename(workloadName, r.ID, item.Compression)
	if err != nil {
		return DownloadTarget{}, err
	}
	if item.Compression == "gzip" {
		return DownloadTarget{
			Filename:    name,
			Format:      DownloadFormatTarGz,
			ContentType: "application/gzip",
			SizeBytes:   item.ArchiveSize,
		}, nil
	}
	return DownloadTarget{
		Filename:    name,
		Format:      DownloadFormatTar,
		ContentType: "application/x-tar",
		SizeBytes:   item.ArchiveSize,
	}, nil
}

// downloadArchiveMember streams a single persisted independent member archive
// directly from disk without decompressing, recompressing, or reading any
// sibling members. The final byte is held back until exact length and SHA-256
// match the verified group manifest.
func (l *Library) downloadArchiveMember(ctx context.Context, r *Record, o Object, target DownloadTarget, begin func(DownloadTarget) io.Writer) (err error) {
	holder := uuid.NewString()
	if err = l.hold(ctx, "download", holder, r.ID, o.ID); err != nil {
		return err
	}
	defer func() { err = errors.Join(err, l.release("download", holder)) }()
	dir, err := l.objectDirectory(o)
	if err != nil {
		return err
	}
	d, _, err := archiveDescriptor(dir, o)
	if err != nil || !d.isIndependent() || d.StoreID != l.primary.ID {
		return incompatibleLibrary("source_unverified")
	}
	item, ok := d.findMember(r.ID)
	if !ok || item.Digest != r.ManifestDigest {
		return incompatibleLibrary("source_unverified")
	}
	if _, err = l.verifyIndependentMetadata(ctx, dir, d, r.ID); err != nil {
		return err
	}
	actual, err := resolveArchiveMemberTarget(r, item)
	if err != nil {
		return err
	}
	if actual != target {
		return incompatibleLibrary("source_unverified")
	}
	f, err := openPrivate(dir, item.ArchivePath)
	if err != nil {
		return incompatibleLibrary("source_unverified")
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil || !st.Mode().IsRegular() || st.Size() != item.ArchiveSize {
		return incompatibleLibrary("source_unverified")
	}
	dst := begin(actual)
	if dst == nil {
		return invalidLibrary("download")
	}
	raw := &downloadTailWriter{dst: &contextWriter{ctx: ctx, w: dst}}
	h := sha256.New()
	buf := make([]byte, 32*1024)
	n, err := io.CopyBuffer(io.MultiWriter(raw, h), &contextReader{ctx: ctx, r: io.LimitReader(f, item.ArchiveSize+1)}, buf)
	if err != nil {
		return err
	}
	if n != item.ArchiveSize || hex.EncodeToString(h.Sum(nil)) != item.ArchiveSHA256 {
		return incompatibleLibrary("source_unverified")
	}
	if err = ctx.Err(); err != nil {
		return err
	}
	return raw.finish()
}

type ObjectDownloadInput struct {
	Token string `json:"confirm_token,omitempty"`
}

func (l *Library) objectDownloadScope(ctx context.Context, objectID string) (map[string]any, *Object, archiveManifest, DownloadTarget, error) {
	if !libraryUUID(objectID) {
		return nil, nil, archiveManifest{}, DownloadTarget{}, invalidLibrary("object_id")
	}
	o, err := l.Object(ctx, objectID)
	if err != nil {
		return nil, nil, archiveManifest{}, DownloadTarget{}, err
	}
	if o.Kind != "archive" && o.Kind != "copy" {
		return nil, nil, archiveManifest{}, DownloadTarget{}, invalidLibrary("object_id")
	}
	if o.Layout == ArchiveLayoutRecoveryV4 || o.RecoveryPoint != "" {
		vm, _, vmErr := l.loadV4Manifest(*o)
		if vmErr != nil {
			return nil, o, archiveManifest{}, DownloadTarget{}, vmErr
		}
		scope := map[string]any{
			"object_id":       o.ID,
			"object_digest":   o.Digest,
			"destination_id":  o.DestinationID,
			"store_id":        o.StoreID,
			"backup_ids":      o.BackupIDs,
			"size_bytes":      o.SizeBytes,
			"archive_layout":  ArchiveLayoutRecoveryV4,
			"recovery_point":  vm.RecoveryPoint,
			"compression":     vm.Compression,
			"member_count":    1,
		}
		name, e := safeDownloadFilename(vm.RecoveryPoint + "-" + vm.MemberDir + ".tar")
		if e != nil {
			return scope, o, archiveManifest{}, DownloadTarget{}, e
		}
		target := DownloadTarget{Filename: name, Format: DownloadFormatTar, ContentType: "application/x-tar", SizeBytes: -1}
		scope["download_filename"] = target.Filename
		scope["download_format"] = target.Format
		return scope, o, archiveManifest{FormatVersion: archiveFormatVersionV4, Layout: ArchiveLayoutRecoveryV4, Compression: vm.Compression}, target, nil
	}
	scope := map[string]any{
		"object_id":      o.ID,
		"object_digest":  o.Digest,
		"destination_id": o.DestinationID,
		"store_id":       o.StoreID,
		"backup_ids":     o.BackupIDs,
		"size_bytes":     o.SizeBytes,
	}
	if err = l.Ready(); err != nil {
		return scope, o, archiveManifest{}, DownloadTarget{}, err
	}
	if o.Status != "available" {
		return scope, o, archiveManifest{}, DownloadTarget{}, incompatibleLibrary("source_unverified")
	}
	dir, err := l.objectDirectory(*o)
	if err != nil {
		return scope, o, archiveManifest{}, DownloadTarget{}, err
	}
	d, _, err := archiveDescriptor(dir, *o)
	if err != nil {
		return scope, o, archiveManifest{}, DownloadTarget{}, err
	}
	if d.isIndependent() {
		if _, err := l.verifyIndependentMetadata(ctx, dir, d, ""); err != nil {
			return scope, o, archiveManifest{}, DownloadTarget{}, err
		}
	}
	scope["archive_layout"] = d.layoutName()
	scope["compression"] = d.Compression
	scope["member_count"] = len(d.Members)

	var target DownloadTarget
	if d.isIndependent() {
		name, e := safeDownloadFilename(d.ArchiveID + ".tar")
		if e != nil {
			return scope, o, archiveManifest{}, DownloadTarget{}, e
		}
		target = DownloadTarget{
			Filename:    name,
			Format:      DownloadFormatTar,
			ContentType: "application/x-tar",
			SizeBytes:   -1,
		}
		scope["archive_id"] = d.ArchiveID
	} else {
		name, e := safeDownloadFilename(o.ID + memberArchiveExt(d.Compression))
		if e != nil {
			return scope, o, archiveManifest{}, DownloadTarget{}, e
		}
		format, contentType := DownloadFormatTar, "application/x-tar"
		if d.Compression == "gzip" {
			format, contentType = DownloadFormatTarGz, "application/gzip"
		}
		target = DownloadTarget{
			Filename:    name,
			Format:      format,
			ContentType: contentType,
			SizeBytes:   d.Size,
		}
		scope["download_size_bytes"] = target.SizeBytes
	}
	scope["download_filename"] = target.Filename
	scope["download_format"] = target.Format
	return scope, o, d, target, nil
}

func (l *Library) PreviewObjectDownload(ctx context.Context, objectID string) (map[string]any, error) {
	scope, o, _, _, err := l.objectDownloadScope(ctx, objectID)
	if o == nil {
		return nil, err
	}
	return Preview("download_object", scope, previewIssues(err), plainWarnings(false)), nil
}

// DownloadObject streams an entire archive/copy group. For the independent
// member layout it emits a streaming .tar containing the verified group
// manifest, each member's original manifest, and each member's raw compressed
// archive bytes without decompressing or recompressing. For legacy combined
// archives it streams the verified legacy archive bytes directly.
func (l *Library) DownloadObject(ctx context.Context, objectID string, in ObjectDownloadInput, begin func(DownloadTarget) io.Writer) (err error) {
	scope, o, _, target, err := l.objectDownloadScope(ctx, objectID)
	if err != nil {
		return err
	}
	if err = Confirm("download_object", scope, in.Token); err != nil {
		return err
	}
	op := uuid.NewString()
	for _, bid := range o.BackupIDs {
		if err = libraryEvent(ctx, l.db, op, bid, "download_group", "started"); err != nil {
			return err
		}
	}
	defer func() {
		result := "completed"
		if err != nil {
			result = "failed"
		}
		for _, bid := range o.BackupIDs {
			err = errors.Join(err, libraryEvent(context.WithoutCancel(ctx), l.db, op, bid, "download_group", result))
		}
	}()

	holder := uuid.NewString()
	for _, bid := range o.BackupIDs {
		if err = l.hold(ctx, "download", holder, bid, o.ID); err != nil {
			_ = l.release("download", holder)
			return err
		}
	}
	defer func() { err = errors.Join(err, l.release("download", holder)) }()

	if o.Layout == ArchiveLayoutRecoveryV4 || o.RecoveryPoint != "" {
		vm, dir, vmErr := l.loadV4Manifest(*o)
		if vmErr != nil {
			return vmErr
		}
		rawManifest, err := readPrivate(dir, "manifest.json", maxLibraryManifest)
		if err != nil {
			return err
		}
		rawSums, err := readPrivate(dir, "SHA256SUMS", 4096)
		if err != nil {
			return err
		}
		dst := begin(target)
		if dst == nil {
			return invalidLibrary("download")
		}
		tw := tar.NewWriter(&contextWriter{ctx: ctx, w: dst})
		prefix := vm.MemberDir + "/"
		for _, pair := range []struct {
			name string
			data []byte
		}{
			{prefix + "manifest.json", rawManifest},
			{prefix + "SHA256SUMS", rawSums},
		} {
			if err = tw.WriteHeader(&tar.Header{Name: pair.name, Mode: 0o600, Size: int64(len(pair.data)), Typeflag: tar.TypeReg}); err != nil {
				return err
			}
			if _, err = tw.Write(pair.data); err != nil {
				return err
			}
		}
		buf := make([]byte, streamBufSize)
		if err = streamVerifiedTarFile(ctx, tw, dir, vm.PayloadName, vm.PayloadSize, vm.PayloadSHA256, buf); err != nil {
			return err
		}
		return tw.Close()
	}
	dir, err := l.objectDirectory(*o)
	if err != nil {
		return err
	}
	d, rawManifest, err := archiveDescriptor(dir, *o)
	if err != nil {
		return err
	}
	if d.isLegacy() {
		f, err := openPrivate(dir, archiveName(d.Compression))
		if err != nil {
			return incompatibleLibrary("source_unverified")
		}
		defer f.Close()
		st, err := f.Stat()
		if err != nil || !st.Mode().IsRegular() || st.Size() != d.Size {
			return incompatibleLibrary("source_unverified")
		}
		dst := begin(target)
		if dst == nil {
			return invalidLibrary("download")
		}
		raw := &downloadTailWriter{dst: &contextWriter{ctx: ctx, w: dst}}
		h := sha256.New()
		buf := make([]byte, 32*1024)
		n, err := io.CopyBuffer(io.MultiWriter(raw, h), &contextReader{ctx: ctx, r: io.LimitReader(f, d.Size+1)}, buf)
		if err != nil {
			return err
		}
		if n != d.Size || hex.EncodeToString(h.Sum(nil)) != d.SHA256 {
			return incompatibleLibrary("source_unverified")
		}
		if err = ctx.Err(); err != nil {
			return err
		}
		return raw.finish()
	}

	if _, err = l.verifyIndependentMetadata(ctx, dir, d, ""); err != nil {
		return err
	}
	// Pre-flight check that every member manifest and compressed file exists
	// with the declared size before sending HTTP 200 headers.
	for _, item := range d.Members {
		mst, e := os.Lstat(privateJoinUnchecked(dir, item.ManifestPath))
		if e != nil || !mst.Mode().IsRegular() || mst.Size() != item.ManifestSize {
			return incompatibleLibrary("source_unverified")
		}
		ast, e := os.Lstat(privateJoinUnchecked(dir, item.ArchivePath))
		if e != nil || !ast.Mode().IsRegular() || ast.Size() != item.ArchiveSize {
			return incompatibleLibrary("source_unverified")
		}
	}

	dst := begin(target)
	if dst == nil {
		return invalidLibrary("download")
	}
	tw := tar.NewWriter(&contextWriter{ctx: ctx, w: dst})
	if err = tw.WriteHeader(&tar.Header{
		Name:     "manifest.json",
		Mode:     0o600,
		Size:     int64(len(rawManifest)),
		Typeflag: tar.TypeReg,
	}); err != nil {
		return err
	}
	if _, err = tw.Write(rawManifest); err != nil {
		return err
	}
	buf := make([]byte, 32*1024)
	for _, item := range d.Members {
		if err = ctx.Err(); err != nil {
			return err
		}
		if err = streamVerifiedTarFile(ctx, tw, dir, item.ManifestPath, item.ManifestSize, item.Digest, buf); err != nil {
			return err
		}
		if err = streamVerifiedTarFile(ctx, tw, dir, item.ArchivePath, item.ArchiveSize, item.ArchiveSHA256, buf); err != nil {
			return err
		}
	}
	return tw.Close()
}

func privateJoinUnchecked(dir, rel string) string {
	return dir + string(os.PathSeparator) + strings.ReplaceAll(rel, "/", string(os.PathSeparator))
}

func streamVerifiedTarFile(ctx context.Context, tw *tar.Writer, dir, relPath string, expectedSize int64, expectedSHA string, buf []byte) error {
	f, err := openPrivate(dir, relPath)
	if err != nil {
		return incompatibleLibrary("source_unverified")
	}
	defer f.Close()
	if err = tw.WriteHeader(&tar.Header{
		Name:     relPath,
		Mode:     0o600,
		Size:     expectedSize,
		Typeflag: tar.TypeReg,
	}); err != nil {
		return err
	}
	h := sha256.New()
	n, err := io.CopyBuffer(io.MultiWriter(tw, h), &contextReader{ctx: ctx, r: io.LimitReader(f, expectedSize+1)}, buf)
	if err != nil {
		return err
	}
	if n != expectedSize || hex.EncodeToString(h.Sum(nil)) != expectedSHA {
		return incompatibleLibrary("source_unverified")
	}
	return nil
}

// HTTP raw downloads advertise the exact Content-Length. Holding back one
// byte until ALL archive checks succeed prevents a malformed or changed
// archive from appearing complete if a later member or trailer is invalid.
type downloadTailWriter struct {
	dst     io.Writer
	tail    byte
	pending bool
}

func (w *downloadTailWriter) Write(p []byte) (int, error) {
	if len(p) == 0 {
		return 0, nil
	}
	if w.pending {
		if err := w.finish(); err != nil {
			return 0, err
		}
	}
	n, err := w.dst.Write(p[:len(p)-1])
	if err != nil {
		return n, err
	}
	if n != len(p)-1 {
		return n, io.ErrShortWrite
	}
	w.tail, w.pending = p[len(p)-1], true
	return len(p), nil
}
func (w *downloadTailWriter) finish() error {
	if !w.pending {
		return nil
	}
	n, err := w.dst.Write([]byte{w.tail})
	if err != nil {
		return err
	}
	if n != 1 {
		return io.ErrShortWrite
	}
	w.pending = false
	return nil
}
