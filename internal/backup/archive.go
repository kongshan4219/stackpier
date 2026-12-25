package backup

import (
	"archive/tar"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"

	"github.com/google/uuid"
)

const (
	archiveFormatVersionIndependent = 3
	ArchiveLayoutCombinedLegacy     = "combined_legacy"
	ArchiveLayoutIndependentMembers = "independent_members"
)

type archiveManifest struct {
	FormatVersion int             `json:"format_version"`
	Layout        string          `json:"layout,omitempty"`
	ArchiveID     string          `json:"archive_id,omitempty"`
	PlanID        string          `json:"plan_id,omitempty"`
	BatchID       string          `json:"batch_id,omitempty"`
	RuleID        string          `json:"rule_id,omitempty"`
	StoreID       string          `json:"store_id,omitempty"`
	Compression   string          `json:"compression"`
	Members       []archiveMember `json:"members"`
	Size          int64           `json:"size"`
	SHA256        string          `json:"sha256,omitempty"`
}

type archiveMember struct {
	ID               string `json:"backup_id"`
	WorkloadID       string `json:"workload_id,omitempty"`
	WorkloadName     string `json:"workload_name,omitempty"`
	TemplateID       string `json:"template_id,omitempty"`
	TemplateVersion  int64  `json:"template_version,omitempty"`
	DeployedRevision int64  `json:"deployed_revision,omitempty"`
	ArchivePath      string `json:"archive_path,omitempty"`
	ManifestPath     string `json:"manifest_path,omitempty"`
	Compression      string `json:"compression,omitempty"`
	ArchiveSize      int64  `json:"archive_size,omitempty"`
	ArchiveSHA256    string `json:"archive_sha256,omitempty"`
	Digest           string `json:"manifest_digest"`
	ManifestSize     int64  `json:"manifest_size,omitempty"`
	SizeBytes        int64  `json:"size_bytes,omitempty"`
	EntryCount       int    `json:"entry_count,omitempty"`
}

func (d archiveManifest) isIndependent() bool {
	return d.FormatVersion == archiveFormatVersionIndependent && d.Layout == ArchiveLayoutIndependentMembers
}

func (d archiveManifest) isLegacy() bool {
	return (d.FormatVersion == backupFormatVersionV1 || d.FormatVersion == backupFormatVersionV2) && d.Layout == ""
}

func (d archiveManifest) layoutName() string {
	if d.isIndependent() {
		return ArchiveLayoutIndependentMembers
	}
	return ArchiveLayoutCombinedLegacy
}

func archiveName(compression string) string {
	if compression == "gzip" {
		return "payload.tar.gz"
	}
	return "payload.tar"
}

func memberArchiveExt(compression string) string {
	if compression == "gzip" {
		return ".tar.gz"
	}
	return ".tar"
}

func memberArchivePath(backupID, compression string) string {
	return "members/" + backupID + memberArchiveExt(compression)
}

func memberManifestPath(backupID string) string {
	return "manifests/" + backupID + ".json"
}

func validSHA256Hex(s string) bool {
	if len(s) != 64 {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if !((c >= '0' && c <= '9') || (c >= 'a' && c <= 'f')) {
			return false
		}
	}
	return true
}

