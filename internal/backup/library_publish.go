package backup

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
)

const maxLibraryManifest = 64 << 20

func sortEntries(entries []Entry) []Entry {
	out := slices.Clone(entries)
	slices.SortFunc(out, func(a, b Entry) int { return strings.Compare(a.Path, b.Path) })
	return out
}

func (l *Library) validatePayload(r Record, data, deployment []Entry, declared bool) (int64, error) {
	limits := l.cfg.BackupLimits
	n, err := validateEntries(data, limits.MaxItemBytes, limits.MaxEntries, declared)
	if err != nil {
		return 0, err
	}
	if r.FormatID == "mysql-full-sql" && (len(data) != 1 || data[0].Type != "file" || data[0].Size == 0 || data[0].Path != "all_databases.sql") {
		return 0, incompatibleLibrary("format_mismatch")
	}
	if r.ContentMode == "disaster" {
		extra, e := validateEntries(deployment, limits.MaxItemBytes-n, limits.MaxEntries-len(data), declared)
		if e != nil {
			return 0, e
		}
		var config, template bool
		for _, entry := range deployment {
			switch {
			case entry.Path == "config.json" && entry.Type == "file" && entry.Size > 0:
				config = true
			case entry.Path == "template" && entry.Type == "directory":
			case strings.HasPrefix(entry.Path, "template/"):
				template = template || entry.Type == "file"
			default:
				return 0, incompatibleLibrary("unsafe_target")
			}
		}
		if !config || !template || r.DeployedRevision <= 0 || r.Version <= 0 {
			return 0, incompatibleLibrary("snapshot_missing")
		}
		n += extra
	} else if r.ContentMode != "data" || len(deployment) > 0 {
		return 0, incompatibleLibrary("format_mismatch")
	}
	return n, nil
}

func (l *Library) Save(ctx context.Context, r Record, data, deployment []Entry, fetch func(string, int, io.Writer) error) (*Record, error) {
	if err := l.ensureActiveV2(ctx); err != nil {
		return nil, err
	}
	if err := l.Ready(); err != nil {
		return nil, err
	}
	if !libraryUUID(r.AttemptID) || !libraryUUID(r.BatchID) || !libraryUUID(r.TemplateID) || !libraryUUID(r.WorkloadID) || !libraryUUID(r.ServerID) || r.PlanID != "" && !libraryUUID(r.PlanID) || r.Version < 1 || r.FormatVersion < 1 {
		return nil, invalidLibrary("source")
	}
	if r.ContentMode == "" {
		r.ContentMode = "data"
	}
	r.SourceKind, r.SourceVerified = "workload", true
	n, err := l.validatePayload(r, data, deployment, false)
	if err != nil {
		return nil, err
	}
	if _, busy := l.uploads.LoadOrStore(r.AttemptID, true); busy {
		return nil, conflictLibrary("backup_in_use")
	}
	defer l.uploads.Delete(r.AttemptID)
	var prior string
	err = l.db.QueryRowContext(ctx, "SELECT id FROM workload_backups WHERE attempt_id=?", r.AttemptID).Scan(&prior)
	if err == nil {
		rd, e := l.Open(ctx, prior)
		if e != nil {
			return nil, e
		}
		defer rd.Close()
		saved := rd.Record
		if r.BatchID != saved.BatchID || r.PlanID != saved.PlanID || r.WorkloadID != saved.WorkloadID || r.ServerID != saved.ServerID || r.TemplateID != saved.TemplateID || r.DeployedRevision != saved.DeployedRevision || r.Version != saved.Version || r.FormatID != saved.FormatID || r.FormatVersion != saved.FormatVersion || r.MethodID != saved.MethodID || !slices.Equal(rd.Entries, sortEntries(data)) || !slices.Equal(rd.Deployment, sortEntries(deployment)) {
			return nil, conflictLibrary("request_mismatch")
		}
		return saved, nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return nil, err
	}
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
	reserve, err := l.reserve(l.primary, n, false)
	if err != nil {
		return nil, err
	}
	defer reserve.release()
	for _, group := range []struct {
		name    string
		entries []Entry
	}{{"payload", data}, {"deployment", deployment}} {
		for i, e := range group.entries {
			rel := group.name + "/" + e.Path
			if e.Type == "directory" {
				if _, err = makePrivateDir(dir, rel); err != nil {
					return nil, err
				}
			} else if _, err = os.Lstat(filepath.Join(dir, rel)); os.IsNotExist(err) {
				if _, err = writeStream(ctx, dir, rel, e, func(w io.Writer) error { return fetch(group.name, i, w) }, reserve.take); err != nil {
					return nil, err
				}
			} else if err != nil {
				return nil, err
			}
		}
	}
	return l.seal(ctx, r.AttemptID, r, data, deployment)
}

