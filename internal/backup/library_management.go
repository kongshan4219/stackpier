package backup

import (
	"archive/tar"
	"compress/gzip"
	"context"
	"errors"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/google/uuid"

	"github.com/kongshan4219/stackpier/internal/apperr"
)

func (l *Library) Storage() map[string]any {
	l.serial.Lock()
	defer l.serial.Unlock()
	view := func(r *libraryRoot) map[string]any {
		v, err := r.check()
		if r == l.primary && err == nil {
			err = l.Ready()
		}
		s := map[string]any{"id": r.ID, "destination_id": r.DestinationID, "path": r.path, "kind": r.Role, "device": r.Device, "mount_point": r.MountPoint, "free_bytes": v.Free, "min_free_bytes": r.minFree, "status": "ready", "format_version": r.FormatVersion}
		if r == l.primary {
			s["applied_sequence"] = l.sequence
		}
		if err != nil {
			s["status"] = "unavailable"
			s["reason"] = libraryReason(err)
		}
		return s
	}
	var independent map[string]any
	if l.independent != nil {
		independent = view(l.independent)
	}
	destinations := []map[string]any{}
	for _, d := range l.cfg.BackupDestinations {
		s := view(l.roots[d.ID])
		s["readonly"] = true
		destinations = append(destinations, s)
	}
	webhooks := []string{}
	for _, d := range l.cfg.BackupWebhooks {
		webhooks = append(webhooks, d.ID)
	}
	mode := "single"
	if l.DualDisk() {
		mode = "dual"
	}
	inspection := InspectBackupPaths(l.cfg.WorkloadBackupDir, l.cfg.BackupIndependentDir)
	return map[string]any{
		"storage_mode":       mode,
		"primary":            view(l.primary),
		"independent":        independent,
		"path_inspection":    inspection,
		"destinations":       destinations,
		"limits":             l.cfg.BackupLimits,
		"webhook_ids":        webhooks,
		"legacy_readonly":    len(l.cfg.BackupDestinations) > 0,
	}
}

func (l *Library) reconcileScope(ctx context.Context) (map[string]any, error) {
	l.serial.Lock()
	defer l.serial.Unlock()
	scope := map[string]any{"store_id": l.StoreID(), "path": l.primary.path, "applied_sequence": l.sequence, "applied_digest": l.head}
	if _, err := l.primary.check(); err != nil {
		return scope, err
	}
	paths, err := l.libraryIDs(ctx, "SELECT relative_path FROM backup_objects WHERE store_id=? AND status!='deleted'", l.primary.ID)
	if err != nil {
		return scope, err
	}
	known := map[string]bool{}
	for _, p := range paths {
		known[p] = true
	}
	var orphans []string
	for _, sub := range []string{"plans", "manual", "archives", "imports"} {
		err = filepath.WalkDir(filepath.Join(l.primary.path, sub), func(name string, d fs.DirEntry, e error) error {
			if os.IsNotExist(e) {
				return nil
			}
			if e != nil {
				return e
			}
			if ctx.Err() != nil {
				return ctx.Err()
			}
			if d.IsDir() && libraryUUID(d.Name()) {
				rel, _ := filepath.Rel(l.primary.path, name)
				if known[filepath.ToSlash(rel)] {
					return filepath.SkipDir
				}
				if st, e := os.Lstat(filepath.Join(name, "manifest.json")); e == nil && st.Mode().IsRegular() {
					orphans = append(orphans, libraryDigest([]byte(rel)))
					return filepath.SkipDir
				}
			}
			return nil
		})
		if err != nil {
			return scope, err
		}
	}
	scope["orphan_count"] = len(orphans)
	scope["orphan_ids"] = orphans
	return scope, nil
}

func (l *Library) PreviewReconcile(ctx context.Context) map[string]any {
	scope, err := l.reconcileScope(ctx)
	return Preview("reconcile", scope, previewIssues(err), nil)
}

func (l *Library) Reconcile(ctx context.Context, token string) (string, error) {
	scope, err := l.reconcileScope(ctx)
	if err != nil {
		return "", err
	}
	if err = Confirm("reconcile", scope, token); err != nil {
		return "", err
	}
	return l.StartOperation(ctx, "reconcile", l.primary.ID, func(ctx context.Context) (string, error) {
		l.serial.Lock()
		defer l.serial.Unlock()
		if scope["applied_sequence"] != l.sequence {
			return "", conflictLibrary("preview_stale")
		}
		if err := l.replay(ctx, true); err != nil {
			l.review.Store(true)
			return "", err
		}
		return l.primary.ID, l.recheckIndex(ctx)
	})
}