func (l *Library) Archive(ctx context.Context, plan, batch string, rule Rule, members map[string]string) (*Object, error) {
	if err := l.ensureActiveV2(ctx); err != nil {
		return nil, err
	}
	if !libraryUUID(plan) || !libraryUUID(batch) || !libraryUUID(rule.ID) || len(rule.MemberIDs) == 0 || rule.Compression != "gzip" && rule.Compression != "none" {
		return nil, invalidLibrary("rule")
	}
	ids := make([]string, 0, len(rule.MemberIDs))
	for _, key := range rule.MemberIDs {
		id := members[key]
		if !libraryUUID(id) || slices.Contains(ids, id) {
			return nil, incompatibleLibrary("source_unverified")
		}
		ids = append(ids, id)
	}
	slices.Sort(ids)
	// The coordinator may restart after the object was indexed but before
	// its batch summary committed. Reuse exactly that rule and frozen set.
	prefix := "archives/" + plan + "/" + batch + "/" + rule.ID + "/"
	if _, busy := l.uploads.LoadOrStore(prefix, true); busy {
		return nil, conflictLibrary("backup_in_use")
	}
	defer l.uploads.Delete(prefix)
	old, err := l.libraryIDs(ctx, `SELECT id FROM backup_objects WHERE kind='archive' AND rule_id=? AND relative_path LIKE ? AND status!='deleted'`, rule.ID, prefix+"%")
	if err != nil {
		return nil, err
	}
	if len(old) > 0 {
		saved, e := l.Object(ctx, old[0])
		if e != nil {
			return nil, e
		}
		if len(old) > 1 || saved.Status != "available" || !slices.Equal(saved.BackupIDs, ids) {
			return nil, conflictLibrary("request_mismatch")
		}
		if _, e = l.verifyObject(ctx, *saved, "", ""); e != nil {
			return nil, e
		}
		d, _, e := archiveDescriptor(filepath.Join(l.primary.path, saved.Path), *saved)
		if e != nil || d.Compression != rule.Compression {
			return nil, conflictLibrary("request_mismatch")
		}
		return saved, nil
	}
	ReportProgress(ctx, ProgressObservation{Phase: "archive_precheck"})
	archiveID := uuid.NewString()
	var readers []*Reader
	memberBounds := make([]int64, 0, len(ids))
	var totalBound int64 = 65536
	for _, id := range ids {
		r, err := l.openReader(ctx, id, "", "archive")
		if err != nil {
			return nil, err
		}
		defer r.Close()
		if r.Record.PlanID != plan || r.Record.BatchID != batch {
			return nil, incompatibleLibrary("source_unverified")
		}
		st, err := os.Stat(filepath.Join(r.dir, "manifest.json"))
		if err != nil {
			return nil, err
		}
		// Conservative per-member bound: payload + tar headers + gzip overhead for incompressible data + EOF blocks.
		mBound := r.Record.SizeBytes + int64(len(r.Entries)+1)*8192 + r.Record.SizeBytes/100 + 65536
		if mBound < 0 {
			return nil, unavailableLibrary("insufficient_space")
		}
		totalBound += mBound + st.Size()
		if totalBound < 0 {
			return nil, unavailableLibrary("insufficient_space")
		}
		readers = append(readers, r)
		memberBounds = append(memberBounds, mBound)
	}
	res, err := l.reserve(l.primary, totalBound, false)
	if err != nil {
		return nil, err
	}
	defer res.release()
	op := uuid.NewString()
	rel := ".staging/" + op
	dir, err := makePrivateDir(l.primary.path, rel)
	if err != nil {
		return nil, err
	}
	defer removePrivate(l.primary.path, rel)
	if _, err = makePrivateDir(dir, "members"); err != nil {
		return nil, err
	}
	if _, err = makePrivateDir(dir, "manifests"); err != nil {
		return nil, err
	}

	desc := archiveManifest{
		FormatVersion: archiveFormatVersionIndependent,
		Layout:        ArchiveLayoutIndependentMembers,
		ArchiveID:     archiveID,
		PlanID:        plan,
		BatchID:       batch,
		RuleID:        rule.ID,
		StoreID:       l.primary.ID,
		Compression:   rule.Compression,
		Members:       make([]archiveMember, 0, len(readers)),
	}
	for i, r := range readers {
		if err = ctx.Err(); err != nil {
			return nil, err
		}
		rawManifest, err := readPrivate(r.dir, "manifest.json", maxLibraryManifest)
		if err != nil || libraryDigest(rawManifest) != r.Record.ManifestDigest {
			return nil, incompatibleLibrary("source_unverified")
		}
		if err = res.take(int64(len(rawManifest))); err != nil {
			return nil, err
		}
		mRelPath := memberManifestPath(r.Record.ID)
		if err = writePrivate(dir, mRelPath, rawManifest); err != nil {
			return nil, err
		}

		aRelPath := memberArchivePath(r.Record.ID, rule.Compression)
		var memberBytes int64
		memberReport := func(force bool) {
			reportProgress(ctx, ProgressObservation{Phase: "archiving", MemberID: r.Record.ID, BytesDone: ptr64(memberBytes), BytesTotal: ptr64(r.Record.SizeBytes), MembersDone: ptr64(int64(i)), MembersTotal: ptr64(int64(len(readers)))}, force)
		}
		memberReport(true)
		aSize, aSHA, err := writeIndependentMemberArchive(ctx, dir, aRelPath, rule.Compression, r, memberBounds[i], res.take, func(n int64) { memberBytes += n; memberReport(false) })
		memberReport(true)
		if err != nil {
			return nil, err
		}
		desc.Size += aSize
		desc.Members = append(desc.Members, archiveMember{
			ID:               r.Record.ID,
			WorkloadID:       r.Record.WorkloadID,
			WorkloadName:     r.Record.WorkloadName,
			TemplateID:       r.Record.TemplateID,
			TemplateVersion:  r.Record.Version,
			DeployedRevision: r.Record.DeployedRevision,
			ArchivePath:      aRelPath,
			ManifestPath:     mRelPath,
			Compression:      rule.Compression,
			ArchiveSize:      aSize,
			ArchiveSHA256:    aSHA,
			Digest:           r.Record.ManifestDigest,
			ManifestSize:     int64(len(rawManifest)),
			SizeBytes:        r.Record.SizeBytes,
			EntryCount:       r.Record.EntryCount,
		})
	}
	raw, err := json.Marshal(desc)
	if err != nil || len(raw) > maxLibraryManifest {
		return nil, invalidLibrary("manifest")
	}
	if err = res.take(int64(len(raw))); err != nil {
		return nil, err
	}
	if err = writePrivate(dir, "manifest.json", raw); err != nil {
		return nil, err
	}
	o := Object{
		ID:        archiveID,
		Kind:      "archive",
		StoreID:   l.StoreID(),
		RuleID:    rule.ID,
		BackupIDs: ids,
		Status:    "available",
		Digest:    libraryDigest(raw),
		SizeBytes: desc.Size,
		Path:      "archives/" + plan + "/" + batch + "/" + rule.ID + "/" + archiveID,
	}
	ReportProgress(ctx, ProgressObservation{Phase: "archive_verify", MembersDone: ptr64(int64(len(readers))), MembersTotal: ptr64(int64(len(readers)))})
	if _, err = l.verifyArchive(ctx, dir, o, "", ""); err != nil {
		return nil, err
	}
	ReportProgress(ctx, ProgressObservation{Phase: "archive_publish", MembersDone: ptr64(int64(len(readers))), MembersTotal: ptr64(int64(len(readers)))})
	if err = l.publish(ctx, l.primary, op, o, nil); err != nil {
		return nil, err
	}
	o.Layout = ArchiveLayoutIndependentMembers
	o.Compression = rule.Compression
	return &o, nil
}