func (l *Library) seal(ctx context.Context, op string, r Record, data, deployment []Entry) (*Record, error) {
	n, err := l.validatePayload(r, data, deployment, false)
	if err != nil {
		return nil, err
	}
	now := time.Now().UTC()
	r.ID, r.Status, r.Revision, r.SizeBytes, r.SavedAt, r.VerifiedAt = uuid.NewString(), "available", 1, n, now, &now
	r.Protected, r.ManifestDigest, r.Objects = false, "", nil
	if r.DataAt != nil {
		stamp := r.DataAt.UTC()
		r.DataAt = &stamp
	}
	m := manifest{FormatVersion: 1, StoreID: l.primary.ID, Record: r, Entries: sortEntries(data), Deployment: sortEntries(deployment)}
	raw, err := json.Marshal(m)
	if err != nil || len(raw) > maxLibraryManifest {
		return nil, invalidLibrary("manifest")
	}
	dir, err := privatePath(l.primary.path, ".staging/"+op)
	if err != nil {
		return nil, err
	}
	if !samePrivateMount(l.primary.path, dir) {
		return nil, unavailableLibrary("mount_changed")
	}
	// The operation is exclusively owned. Discard only interrupted writer
	// files in its top-level private directory, never paths under payload.
	children, err := os.ReadDir(dir)
	if err != nil {
		return nil, err
	}
	for _, child := range children {
		if value, ok := strings.CutPrefix(child.Name(), ".writing-"); ok && libraryUUID(value) && child.Type().IsRegular() {
			if err = os.Remove(filepath.Join(dir, child.Name())); err != nil {
				return nil, err
			}
		}
	}
	if _, err = os.Lstat(filepath.Join(dir, "manifest.json")); err == nil {
		// This private stage has not been published. Sealing a resumed attempt
		// recomputes every digest before the new intent can be written.
		if err = os.Remove(filepath.Join(dir, "manifest.json")); err != nil {
			return nil, err
		}
	}
	if err = writePrivate(dir, "manifest.json", raw); err != nil {
		return nil, err
	}
	r.ManifestDigest = libraryDigest(raw)
	if _, err = l.verifyDirectory(ctx, dir, r.ID, r.ManifestDigest); err != nil {
		return nil, err
	}
	o := Object{ID: uuid.NewString(), Kind: "original", StoreID: l.primary.ID, Status: "available", Digest: r.ManifestDigest, SizeBytes: r.SizeBytes, BackupIDs: []string{r.ID}}
	switch {
	case r.SourceKind == "import":
		o.Path = "imports/" + r.ID
	case r.PlanID == "":
		o.Path = "manual/" + r.BatchID + "/" + r.ID
	default:
		o.Path = "plans/" + r.PlanID + "/" + r.BatchID + "/" + r.WorkloadID + "/" + r.ID
	}
	if err = l.publish(ctx, l.primary, op, o, &r); err != nil {
		return nil, err
	}
	r.Objects = []Object{o}
	return &r, nil
}