// A valid journal proves which bytes were accepted, not that those bytes
// still exist. Keep intact replicas usable while isolating damaged objects.
func (l *Library) recheckIndex(ctx context.Context) error {
	ids, err := l.libraryIDs(ctx, "SELECT id FROM backup_objects WHERE status IN ('available','quarantined') ORDER BY id")
	if err != nil {
		return err
	}
	var failure error
	affected := map[string]bool{}
	for _, id := range ids {
		o, err := l.Object(ctx, id)
		if err != nil {
			return err
		}
		if _, err = l.roots[o.DestinationID].check(); err != nil {
			failure = err
			continue
		}
		state := "available"
		if _, err = l.verifyObject(ctx, *o, "", ""); err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			failure = incompatibleLibrary("source_unverified")
			state = "quarantined"
		}
		if _, err = l.db.ExecContext(ctx, "UPDATE backup_objects SET status=?,verified_at=? WHERE id=?", state, libraryNow(), o.ID); err != nil {
			return err
		}
		for _, backup := range o.BackupIDs {
			affected[backup] = true
		}
	}
	for id := range affected {
		_, err = l.db.ExecContext(ctx, `UPDATE workload_backups SET status=CASE WHEN EXISTS(
   SELECT 1 FROM backup_object_members m JOIN backup_objects o ON m.object_id=o.id WHERE m.backup_id=? AND o.status='available'
  ) THEN 'available' ELSE 'quarantined' END, verified_at=? WHERE id=? AND status IN ('available','quarantined')`, id, libraryNow(), id)
		if err != nil {
			return err
		}
	}
	return failure
}

func (l *Library) Protect(ctx context.Context, id string, revision int, protected, confirm bool) (*Record, error) {
	if err := l.ensureActiveV2(ctx); err != nil {
		return nil, err
	}
	l.serial.Lock()
	defer l.serial.Unlock()
	if err := l.Ready(); err != nil {
		return nil, err
	}
	r, err := l.Record(ctx, id)
	if err != nil {
		return nil, err
	}
	if r.Revision != revision {
		return nil, libraryRevision(r.Revision)
	}
	if r.Status != "available" && r.Status != "quarantined" {
		return nil, conflictLibrary("backup_in_use")
	}
	if !protected && !confirm {
		return nil, invalidLibrary("confirm")
	}
	if r.Protected != protected {
		if err = l.appendEntry(ctx, journalEntry{OperationID: uuid.NewString(), Stage: "protection", BackupID: id, Protected: protected, Revision: revision + 1}); err != nil {
			return nil, err
		}
	}
	return l.Record(ctx, id)
}

func libraryRevision(current int) error {
	return apperr.New(409, apperr.CodeConflict, "备份已更新，请刷新", map[string]any{"revision": current, "reason": "revision_changed"})
}

func (l *Library) Verify(ctx context.Context, id string) (string, error) {
	if _, err := l.Record(ctx, id); err != nil {
		return "", err
	}
	return l.StartOperation(ctx, "verify", id, func(ctx context.Context) (string, error) {
		holder := uuid.NewString()
		r, err := l.Record(ctx, id)
		if err != nil {
			return "", err
		}
		if r.Status != "available" && r.Status != "quarantined" {
			return "", conflictLibrary("backup_in_use")
		}
		claim, err := l.db.ExecContext(ctx, `INSERT INTO backup_refs(holder_kind,holder_id,backup_id) SELECT 'verify',?,id FROM workload_backups WHERE id=? AND status IN ('available','quarantined')`, holder, id)
		if err != nil {
			return "", err
		}
		if n, _ := claim.RowsAffected(); n != 1 {
			return "", conflictLibrary("backup_in_use")
		}
		defer l.release("verify", holder)
		valid := 0
		var failure error
		for _, o := range r.Objects {
			if o.Status == "deleting" {
				return "", conflictLibrary("backup_in_use")
			}
			state := "available"
			_, e := l.verifyObject(ctx, o, id, "")
			if e != nil {
				failure = e
				state = "quarantined"
			} else {
				valid++
			}
			if _, err = l.db.ExecContext(ctx, "UPDATE backup_objects SET status=?,verified_at=? WHERE id=?", state, libraryNow(), o.ID); err != nil {
				return "", err
			}
		}
		status, reason := "available", ""
		if valid == 0 {
			status = "quarantined"
			failure = incompatibleLibrary("source_unverified")
		}
		if failure != nil {
			reason = libraryReason(failure)
		}
		if _, err = l.db.ExecContext(ctx, "UPDATE workload_backups SET status=?,verified_at=?,revision=revision+1 WHERE id=? AND status IN ('available','quarantined')", status, libraryNow(), id); err != nil {
			return "", err
		}
		if err = libraryEvent(ctx, l.db, holder, id, "verify", reason); err != nil {
			return "", err
		}
		return id, failure
	})
}