func writeIndependentMemberArchive(ctx context.Context, dir, relPath, compression string, r *Reader, bound int64, check func(int64) error, progress ...func(int64)) (int64, string, error) {
	file, err := os.OpenFile(filepath.Join(dir, filepath.FromSlash(relPath)), os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		return 0, "", err
	}
	h := sha256.New()
	out := &exactWriter{ctx: ctx, w: io.MultiWriter(file, h), remaining: bound, check: check}
	var compressed *gzip.Writer
	var sink io.Writer = out
	if compression == "gzip" {
		compressed = gzip.NewWriter(out)
		sink = compressed
	}
	tw := tar.NewWriter(sink)
	err = writeIndependentMember(tw, r, progress...)
	if closeErr := tw.Close(); err == nil {
		err = closeErr
	}
	if compressed != nil {
		if closeErr := compressed.Close(); err == nil {
			err = closeErr
		}
	}
	if err == nil {
		err = file.Sync()
	}
	if closeErr := file.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		return 0, "", err
	}
	return bound - out.remaining, hex.EncodeToString(h.Sum(nil)), nil
}

// writeIndependentMember emits only the member's business files and directories
// at their relative paths with preserved permissions, without management metadata.
func writeIndependentMember(tw *tar.Writer, r *Reader, progress ...func(int64)) error {
	for _, e := range r.Entries {
		mode := int64(e.Mode & 0o777)
		h := &tar.Header{Name: e.Path, Mode: mode, Typeflag: tar.TypeReg, Size: e.Size}
		if e.Type == "directory" {
			h.Name = e.Path + "/"
			h.Typeflag = tar.TypeDir
			if h.Mode == 0 {
				h.Mode = 0o700
			}
		} else if h.Mode == 0 {
			h.Mode = 0o600
		}
		if err := tw.WriteHeader(h); err != nil {
			return err
		}
		if e.Type == "file" {
			var dst io.Writer = tw
			if len(progress) > 0 && progress[0] != nil {
				dst = progressWriter{dst: tw, onWrite: progress[0]}
			}
			if err := r.streamFile(dst, "payload", e); err != nil {
				return err
			}
		}
	}
	return nil
}

// Tar entries are emitted in the same order they are checked on read. No
// filesystem traversal, filenames or links from a foreign tar are followed.
func writeMember(tw *tar.Writer, r *Reader, prefix string, whole bool) error {
	if whole {
		raw, err := readPrivate(r.dir, "manifest.json", maxLibraryManifest)
		if err != nil || libraryDigest(raw) != r.Record.ManifestDigest {
			return incompatibleLibrary("source_unverified")
		}
		if err = tw.WriteHeader(&tar.Header{Name: prefix + "manifest.json", Mode: 0600, Typeflag: tar.TypeReg, Size: int64(len(raw))}); err != nil {
			return err
		}
		if _, err = tw.Write(raw); err != nil {
			return err
		}
	}
	for _, e := range r.Entries {
		name := prefix + e.Path
		if whole {
			name = prefix + "payload/" + e.Path
		}
		h := &tar.Header{Name: name, Mode: 0600, Typeflag: tar.TypeReg, Size: e.Size}
		if e.Type == "directory" {
			h.Typeflag, h.Mode = tar.TypeDir, 0700
		}
		if err := tw.WriteHeader(h); err != nil {
			return err
		}
		if e.Type == "file" {
			if err := r.streamFile(tw, "payload", e); err != nil {
				return err
			}
		}
	}
	return nil
}

func (r *Reader) streamFile(w io.Writer, section string, e Entry) error {
	file, err := r.OpenFile(section, e.Path)
	if err != nil {
		return err
	}
	defer file.Close()
	sum := sha256.New()
	n, err := io.Copy(io.MultiWriter(w, sum), io.LimitReader(file, e.Size))
	if err != nil {
		return err
	}
	if n != e.Size || hex.EncodeToString(sum.Sum(nil)) != e.SHA256 {
		return incompatibleLibrary("source_unverified")
	}
	return nil
}