func (l *Library) parseManifest(raw []byte, id, digest string) (*manifest, error) {
	var m manifest
	if libraryDigest(raw) != digest || json.Unmarshal(raw, &m) != nil || m.Record.ID != id || m.FormatVersion != 1 || m.StoreID != l.primary.ID {
		return nil, incompatibleLibrary("source_unverified")
	}
	n, err := l.validatePayload(m.Record, m.Entries, m.Deployment, false)
	if err != nil {
		return nil, err
	}
	if n != m.Record.SizeBytes {
		return nil, incompatibleLibrary("source_unverified")
	}
	return &m, nil
}

func (l *Library) verifyDirectory(ctx context.Context, dir, id, digest string) (*manifest, error) {
	raw, err := readPrivate(dir, "manifest.json", maxLibraryManifest)
	if err != nil {
		return nil, err
	}
	m, err := l.parseManifest(raw, id, digest)
	if err != nil {
		return nil, err
	}
	declared := map[string]bool{"manifest.json": false}
	for _, g := range []struct {
		section string
		entries []Entry
	}{{"payload", m.Entries}, {"deployment", m.Deployment}} {
		for _, e := range g.entries {
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			rel := g.section + "/" + e.Path
			declared[rel] = e.Type == "directory"
			for parent := path.Dir(rel); parent != "."; parent = path.Dir(parent) {
				if _, ok := declared[parent]; ok {
					break
				}
				declared[parent] = true
			}
			if e.Type == "directory" {
				p, err := privatePath(dir, rel)
				if err != nil {
					return nil, err
				}
				if st, err := os.Lstat(p); err != nil || !st.IsDir() {
					return nil, incompatibleLibrary("source_unverified")
				}
				continue
			}
			f, err := openPrivate(dir, rel)
			if err != nil {
				return nil, err
			}
			h := sha256.New()
			n, err := io.Copy(h, io.LimitReader(f, e.Size+1))
			f.Close()
			if err != nil || n != e.Size || hex.EncodeToString(h.Sum(nil)) != e.SHA256 {
				return nil, incompatibleLibrary("source_unverified")
			}
		}
	}
	// Parent directories may be implicit in a file-only import. No other
	// content from an interrupted or replaced stage belongs to this backup.
	err = filepath.WalkDir(dir, func(name string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if name == dir {
			return nil
		}
		rel, err := filepath.Rel(dir, name)
		if err != nil {
			return err
		}
		isDir, ok := declared[filepath.ToSlash(rel)]
		if !ok || isDir != d.IsDir() || !isDir && !d.Type().IsRegular() {
			return incompatibleLibrary("source_unverified")
		}
		return ctx.Err()
	})
	return m, err
}

func (l *Library) objectDirectory(o Object) (string, error) {
	root := l.roots[o.DestinationID]
	if _, err := root.check(); err != nil {
		return "", err
	}
	if root.ID != o.StoreID || !validObjectPath(o) || o.Kind == "copy" && !strings.HasPrefix(o.Path, l.primary.ID+"/") {
		return "", unavailableLibrary("mount_changed")
	}
	dir, err := privatePath(root.path, o.Path)
	if err != nil {
		return "", err
	}
	if !samePrivateMount(root.path, dir) {
		return "", unavailableLibrary("mount_changed")
	}
	return dir, nil
}

func (l *Library) checkObjectManifest(o Object) error {
	if o.Status != "available" {
		return incompatibleLibrary("source_unverified")
	}
	dir, err := l.objectDirectory(o)
	if err != nil {
		return err
	}
	raw, err := readPrivate(dir, "manifest.json", maxLibraryManifest)
	if err != nil || libraryDigest(raw) != o.Digest {
		return incompatibleLibrary("source_unverified")
	}
	return nil
}

func (l *Library) verifyObject(ctx context.Context, o Object, selected, extract string) (*manifest, error) {
	dir, err := l.objectDirectory(o)
	if err != nil {
		return nil, err
	}
	if o.Kind == "original" {
		if len(o.BackupIDs) != 1 || selected != "" && o.BackupIDs[0] != selected {
			return nil, incompatibleLibrary("source_unverified")
		}
		return l.verifyDirectory(ctx, dir, o.BackupIDs[0], o.Digest)
	}
	return l.verifyArchive(ctx, dir, o, selected, extract)
}