const (
	DownloadFormatRaw   = "raw"
	DownloadFormatTarGz = "tar_gz"
	DownloadFormatTar   = "tar"

	DownloadModeFiles         = "files"
	DownloadModeArchiveMember = "archive_member"
)

type DownloadTarget struct {
	Filename    string
	Format      string
	ContentType string
	SizeBytes   int64
}

type DownloadInput struct {
	ObjectID string `json:"object_id"`
	Mode     string `json:"mode,omitempty"`
	Token    string `json:"confirm_token,omitempty"`
}

func safeDownloadFilename(name string) (string, error) {
	if name == "" || name == "." || name == ".." || !utf8.ValidString(name) {
		return "", incompatibleLibrary("source_unverified")
	}
	for _, r := range name {
		if r == '/' || r == '\\' || r < 0x20 || r == 0x7f {
			return "", incompatibleLibrary("source_unverified")
		}
	}
	return name, nil
}

func resolveDownloadTarget(backupID string, entries []Entry) (DownloadTarget, error) {
	if len(entries) == 0 {
		return DownloadTarget{}, incompatibleLibrary("empty_backup")
	}
	if len(entries) == 1 && entries[0].Type == "file" {
		name, err := safeDownloadFilename(path.Base(entries[0].Path))
		if err != nil {
			return DownloadTarget{}, err
		}
		return DownloadTarget{
			Filename:    name,
			Format:      DownloadFormatRaw,
			ContentType: "application/octet-stream",
			SizeBytes:   entries[0].Size,
		}, nil
	}
	name, err := safeDownloadFilename(backupID + ".tar.gz")
	if err != nil {
		return DownloadTarget{}, err
	}
	return DownloadTarget{
		Filename:    name,
		Format:      DownloadFormatTarGz,
		ContentType: "application/gzip",
		SizeBytes:   -1,
	}, nil
}

