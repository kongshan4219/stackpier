package backup

import (
	"archive/tar"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"slices"

	"github.com/google/uuid"
)

type archiveManifest struct {
	FormatVersion int             `json:"format_version"`
	Compression   string          `json:"compression"`
	Members       []archiveMember `json:"members"`
	Size          int64           `json:"size"`
	SHA256        string          `json:"sha256"`
}

type archiveMember struct {
	ID     string `json:"backup_id"`
	Digest string `json:"manifest_digest"`
}

func archiveName(compression string) string {
	if compression == "gzip" {
		return "payload.tar.gz"
	}
	return "payload.tar"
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
	var readers []*Reader
	desc := archiveManifest{FormatVersion: backupFormatVersionV2, Compression: rule.Compression}
	var bound int64
	for _, id := range ids {
		r, err := l.openReader(ctx, id, "", "archive")
		if err != nil {
			return nil, err
		}
		defer r.Close()
		if r.Record.PlanID != plan || r.Record.BatchID != batch {
			return nil, incompatibleLibrary("source_unverified")
		}
		readers = append(readers, r)
		desc.Members = append(desc.Members, archiveMember{ID: id, Digest: r.Record.ManifestDigest})
		st, err := os.Stat(filepath.Join(r.dir, "manifest.json"))
		if err != nil {
			return nil, err
		}
		bound += r.Record.SizeBytes + st.Size() + int64(len(r.Entries)+1)*8192
		if bound < 0 {
			return nil, unavailableLibrary("insufficient_space")
		}
	}
	bound += bound/100 + 65536
	res, err := l.reserve(l.primary, bound, false)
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
	file, err := os.OpenFile(filepath.Join(dir, archiveName(rule.Compression)), os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		return nil, err
	}
	h := sha256.New()
	out := &exactWriter{ctx: ctx, w: io.MultiWriter(file, h), remaining: bound, check: res.take}
	var compressed *gzip.Writer
	var sink io.Writer = out
	if rule.Compression == "gzip" {
		compressed = gzip.NewWriter(out)
		sink = compressed
	}
	tw := tar.NewWriter(sink)
	for _, r := range readers {
		if err = writeMember(tw, r, r.Record.ID+"/", true); err != nil {
			break
		}
	}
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
		return nil, err
	}
	desc.Size, desc.SHA256 = bound-out.remaining, hex.EncodeToString(h.Sum(nil))
	raw, err := json.Marshal(desc)
	if err != nil {
		return nil, err
	}
	if err = writePrivate(dir, "manifest.json", raw); err != nil {
		return nil, err
	}
	o := Object{ID: uuid.NewString(), Kind: "archive", StoreID: l.StoreID(), RuleID: rule.ID, BackupIDs: ids, Status: "available", Digest: libraryDigest(raw), SizeBytes: desc.Size}
	o.Path = "archives/" + plan + "/" + batch + "/" + rule.ID + "/" + o.ID
	if _, err = l.verifyArchive(ctx, dir, o, "", ""); err != nil {
		return nil, err
	}
	if err = l.publish(ctx, l.primary, op, o, nil); err != nil {
		return nil, err
	}
	return &o, nil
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
	if err != nil || libraryDigest(raw) != o.Digest || json.Unmarshal(raw, &d) != nil || (d.FormatVersion != backupFormatVersionV2 && d.FormatVersion != backupFormatVersionV1) || d.Size != o.SizeBytes || d.Size <= 0 || d.Compression != "none" && d.Compression != "gzip" || len(d.Members) == 0 || len(d.Members) != len(o.BackupIDs) {
		return d, nil, incompatibleLibrary("source_unverified")
	}
	for i, item := range d.Members {
		if item.ID != o.BackupIDs[i] || !libraryUUID(item.ID) {
			return d, nil, incompatibleLibrary("source_unverified")
		}
	}
	return d, raw, nil
}

func (l *Library) verifyArchive(ctx context.Context, dir string, o Object, selected, extract string) (*manifest, error) {
	return l.scanArchive(ctx, dir, o, selected, extract, nil)
}

// archiveVisitor receives only the selected member, after the corresponding
// manifest/header is checked. Other members still undergo full verification.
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
	src, err := privatePath(l.primary.path, o.Path)
	if err != nil {
		return nil, err
	}
	desc, raw, err := archiveDescriptor(src, *o)
	if err != nil {
		return nil, err
	}
	res, err := l.reserve(root, desc.Size+int64(len(raw)), false)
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
	name := archiveName(desc.Compression)
	f, err := openPrivate(src, name)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	_, err = writeStream(ctx, dir, name, Entry{Size: desc.Size, SHA256: desc.SHA256}, func(w io.Writer) error { _, e := io.Copy(w, f); return e }, res.take)
	if err != nil {
		return nil, err
	}
	if err = writePrivate(dir, "manifest.json", raw); err != nil {
		return nil, err
	}
	o.ParentID, o.ID, o.StoreID, o.DestinationID, o.Kind = o.ID, uuid.NewString(), root.ID, dest, "copy"
	o.Path = l.primary.ID + "/" + o.ID
	if _, err = l.verifyArchive(ctx, dir, *o, "", ""); err != nil {
		return nil, err
	}
	if err = l.publish(ctx, root, op, *o, nil); err != nil {
		return nil, err
	}
	return o, nil
}