type Reader struct {
	Record              *Record
	Entries, Deployment []Entry
	Object              Object
	dir                 string
	once                sync.Once
	release             func() error
}

func (r *Reader) Close() error {
	var err error
	r.once.Do(func() { err = r.release() })
	return err
}

func (r *Reader) OpenFile(section, path string) (io.ReadCloser, error) {
	entries := r.Entries
	if section == "deployment" {
		entries = r.Deployment
	} else if section != "payload" {
		return nil, invalidLibrary("section")
	}
	idx, ok := slices.BinarySearchFunc(entries, path, func(e Entry, s string) int { return strings.Compare(e.Path, s) })
	if !ok || entries[idx].Type != "file" {
		return nil, invalidLibrary("path")
	}
	return openPrivate(r.dir, section+"/"+path)
}

func (l *Library) Open(ctx context.Context, id string) (*Reader, error) {
	return l.openReader(ctx, id, "", "read")
}

func (l *Library) openReader(ctx context.Context, id, objectID, kind string) (*Reader, error) {
	if err := l.Ready(); err != nil {
		return nil, err
	}
	r, err := l.Record(ctx, id)
	if err != nil {
		return nil, err
	}
	if r.Status != "available" {
		return nil, incompatibleLibrary("source_unverified")
	}
	var last error
	for _, o := range r.Objects {
		if objectID != "" && o.ID != objectID || o.Status != "available" {
			continue
		}
		rd, e := l.readObject(ctx, r, o, kind)
		if e == nil {
			return rd, nil
		}
		last = e
	}
	if last != nil {
		return nil, last
	}
	return nil, incompatibleLibrary("source_unverified")
}

func (l *Library) hold(ctx context.Context, kind, holder, id, objectID string) error {
	result, err := l.db.ExecContext(ctx, `INSERT INTO backup_refs(holder_kind,holder_id,backup_id,object_id)
 SELECT ?,?,m.backup_id,m.object_id FROM backup_object_members m JOIN workload_backups b ON m.backup_id=b.id JOIN backup_objects o ON m.object_id=o.id WHERE m.backup_id=? AND m.object_id=? AND b.status='available' AND o.status='available'`, kind, holder, id, objectID)
	if err != nil {
		return err
	}
	if n, _ := result.RowsAffected(); n != 1 {
		return conflictLibrary("backup_in_use")
	}
	return nil
}

func (l *Library) release(kind, holder string) error {
	_, err := l.db.Exec("DELETE FROM backup_refs WHERE holder_kind=? AND holder_id=?", kind, holder)
	return err
}

func (l *Library) readObject(ctx context.Context, r *Record, o Object, kind string) (*Reader, error) {
	holder := uuid.NewString()
	if err := l.hold(ctx, kind, holder, r.ID, o.ID); err != nil {
		return nil, err
	}
	var dir, extract string
	var reserved *reservation
	cleanup := func() error {
		var err error
		if extract != "" {
			err = removePrivate(l.primary.path, ".staging/"+holder)
		}
		if reserved != nil {
			reserved.release()
		}
		return errors.Join(err, l.release(kind, holder))
	}
	ok := false
	defer func() {
		if !ok {
			cleanup()
		}
	}()
	if o.Kind == "original" {
		if r.ManifestDigest != o.Digest {
			return nil, incompatibleLibrary("source_unverified")
		}
		dir = filepath.Join(l.primary.path, o.Path)
	} else {
		var err error
		reserved, err = l.reserve(l.primary, r.SizeBytes, false)
		if err != nil {
			return nil, err
		}
		extract, err = makePrivateDir(l.primary.path, ".staging/"+holder)
		if err != nil {
			return nil, err
		}
		dir = extract
	}
	m, err := l.verifyObject(ctx, o, r.ID, extract)
	if err != nil {
		return nil, err
	}
	ok = true
	return &Reader{Record: r, Entries: m.Entries, Deployment: m.Deployment, Object: o, dir: dir, release: cleanup}, nil
}