func (l *Library) loadVerifiedObjectManifest(ctx context.Context, r *Record, o Object) (*manifest, error) {
	if o.Status != "available" {
		return nil, incompatibleLibrary("source_unverified")
	}
	if o.Layout == ArchiveLayoutRecoveryV4 || o.RecoveryPoint != "" {
		m, _, err := l.loadV4Manifest(o)
		if err != nil {
			return nil, err
		}
		if m.Record.ID != r.ID {
			return nil, incompatibleLibrary("source_unverified")
		}
		return &manifest{FormatVersion: archiveFormatVersionV4, StoreID: m.StoreID, Record: m.Record, Entries: m.Entries}, nil
	}
	dir, err := l.objectDirectory(o)
	if err != nil {
		return nil, err
	}
	if o.Kind == "original" {
		if o.Digest != r.ManifestDigest {
			return nil, incompatibleLibrary("source_unverified")
		}
		raw, err := readPrivate(dir, "manifest.json", maxLibraryManifest)
		if err != nil || libraryDigest(raw) != o.Digest {
			return nil, incompatibleLibrary("source_unverified")
		}
		return l.parseManifest(raw, r.ID, r.ManifestDigest)
	}
	d, _, err := archiveDescriptor(dir, o)
	if err != nil {
		return nil, err
	}
	item, ok := d.findMember(r.ID)
	if !ok || item.Digest != r.ManifestDigest {
		return nil, incompatibleLibrary("source_unverified")
	}
	if d.isIndependent() {
		return l.verifyIndependentMetadata(ctx, dir, d, r.ID)
	}
	// Fast path: if an available original object with the exact same verified
	// manifest digest exists, read manifest.json directly without scanning the archive.
	for _, cand := range r.Objects {
		if cand.Kind == "original" && cand.Status == "available" && cand.Digest == r.ManifestDigest {
			if origDir, e := l.objectDirectory(cand); e == nil {
				if raw, e := readPrivate(origDir, "manifest.json", maxLibraryManifest); e == nil {
					if m, e := l.parseManifest(raw, r.ID, r.ManifestDigest); e == nil {
						return m, nil
					}
				}
			}
		}
	}
	// Fallback when only archive/copy objects remain: stream tar headers until
	// the selected member's manifest.json is found and verified against r.ManifestDigest.
	f, err := openPrivate(dir, archiveName(d.Compression))
	if err != nil {
		return nil, incompatibleLibrary("source_unverified")
	}
	defer f.Close()
	var src io.Reader = &contextReader{ctx: ctx, r: f}
	if d.Compression == "gzip" {
		gz, e := gzip.NewReader(src)
		if e != nil {
			return nil, incompatibleLibrary("source_unverified")
		}
		defer gz.Close()
		src = gz
	}
	tr := tar.NewReader(src)
	wantName := r.ID + "/manifest.json"
	for {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		h, e := tr.Next()
		if errors.Is(e, io.EOF) {
			return nil, incompatibleLibrary("source_unverified")
		}
		if e != nil {
			return nil, incompatibleLibrary("source_unverified")
		}
		if h.Name == wantName && h.Typeflag == tar.TypeReg && h.Size <= maxLibraryManifest {
			raw, e := io.ReadAll(io.LimitReader(tr, maxLibraryManifest))
			if e != nil {
				return nil, incompatibleLibrary("source_unverified")
			}
			return l.parseManifest(raw, r.ID, r.ManifestDigest)
		}
	}
}

func (l *Library) downloadScope(ctx context.Context, id string, in DownloadInput) (map[string]any, *Record, DownloadTarget, error) {
	mode := in.Mode
	if mode == "" {
		mode = DownloadModeFiles
	}
	if mode != DownloadModeFiles && mode != DownloadModeArchiveMember {
		return nil, nil, DownloadTarget{}, invalidLibrary("mode")
	}
	r, err := l.Record(ctx, id)
	if err != nil {
		return nil, nil, DownloadTarget{}, err
	}
	scope := map[string]any{"backup_id": id, "revision": r.Revision, "manifest_digest": r.ManifestDigest, "size_bytes": r.SizeBytes, "store_id": l.StoreID()}
	if mode == DownloadModeArchiveMember {
		scope["download_mode"] = mode
	}
	if err = l.Ready(); err != nil {
		return scope, r, DownloadTarget{}, err
	}
	if r.Status != "available" {
		return scope, r, DownloadTarget{}, incompatibleLibrary("source_unverified")
	}
	for _, o := range r.Objects {
		if in.ObjectID != "" && o.ID != in.ObjectID || o.Status != "available" {
			continue
		}
		if mode == DownloadModeArchiveMember {
			if o.Kind == "original" {
				continue
			}
			if o.Layout == ArchiveLayoutRecoveryV4 || o.RecoveryPoint != "" {
				vm, _, vmErr := l.loadV4Manifest(o)
				if vmErr != nil || vm.Record.ID != r.ID {
					continue
				}
				name, nErr := sanitizeMemberFilename(r.WorkloadName, r.ID, vm.Compression)
				if nErr != nil {
					return scope, r, DownloadTarget{}, nErr
				}
				format, ctype := DownloadFormatTar, "application/x-tar"
				if vm.Compression == "gzip" {
					format, ctype = DownloadFormatTarGz, "application/gzip"
				}
				target := DownloadTarget{Filename: name, Format: format, ContentType: ctype, SizeBytes: vm.PayloadSize}
				scope["object_id"], scope["object_digest"], scope["destination_id"] = o.ID, o.Digest, o.DestinationID
				scope["archive_layout"] = ArchiveLayoutRecoveryV4
				scope["member_archive_sha256"] = vm.PayloadSHA256
				scope["download_filename"] = target.Filename
				scope["download_format"] = target.Format
				scope["download_size_bytes"] = target.SizeBytes
				return scope, r, target, nil
			}
			dir, dirErr := l.objectDirectory(o)
			if dirErr != nil {
				continue
			}
			d, _, dErr := archiveDescriptor(dir, o)
			if dErr != nil || !d.isIndependent() || d.StoreID != l.primary.ID {
				continue
			}
			item, ok := d.findMember(r.ID)
			if !ok || item.Digest != r.ManifestDigest {
				continue
			}
			if _, err := l.verifyIndependentMetadata(ctx, dir, d, r.ID); err != nil {
				continue
			}
			target, tErr := resolveArchiveMemberTarget(r, item)
			if tErr != nil {
				return scope, r, DownloadTarget{}, tErr
			}
			scope["object_id"], scope["object_digest"], scope["destination_id"] = o.ID, o.Digest, o.DestinationID
			scope["archive_layout"] = ArchiveLayoutIndependentMembers
			scope["member_archive_sha256"] = item.ArchiveSHA256
			scope["download_filename"] = target.Filename
			scope["download_format"] = target.Format
			scope["download_size_bytes"] = target.SizeBytes
			return scope, r, target, nil
		}
		m, mErr := l.loadVerifiedObjectManifest(ctx, r, o)
		if mErr != nil {
			continue
		}
		target, tErr := resolveDownloadTarget(id, m.Entries)
		if tErr != nil {
			return scope, r, DownloadTarget{}, tErr
		}
		scope["object_id"], scope["object_digest"], scope["destination_id"] = o.ID, o.Digest, o.DestinationID
		scope["download_filename"] = target.Filename
		scope["download_format"] = target.Format
		if target.SizeBytes >= 0 {
			scope["download_size_bytes"] = target.SizeBytes
		}
		return scope, r, target, nil
	}
	return scope, r, DownloadTarget{}, incompatibleLibrary("source_unverified")
}