func archiveDescriptor(dir string, o Object) (archiveManifest, []byte, error) {
	raw, err := readPrivate(dir, "manifest.json", maxLibraryManifest)
	var d archiveManifest
	if err != nil || libraryDigest(raw) != o.Digest || json.Unmarshal(raw, &d) != nil {
		return d, nil, incompatibleLibrary("source_unverified")
	}
	if d.Size != o.SizeBytes || d.Size <= 0 || (d.Compression != "none" && d.Compression != "gzip") || len(d.Members) == 0 || len(d.Members) != len(o.BackupIDs) {
		return d, nil, incompatibleLibrary("source_unverified")
	}
	if d.isLegacy() {
		if !validSHA256Hex(d.SHA256) {
			return d, nil, incompatibleLibrary("source_unverified")
		}
		for i, item := range d.Members {
			if item.ID != o.BackupIDs[i] || !libraryUUID(item.ID) || !validSHA256Hex(item.Digest) {
				return d, nil, incompatibleLibrary("source_unverified")
			}
		}
		// Fail closed on mixed layout: legacy combined archive must not contain v3 directories.
		for _, sub := range []string{"members", "manifests"} {
			if _, e := os.Lstat(filepath.Join(dir, sub)); !os.IsNotExist(e) {
				return d, nil, incompatibleLibrary("source_unverified")
			}
		}
		return d, raw, nil
	}
	if d.isIndependent() {
		if d.SHA256 != "" || !libraryUUID(d.ArchiveID) || !libraryUUID(d.PlanID) || !libraryUUID(d.BatchID) || !libraryUUID(d.RuleID) || !libraryUUID(d.StoreID) {
			return d, nil, incompatibleLibrary("source_unverified")
		}
		if o.RuleID != "" && d.RuleID != o.RuleID {
			return d, nil, incompatibleLibrary("source_unverified")
		}
		if o.Kind == "archive" && d.ArchiveID != o.ID {
			return d, nil, incompatibleLibrary("source_unverified")
		}
		if o.Kind == "copy" && o.ParentID != "" && d.ArchiveID != o.ParentID {
			return d, nil, incompatibleLibrary("source_unverified")
		}
		var sumSize int64
		for i, item := range d.Members {
			if item.ID != o.BackupIDs[i] || !libraryUUID(item.ID) ||
				!libraryUUID(item.WorkloadID) || !libraryUUID(item.TemplateID) || item.TemplateVersion < 1 ||
				item.Compression != d.Compression ||
				item.ArchivePath != memberArchivePath(item.ID, item.Compression) ||
				item.ManifestPath != memberManifestPath(item.ID) ||
				item.ArchiveSize <= 0 || !validSHA256Hex(item.ArchiveSHA256) ||
				item.ManifestSize <= 0 || item.ManifestSize > maxLibraryManifest || !validSHA256Hex(item.Digest) ||
				item.SizeBytes < 0 || item.EntryCount <= 0 {
				return d, nil, incompatibleLibrary("source_unverified")
			}
			sumSize += item.ArchiveSize
			if sumSize < 0 {
				return d, nil, incompatibleLibrary("source_unverified")
			}
		}
		if sumSize != d.Size {
			return d, nil, incompatibleLibrary("source_unverified")
		}
		// Fail closed on mixed layout: independent archive must not contain legacy payload files.
		for _, legacy := range []string{"payload.tar.gz", "payload.tar"} {
			if _, e := os.Lstat(filepath.Join(dir, legacy)); !os.IsNotExist(e) {
				return d, nil, incompatibleLibrary("source_unverified")
			}
		}
		return d, raw, nil
	}
	return d, nil, incompatibleLibrary("source_unverified")
}

func (d archiveManifest) findMember(backupID string) (archiveMember, bool) {
	for _, item := range d.Members {
		if item.ID == backupID {
			return item, true
		}
	}
	return archiveMember{}, false
}

func (l *Library) verifyArchive(ctx context.Context, dir string, o Object, selected, extract string) (*manifest, error) {
	return l.scanArchive(ctx, dir, o, selected, extract, nil)
}

// archiveVisitor receives only the selected member, after the corresponding
// manifest/header is checked. Other members still undergo full verification
// for legacy combined archives; independent archives isolate the selected member.
type archiveVisitor struct {
	manifest func(*manifest) error
	entry    func(Entry) (io.Writer, error)
}

func (l *Library) scanArchive(ctx context.Context, dir string, o Object, selected, extract string, visitor *archiveVisitor) (*manifest, error) {
	if visitor != nil && (selected == "" || extract != "") {
		return nil, invalidLibrary("archive")
	}
	d, _, err := archiveDescriptor(dir, o)
	if err != nil {
		return nil, err
	}
	if d.isIndependent() {
		return l.scanIndependentArchive(ctx, dir, o, d, selected, extract, visitor)
	}
	return l.scanLegacyArchive(ctx, dir, d, selected, extract, visitor)
}

type countingReader struct {
	r io.Reader
	n int64
}

func (c *countingReader) Read(p []byte) (int, error) {
	n, err := c.r.Read(p)
	c.n += int64(n)
	return n, err
}