func (l *Library) PreviewDownload(ctx context.Context, id string, in DownloadInput) (map[string]any, error) {
	scope, r, _, err := l.downloadScope(ctx, id, in)
	if r == nil {
		return nil, err
	}
	return Preview("download", scope, previewIssues(err), plainWarnings(false)), nil
}

func (l *Library) Download(ctx context.Context, id string, in DownloadInput, begin func(target DownloadTarget) io.Writer) (err error) {
	scope, r, target, err := l.downloadScope(ctx, id, in)
	if err != nil {
		return err
	}
	if err = Confirm("download", scope, in.Token); err != nil {
		return err
	}
	objectID := scope["object_id"].(string)
	op := uuid.NewString()
	if err = libraryEvent(ctx, l.db, op, id, "download", "started"); err != nil {
		return err
	}
	defer func() {
		result := "completed"
		if err != nil {
			result = "failed"
		}
		err = errors.Join(err, libraryEvent(context.WithoutCancel(ctx), l.db, op, id, "download", result))
	}()
	for _, o := range r.Objects {
		if o.ID == objectID && o.Kind != "original" {
			if o.Layout == ArchiveLayoutRecoveryV4 || o.RecoveryPoint != "" {
				if in.Mode == DownloadModeArchiveMember {
					return l.downloadV4Member(ctx, r, o, target, begin)
				}
				return l.downloadV4Files(ctx, r, o, target, begin)
			}
			if in.Mode == DownloadModeArchiveMember {
				return l.downloadArchiveMember(ctx, r, o, target, begin)
			}
			return l.downloadArchive(ctx, r, o, target, begin)
		}
	}
	rd, err := l.openReader(ctx, id, objectID, "download")
	if err != nil {
		return err
	}
	defer rd.Close()
	actualTarget, err := resolveDownloadTarget(id, rd.Entries)
	if err != nil {
		return err
	}
	if actualTarget != target {
		return incompatibleLibrary("source_unverified")
	}
	dst := begin(actualTarget)
	if dst == nil {
		return invalidLibrary("download")
	}
	ctxDst := &contextWriter{ctx: ctx, w: dst}
	if actualTarget.Format == DownloadFormatRaw {
		return rd.streamFile(ctxDst, "payload", rd.Entries[0])
	}
	_, _, err = rd.writeTarGz(ctx, ctxDst, 0, true, false)
	return err
}