func (l *Library) verifyIndependentLayoutTree(ctx context.Context, dir string, d archiveManifest) error {
	declared := map[string]bool{
		"manifest.json": false,
		"members":       true,
		"manifests":     true,
	}
	for _, item := range d.Members {
		declared[item.ArchivePath] = false
		declared[item.ManifestPath] = false
	}
	invalid := incompatibleLibrary("source_unverified")
	err := filepath.WalkDir(dir, func(name string, entry fs.DirEntry, err error) error {
		if err != nil {
			return invalid
		}
		if err = ctx.Err(); err != nil {
			return err
		}
		if name == dir {
			if !entry.IsDir() {
				return invalid
			}
			return nil
		}
		rel, err := filepath.Rel(dir, name)
		if err != nil {
			return invalid
		}
		rel = filepath.ToSlash(rel)
		isDir, ok := declared[rel]
		if !ok || isDir != entry.IsDir() || (!isDir && !entry.Type().IsRegular()) {
			return invalid
		}
		delete(declared, rel)
		return nil
	})
	if err != nil {
		return err
	}
	if len(declared) != 0 {
		return invalid
	}
	return nil
}

func (l *Library) scanIndependentArchive(ctx context.Context, dir string, o Object, d archiveManifest, selected, extract string, visitor *archiveVisitor) (*manifest, error) {
	invalid := incompatibleLibrary("source_unverified")
	if d.StoreID != l.primary.ID {
		return nil, invalid
	}
	if err := l.verifyIndependentLayoutTree(ctx, dir, d); err != nil {
		return nil, err
	}
	if selected != "" {
		item, ok := d.findMember(selected)
		if !ok {
			return nil, invalid
		}
		return l.verifyIndependentMember(ctx, dir, d, item, true, extract, visitor)
	}
	for _, item := range d.Members {
		if _, err := l.verifyIndependentMember(ctx, dir, d, item, false, "", nil); err != nil {
			return nil, err
		}
	}
	return nil, nil
}

// readIndependentMemberManifest verifies the separate original manifest and
// its identity against the group descriptor without opening the member archive.
func (l *Library) readIndependentMemberManifest(ctx context.Context, dir string, d archiveManifest, item archiveMember) (*manifest, []byte, error) {
	if err := ctx.Err(); err != nil {
		return nil, nil, err
	}
	invalid := incompatibleLibrary("source_unverified")
	raw, err := readPrivate(dir, item.ManifestPath, maxLibraryManifest)
	if err != nil || int64(len(raw)) != item.ManifestSize {
		return nil, nil, invalid
	}
	m, err := l.parseManifest(raw, item.ID, item.Digest)
	if err != nil {
		return nil, nil, invalid
	}
	if m.Record.WorkloadID != item.WorkloadID ||
		m.Record.TemplateID != item.TemplateID ||
		m.Record.Version != item.TemplateVersion ||
		m.Record.DeployedRevision != item.DeployedRevision ||
		m.Record.PlanID != d.PlanID ||
		m.Record.BatchID != d.BatchID ||
		m.Record.SizeBytes != item.SizeBytes ||
		m.Record.EntryCount != item.EntryCount {
		return nil, nil, invalid
	}
	return m, raw, nil
}

// verifyIndependentMetadata checks the exact directory layout and only the
// required manifest contents. For a single-member operation sibling archive
// bodies (and sibling manifest contents) are never opened.
func (l *Library) verifyIndependentMetadata(ctx context.Context, dir string, d archiveManifest, selected string) (*manifest, error) {
	if !d.isIndependent() || d.StoreID != l.primary.ID {
		return nil, incompatibleLibrary("source_unverified")
	}
	if err := l.verifyIndependentLayoutTree(ctx, dir, d); err != nil {
		return nil, err
	}
	if selected != "" {
		item, ok := d.findMember(selected)
		if !ok {
			return nil, incompatibleLibrary("source_unverified")
		}
		m, _, err := l.readIndependentMemberManifest(ctx, dir, d, item)
		return m, err
	}
	for _, item := range d.Members {
		if _, _, err := l.readIndependentMemberManifest(ctx, dir, d, item); err != nil {
			return nil, err
		}
	}
	return nil, nil
}