func (l *Library) deleteScope(ctx context.Context, id string) (map[string]any, error) {
	r, err := l.Record(ctx, id)
	if err != nil {
		return nil, err
	}
	refs, err := l.libraryIDs(ctx, `SELECT DISTINCT holder_kind||':'||holder_id FROM backup_refs WHERE backup_id=?1 OR object_id IN (SELECT object_id FROM backup_object_members WHERE backup_id=?1)
	UNION SELECT 'attempt:'||c.operation_id FROM backup_claims c JOIN workload_backups b ON c.operation_id=b.attempt_id WHERE b.id=?1
	UNION SELECT 'batch:'||x.id FROM backup_batches x JOIN workload_backups b ON b.batch_id=x.id WHERE b.id=?1 AND x.status IN ('queued','running','needs_review') ORDER BY 1`, id)
	if err != nil {
		return nil, err
	}
	scope := map[string]any{"backup_id": id, "revision": r.Revision, "objects": r.Objects, "references": refs, "protected": r.Protected, "remaining_copies": 0}
	var shared []string
	var blocked int64
	for _, o := range r.Objects {
		if len(o.BackupIDs) > 1 {
			shared = append(shared, o.ID)
			blocked += o.SizeBytes
		}
	}
	scope["shared_objects"], scope["unreclaimable_bytes"] = shared, blocked
	if r.Protected {
		return scope, conflictLibrary("backup_protected")
	}
	if len(refs) > 0 || len(shared) > 0 || r.Status != "available" {
		return scope, conflictLibrary("backup_in_use")
	}
	if len(r.Objects) == 0 {
		return scope, incompatibleLibrary("source_unverified")
	}
	for _, o := range r.Objects {
		if err = l.checkObjectManifest(o); err != nil {
			return scope, err
		}
	}
	return scope, l.Ready()
}

func (l *Library) PreviewDelete(ctx context.Context, id string) (map[string]any, error) {
	scope, err := l.deleteScope(ctx, id)
	if scope == nil {
		return nil, err
	}
	return Preview("delete", scope, previewIssues(err), nil), nil
}

func (l *Library) Delete(ctx context.Context, id string, revision int, confirm, token string) (string, error) {
	if err := l.ensureActiveV2(ctx); err != nil {
		return "", err
	}
	scope, err := l.deleteScope(ctx, id)
	if err != nil {
		return "", err
	}
	if confirm != id {
		return "", invalidLibrary("confirm_id")
	}
	if now := scope["revision"].(int); now != revision {
		return "", libraryRevision(now)
	}
	if err = Confirm("delete", scope, token); err != nil {
		return "", err
	}
	return l.StartOperation(ctx, "delete", id, func(ctx context.Context) (string, error) {
		current, err := l.deleteScope(ctx, id)
		if err != nil {
			return "", err
		}
		if err = Confirm("delete", current, token); err != nil {
			return "", err
		}
		// The last replica can fail verification even when its manifest is
		// intact. Finish checking the whole selection before removing bytes.
		objects := current["objects"].([]Object)
		for _, o := range objects {
			if _, err = l.verifyObject(ctx, o, id, ""); err != nil {
				return "", err
			}
		}
		for _, o := range objects {
			if err = l.deleteObject(ctx, o); err != nil {
				return "", err
			}
		}
		return id, nil
	})
}

func (l *Library) deleteObject(ctx context.Context, o Object) error {
	return l.deleteChecked(ctx, o, nil)
}