func (l *Library) verifyIndependentMember(ctx context.Context, dir string, d archiveManifest, item archiveMember, isSelected bool, extract string, visitor *archiveVisitor) (*manifest, error) {
	invalid := incompatibleLibrary("source_unverified")
	m, raw, err := l.readIndependentMemberManifest(ctx, dir, d, item)
	if err != nil {
		return nil, err
	}
	if isSelected {
		var indexed string
		if err = l.db.QueryRowContext(ctx, "SELECT manifest_digest FROM workload_backups WHERE id=?", item.ID).Scan(&indexed); err != nil || indexed != item.Digest {
			return nil, invalid
		}
	}
	f, err := openPrivate(dir, item.ArchivePath)
	if err != nil {
		return nil, invalid
	}
	defer f.Close()

	// Authenticate the exact compressed member bytes before emitting any output.
	h := sha256.New()
	if n, err := io.Copy(h, &contextReader{ctx: ctx, r: io.LimitReader(f, item.ArchiveSize+1)}); err != nil || n != item.ArchiveSize || hex.EncodeToString(h.Sum(nil)) != item.ArchiveSHA256 {
		return nil, invalid
	}
	if _, err = f.Seek(0, io.SeekStart); err != nil {
		return nil, err
	}

	if isSelected && extract != "" {
		if err = writePrivate(extract, "manifest.json", raw); err != nil {
			return nil, err
		}
	}
	if isSelected && visitor != nil {
		if err = visitor.manifest(m); err != nil {
			return nil, err
		}
	}

	// Recheck compressed bytes during TAR/gzip parsing to defeat concurrent tampering.
	h.Reset()
	cr := &countingReader{r: io.TeeReader(&contextReader{ctx: ctx, r: io.LimitReader(f, item.ArchiveSize+1)}, h)}
	var gz *gzip.Reader
	var src io.Reader = cr
	if item.Compression == "gzip" {
		gz, err = gzip.NewReader(cr)
		if err != nil {
			return nil, invalid
		}
		defer gz.Close()
		src = gz
	}
	tr := tar.NewReader(src)
	for _, ent := range m.Entries {
		if err = ctx.Err(); err != nil {
			return nil, err
		}
		hdr, e := tr.Next()
		if e != nil || hdr.Size != ent.Size || hdr.Linkname != "" {
			return nil, invalid
		}
		if ent.Type == "directory" {
			if hdr.Typeflag != tar.TypeDir || (hdr.Name != ent.Path && hdr.Name != ent.Path+"/") {
				return nil, invalid
			}
			if isSelected && extract != "" {
				if _, e = makePrivateDir(extract, "payload/"+ent.Path); e != nil {
					return nil, e
				}
			}
			if isSelected && visitor != nil {
				if _, e = visitor.entry(ent); e != nil {
					return nil, e
				}
			}
		} else {
			if hdr.Typeflag != tar.TypeReg || hdr.Name != ent.Path {
				return nil, invalid
			}
			if isSelected && extract != "" {
				_, e = writeStream(ctx, extract, "payload/"+ent.Path, ent, func(w io.Writer) error { _, err := io.Copy(w, tr); return err }, nil)
				if e != nil {
					return nil, e
				}
			} else {
				sum := sha256.New()
				var dst io.Writer = sum
				if isSelected && visitor != nil {
					w, e := visitor.entry(ent)
					if e != nil {
						return nil, e
					}
					if w == nil {
						return nil, invalidLibrary("download")
					}
					dst = io.MultiWriter(w, sum)
				}
				n, e := io.Copy(dst, &contextReader{ctx: ctx, r: tr})
				if e != nil {
					if visitor != nil {
						return nil, e
					}
					return nil, invalid
				}
				if n != ent.Size || hex.EncodeToString(sum.Sum(nil)) != ent.SHA256 {
					return nil, invalid
				}
			}
		}
	}
	if _, err = tr.Next(); err != io.EOF {
		return nil, invalid
	}
	if n, e := io.Copy(io.Discard, io.LimitReader(src, 1)); e != nil || n != 0 {
		return nil, invalid
	}
	if gz != nil {
		if err = gz.Close(); err != nil {
			return nil, invalid
		}
	}
	if n, e := io.Copy(io.Discard, io.LimitReader(cr, 1)); e != nil || n != 0 {
		return nil, invalid
	}
	if cr.n != item.ArchiveSize || hex.EncodeToString(h.Sum(nil)) != item.ArchiveSHA256 {
		return nil, invalid
	}
	return m, nil
}

func (l *Library) scanLegacyArchive(ctx context.Context, dir string, d archiveManifest, selected, extract string, visitor *archiveVisitor) (*manifest, error) {
	f, err := openPrivate(dir, archiveName(d.Compression))
	if err != nil {
		return nil, err
	}
	defer f.Close()
	invalid := incompatibleLibrary("source_unverified")
	// Authenticate the exact compressed byte stream before parsing any headers.
	h := sha256.New()
	if n, err := io.Copy(h, &contextReader{ctx: ctx, r: io.LimitReader(f, d.Size+1)}); err != nil || n != d.Size || hex.EncodeToString(h.Sum(nil)) != d.SHA256 {
		return nil, invalid
	}
	if _, err = f.Seek(0, io.SeekStart); err != nil {
		return nil, err
	}
	// Recheck the compressed bytes read during parsing as well. A changed
	// source must not produce a clean download even after the first check.
	h.Reset()
	var src io.Reader = io.TeeReader(&contextReader{ctx: ctx, r: io.LimitReader(f, d.Size+1)}, h)
	if d.Compression == "gzip" {
		gz, e := gzip.NewReader(src)
		if e != nil {
			return nil, invalid
		}
		defer gz.Close()
		src = gz
	}
	tr := tar.NewReader(src)
	var result *manifest
	for _, item := range d.Members {
		if err = ctx.Err(); err != nil {
			return nil, err
		}
		prefix := item.ID + "/"
		header, e := tr.Next()
		if e != nil || header.Name != prefix+"manifest.json" || header.Typeflag != tar.TypeReg || header.Size > maxLibraryManifest {
			return nil, invalid
		}
		raw, e := io.ReadAll(io.LimitReader(tr, maxLibraryManifest))
		if e != nil {
			return nil, invalid
		}
		m, e := l.parseManifest(raw, item.ID, item.Digest)
		if e != nil {
			return nil, e
		}
		var current string
		if item.ID == selected {
			current, result = extract, m
			var indexed string
			if e = l.db.QueryRowContext(ctx, "SELECT manifest_digest FROM workload_backups WHERE id=?", item.ID).Scan(&indexed); e != nil || indexed != item.Digest {
				return nil, invalid
			}
			if current != "" {
				if e = writePrivate(current, "manifest.json", raw); e != nil {
					return nil, e
				}
			}
			if visitor != nil {
				if e = visitor.manifest(m); e != nil {
					return nil, e
				}
			}
		}
		for _, ent := range m.Entries {
			rel := "payload/" + ent.Path
			h, e := tr.Next()
			if e != nil || h.Name != prefix+rel || h.Size != ent.Size || h.Linkname != "" {
				return nil, invalid
			}
			if ent.Type == "directory" {
				if h.Typeflag != tar.TypeDir {
					return nil, invalid
				}
				if current != "" {
					if _, e = makePrivateDir(current, rel); e != nil {
						return nil, e
					}
				}
				if visitor != nil && item.ID == selected {
					if _, e = visitor.entry(ent); e != nil {
						return nil, e
					}
				}
			} else {
				if h.Typeflag != tar.TypeReg {
					return nil, invalid
				}
				if current != "" {
					_, e = writeStream(ctx, current, rel, ent, func(w io.Writer) error { _, err := io.Copy(w, tr); return err }, nil)
					if e != nil {
						return nil, e
					}
				} else {
					sum := sha256.New()
					var dst io.Writer = sum
					if visitor != nil && item.ID == selected {
						w, e := visitor.entry(ent)
						if e != nil {
							return nil, e
						}
						if w == nil {
							return nil, invalidLibrary("download")
						}
						dst = io.MultiWriter(w, sum)
					}
					n, e := io.Copy(dst, &contextReader{ctx: ctx, r: tr})
					if e != nil {
						if visitor != nil {
							return nil, e
						}
						return nil, invalid
					}
					if n != ent.Size || hex.EncodeToString(sum.Sum(nil)) != ent.SHA256 {
						return nil, invalid
					}
				}
			}
		}
	}
	if _, err = tr.Next(); err != io.EOF || selected != "" && result == nil {
		return nil, invalid
	}
	if n, e := io.Copy(io.Discard, io.LimitReader(src, 1)); e != nil || n != 0 || hex.EncodeToString(h.Sum(nil)) != d.SHA256 {
		return nil, invalid
	}
	return result, nil
}

func (l *Library) Copy(ctx context.Context, id, dest string) (*Object, error) {
	ReportProgress(ctx, ProgressObservation{Phase: "copy_precheck"})
	if err := l.ensureActiveV2(ctx); err != nil {
		return nil, err
	}
	if err := l.Ready(); err != nil {
		return nil, err
	}
	o, err := l.Object(ctx, id)
	if err != nil {
		return nil, err
	}
	if o.Kind != "archive" || o.Status != "available" || dest == "" || len(o.BackupIDs) == 0 {
		return nil, invalidLibrary("object_id")
	}
	key := "copy/" + id + "/" + dest
	if _, busy := l.uploads.LoadOrStore(key, true); busy {
		return nil, conflictLibrary("backup_in_use")
	}
	defer l.uploads.Delete(key)
	root := l.roots[dest]
	if _, err = root.check(); err != nil {
		return nil, err
	}
	select {
	case root.writing <- struct{}{}:
		defer func() { <-root.writing }()
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	op := uuid.NewString()
	if err = l.hold(ctx, "copy", op, o.BackupIDs[0], id); err != nil {
		return nil, err
	}
	defer l.release("copy", op)
	src, err := privatePath(l.primary.path, o.Path)
	if err != nil {
		return nil, err
	}
	desc, raw, err := archiveDescriptor(src, *o)
	if err != nil {
		return nil, err
	}
	if desc.isIndependent() {
		if _, err = l.verifyIndependentMetadata(ctx, src, desc, ""); err != nil {
			return nil, err
		}
	}
	existing, err := l.libraryIDs(ctx, "SELECT id FROM backup_objects WHERE parent_id=? AND store_id=? AND status='available'", id, root.ID)
	if err != nil {
		return nil, err
	}
	for _, oid := range existing {
		saved, e := l.Object(ctx, oid)
		if e != nil {
			return nil, e
		}
		if _, e = l.verifyObject(ctx, *saved, "", ""); e == nil {
			return saved, nil
		}
	}
	reserveBytes := desc.Size + int64(len(raw))
	if desc.isIndependent() {
		for _, m := range desc.Members {
			reserveBytes += m.ManifestSize
			if reserveBytes < 0 {
				return nil, unavailableLibrary("insufficient_space")
			}
		}
	}
	var copied int64
	copyReport := func(force bool) {
		reportProgress(ctx, ProgressObservation{Phase: "copying", BytesDone: ptr64(copied), BytesTotal: ptr64(reserveBytes)}, force)
	}
	copyReport(true)
	countCopy := func(w io.Writer) io.Writer {
		return progressWriter{dst: w, onWrite: func(n int64) { copied += n; copyReport(false) }}
	}
	res, err := l.reserve(root, reserveBytes, false)
	if err != nil {
		return nil, err
	}
	defer res.release()
	rel := ".staging/" + op
	dir, err := makePrivateDir(root.path, rel)
	if err != nil {
		return nil, err
	}
	defer removePrivate(root.path, rel)
	if desc.isIndependent() {
		if _, err = makePrivateDir(dir, "members"); err != nil {
			return nil, err
		}
		if _, err = makePrivateDir(dir, "manifests"); err != nil {
			return nil, err
		}
		for _, item := range desc.Members {
			mf, err := openPrivate(src, item.ManifestPath)
			if err != nil {
				return nil, err
			}
			_, copyErr := writeStream(ctx, dir, item.ManifestPath, Entry{Size: item.ManifestSize, SHA256: item.Digest}, func(w io.Writer) error { _, e := io.Copy(countCopy(w), mf); return e }, res.take)
			mf.Close()
			if copyErr != nil {
				return nil, copyErr
			}
			af, err := openPrivate(src, item.ArchivePath)
			if err != nil {
				return nil, err
			}
			_, copyErr = writeStream(ctx, dir, item.ArchivePath, Entry{Size: item.ArchiveSize, SHA256: item.ArchiveSHA256}, func(w io.Writer) error { _, e := io.Copy(countCopy(w), af); return e }, res.take)
			af.Close()
			if copyErr != nil {
				return nil, copyErr
			}
		}
		if err = res.take(int64(len(raw))); err != nil {
			return nil, err
		}
		if err = writePrivate(dir, "manifest.json", raw); err != nil {
			return nil, err
		}
	} else {
		name := archiveName(desc.Compression)
		f, err := openPrivate(src, name)
		if err != nil {
			return nil, err
		}
		defer f.Close()
		_, err = writeStream(ctx, dir, name, Entry{Size: desc.Size, SHA256: desc.SHA256}, func(w io.Writer) error { _, e := io.Copy(countCopy(w), f); return e }, res.take)
		if err != nil {
			return nil, err
		}
		if err = writePrivate(dir, "manifest.json", raw); err != nil {
			return nil, err
		}
	}
	copied += int64(len(raw))
	copyReport(true)
	ReportProgress(ctx, ProgressObservation{Phase: "copy_verify"})
	o.ParentID, o.ID, o.StoreID, o.DestinationID, o.Kind = o.ID, uuid.NewString(), root.ID, dest, "copy"
	o.Path = l.primary.ID + "/" + o.ID
	if _, err = l.verifyArchive(ctx, dir, *o, "", ""); err != nil {
		return nil, err
	}
	if desc.isIndependent() {
		if _, err = l.verifyIndependentMetadata(ctx, src, desc, ""); err != nil {
			return nil, err
		}
	}
	ReportProgress(ctx, ProgressObservation{Phase: "copy_publish"})
	if err = l.publish(ctx, root, op, *o, nil); err != nil {
		return nil, err
	}
	o.Layout = desc.layoutName()
	o.Compression = desc.Compression
	return o, nil
}

func (l *Library) enrichObject(o *Object, backupID string) {
	if o == nil || o.Kind == "original" || o.Status != "available" {
		return
	}
	dir, err := l.objectDirectory(*o)
	if err != nil {
		return
	}
	d, _, err := archiveDescriptor(dir, *o)
	if err != nil {
		return
	}
	o.Layout = d.layoutName()
	o.Compression = d.Compression
	if d.isIndependent() && backupID != "" {
		if item, ok := d.findMember(backupID); ok {
			o.MemberSizeBytes = item.ArchiveSize
			o.MemberSHA256 = item.ArchiveSHA256
		}
	}
}

func (l *Library) ObjectDetail(ctx context.Context, id string) (*ObjectDetail, error) {
	if !libraryUUID(id) {
		return nil, invalidLibrary("object_id")
	}
	o, err := l.Object(ctx, id)
	if err != nil {
		return nil, err
	}
	if o.Kind != "archive" && o.Kind != "copy" {
		return nil, invalidLibrary("object_id")
	}
	detail := &ObjectDetail{
		Object:  *o,
		Members: make([]ObjectMember, 0, len(o.BackupIDs)),
	}
	if o.Status != "available" {
		for _, bid := range o.BackupIDs {
			detail.Members = append(detail.Members, ObjectMember{BackupID: bid})
		}
		return detail, nil
	}
	dir, err := l.objectDirectory(*o)
	if err != nil {
		return nil, err
	}
	d, _, err := archiveDescriptor(dir, *o)
	if err != nil {
		return nil, err
	}
	detail.Layout = d.layoutName()
	detail.Compression = d.Compression
	detail.FormatVersion = d.FormatVersion
	detail.ArchiveID = d.ArchiveID
	detail.PlanID = d.PlanID
	detail.BatchID = d.BatchID
	for _, item := range d.Members {
		detail.Members = append(detail.Members, ObjectMember{
			BackupID:         item.ID,
			WorkloadID:       item.WorkloadID,
			WorkloadName:     item.WorkloadName,
			TemplateID:       item.TemplateID,
			TemplateVersion:  item.TemplateVersion,
			DeployedRevision: item.DeployedRevision,
			Compression:      item.Compression,
			ArchiveSize:      item.ArchiveSize,
			ArchiveSHA256:    item.ArchiveSHA256,
			ManifestDigest:   item.Digest,
			SizeBytes:        item.SizeBytes,
			EntryCount:       item.EntryCount,
		})
	}
	return detail, nil
}