func (l *Library) deleteChecked(ctx context.Context, o Object, scope *CleanupScope) error {
	l.serial.Lock()
	defer l.serial.Unlock()
	if err := l.Ready(); err != nil {
		return err
	}
	root := l.roots[o.DestinationID]
	if _, err := root.check(); err != nil {
		return err
	}
	if !validObjectPath(o) || o.StoreID != root.ID {
		return incompatibleLibrary("unsafe_target")
	}
	// Both read references and restore drafts are checked in the same write
	// transaction that takes the object out of circulation.
	tx, err := l.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	// Verification may involve a large archive. The plan and cancellation
	// state can both change during that I/O, so bind them to admission here.
	if scope != nil && scope.Revision != 0 {
		var current bool
		err = tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM backup_plans p
		 WHERE p.id=? AND p.revision=? AND p.deleted_at IS NULL AND (?='' OR EXISTS(
		  SELECT 1 FROM backup_batches b WHERE b.id=? AND b.plan_id=p.id AND b.plan_revision=p.revision
		  AND b.cancelled=0 AND b.status='running' AND b.origin_id IS NULL)))`,
			scope.PlanID, scope.Revision, scope.batchID, scope.batchID).Scan(&current)
		if err != nil {
			return err
		}
		if !current {
			return conflictLibrary("preview_stale")
		}
	}
	claim, err := tx.ExecContext(ctx, `UPDATE backup_objects SET status='deleting' WHERE id=? AND status='available' AND digest=?
 AND NOT EXISTS(SELECT 1 FROM backup_object_members m JOIN workload_backups b ON m.backup_id=b.id
 WHERE m.object_id=? AND (b.protected=1 OR b.status!='available' OR EXISTS(SELECT 1 FROM backup_refs WHERE backup_id=b.id OR object_id=m.object_id)
 OR EXISTS(SELECT 1 FROM backup_claims WHERE operation_id=b.attempt_id)
 OR EXISTS(SELECT 1 FROM backup_batches WHERE id=b.batch_id AND status IN ('queued','running','needs_review'))))`, o.ID, o.Digest, o.ID)
	if err != nil {
		return err
	}
	if n, _ := claim.RowsAffected(); n != 1 {
		return conflictLibrary("backup_in_use")
	}
	if _, err = tx.ExecContext(ctx, `UPDATE workload_backups SET status='deleting' WHERE id IN(SELECT backup_id FROM backup_object_members WHERE object_id=?)`, o.ID); err != nil {
		return err
	}
	if err = tx.Commit(); err != nil {
		return err
	}
	j := journalEntry{OperationID: uuid.NewString(), Stage: "delete_intended", Object: &o, Path: o.Path}
	if err = l.appendEntry(context.WithoutCancel(ctx), j); err != nil {
		l.review.Store(true)
		return err
	}
	if err = l.resumeDeletion(context.WithoutCancel(ctx), j, root); err != nil {
		l.review.Store(true)
	}
	return err
}

func validObjectPath(o Object) bool {
	parts := strings.Split(o.Path, "/")
	if o.Layout == ArchiveLayoutRecoveryV4 || o.RecoveryPoint != "" {
		if len(parts) != 2 || !isRecoveryPointDir(parts[0]) || !isMemberDirName(parts[1]) {
			return false
		}
		return (o.Kind == "archive" || o.Kind == "copy") && libraryUUID(o.ID)
	}
	prefix := parts[0]
	switch o.Kind {
	case "original":
		if len(parts) != 1+len(parts[1:]) {
			return false
		}
		if len(o.BackupIDs) != 1 || parts[len(parts)-1] != o.BackupIDs[0] || !(prefix == "imports" && len(parts) == 2 || prefix == "manual" && len(parts) == 3 || prefix == "plans" && len(parts) == 5) {
			return false
		}
	case "archive":
		if len(parts) != 5 || prefix != "archives" || parts[4] != o.ID {
			return false
		}
	case "copy":
		return len(parts) == 2 && libraryUUID(parts[0]) && parts[1] == o.ID && libraryUUID(o.ID)
	default:
		return false
	}
	return !slices.ContainsFunc(parts[1:], func(s string) bool { return !libraryUUID(s) })
}

func (l *Library) resumeDeletion(ctx context.Context, j journalEntry, root *libraryRoot) error {
	o := j.Object
	isV4 := o.Layout == ArchiveLayoutRecoveryV4 || o.RecoveryPoint != ""
	if !validObjectPath(*o) || (!isV4 && o.Kind == "copy" && !strings.HasPrefix(o.Path, l.primary.ID+"/")) {
		return incompatibleLibrary("unsafe_target")
	}
	trash := ".staging/deleting-" + j.OperationID
	src, err := privatePath(root.path, j.Path)
	if err == nil {
		raw, e := readPrivate(src, "manifest.json", maxLibraryManifest)
		if e != nil || libraryDigest(raw) != o.Digest {
			return incompatibleLibrary("source_unverified")
		}
		if e = movePrivate(src, filepath.Join(root.path, trash)); e != nil {
			return e
		}
	} else if !os.IsNotExist(err) {
		return err
	}
	if err = removePrivate(root.path, trash); err != nil {
		return err
	}
	if err = syncPrivateDir(filepath.Join(root.path, ".staging")); err != nil {
		return err
	}
	if isV4 {
		_ = l.pruneRecoveryPointDirLocked(ctx, root, o.RecoveryPoint, o.ID)
	}
	j.Stage = "deleted"
	return l.appendEntry(ctx, j)
}
