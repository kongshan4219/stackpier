package backup

import (
	"archive/tar"
	"context"
	"errors"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"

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
	destinations := []map[string]any{}
	for _, d := range l.cfg.BackupDestinations {
		destinations = append(destinations, view(l.roots[d.ID]))
	}
	webhooks := []string{}
	for _, d := range l.cfg.BackupWebhooks {
		webhooks = append(webhooks, d.ID)
	}
	return map[string]any{"primary": view(l.primary), "destinations": destinations, "limits": l.cfg.BackupLimits, "webhook_ids": webhooks}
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

type DownloadInput struct {
	ObjectID string `json:"object_id"`
	Scope    string `json:"scope"`
	Token    string `json:"confirm_token,omitempty"`
}

func (l *Library) downloadScope(ctx context.Context, id string, in DownloadInput) (map[string]any, *Record, error) {
	r, err := l.Record(ctx, id)
	if err != nil {
		return nil, nil, err
	}
	if in.Scope == "" {
		in.Scope = "member"
	}
	if in.Scope != "member" && in.Scope != "package" {
		return nil, nil, invalidLibrary("scope")
	}
	scope := map[string]any{"backup_id": id, "revision": r.Revision, "scope": in.Scope, "content_mode": r.ContentMode, "manifest_digest": r.ManifestDigest, "size_bytes": r.SizeBytes, "store_id": l.StoreID()}
	if err = l.Ready(); err != nil {
		return scope, r, err
	}
	if r.Status != "available" {
		return scope, r, incompatibleLibrary("source_unverified")
	}
	for _, o := range r.Objects {
		if in.ObjectID != "" && o.ID != in.ObjectID || o.Status != "available" {
			continue
		}
		if err = l.checkObjectManifest(o); err != nil {
			continue
		}
		scope["object_id"], scope["object_digest"], scope["destination_id"] = o.ID, o.Digest, o.DestinationID
		if in.Scope == "package" && o.Kind != "original" {
			// All members in the complete package must be independently included in
			// the authorization. A single-member request never reaches this route.
			scope["backup_ids"] = o.BackupIDs
			for _, memberID := range o.BackupIDs {
				member, e := l.Record(ctx, memberID)
				if e != nil || member.Status != "available" {
					return scope, r, incompatibleLibrary("source_unverified")
				}
				if member.ContentMode == "disaster" {
					scope["content_mode"] = "disaster"
				}
			}
			scope["size_bytes"] = o.SizeBytes
		}
		return scope, r, nil
	}
	return scope, r, incompatibleLibrary("source_unverified")
}

func (l *Library) PreviewDownload(ctx context.Context, id string, in DownloadInput) (map[string]any, error) {
	scope, r, err := l.downloadScope(ctx, id, in)
	if r == nil {
		return nil, err
	}
	return Preview("download", scope, previewIssues(err), plainWarnings(scope["content_mode"] == "disaster")), nil
}

func (l *Library) Download(ctx context.Context, id string, in DownloadInput, begin func(name string, size int64) io.Writer) (err error) {
	scope, _, err := l.downloadScope(ctx, id, in)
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
	if ids, ok := scope["backup_ids"].([]string); ok {
		obj, e := l.Object(ctx, objectID)
		if e != nil {
			return e
		}
		defer l.release("download", op)
		for _, memberID := range ids {
			if err = l.hold(ctx, "download", op, memberID, objectID); err != nil {
				return err
			}
			if memberID != id {
				if err = libraryEvent(ctx, l.db, op, memberID, "download", "package"); err != nil {
					return err
				}
			}
		}
		if _, err = l.verifyObject(ctx, *obj, "", ""); err != nil {
			return err
		}
		dir := filepath.Join(l.roots[obj.DestinationID].path, obj.Path)
		d, _, e := archiveDescriptor(dir, *obj)
		if e != nil {
			return e
		}
		name := archiveName(d.Compression)
		file, e := openPrivate(dir, name)
		if e != nil {
			return e
		}
		defer file.Close()
		_, err = io.CopyN(begin(obj.ID+"-"+name, d.Size), file, d.Size)
		return err
	}
	rd, err := l.openReader(ctx, id, objectID, "download")
	if err != nil {
		return err
	}
	defer rd.Close()
	if in.Scope != "package" && len(rd.Entries) == 1 && rd.Entries[0].Type == "file" {
		e := rd.Entries[0]
		return rd.streamFile(begin(filepath.Base(e.Path), e.Size), "payload", e)
	}
	tw := tar.NewWriter(begin(id+".tar", -1))
	if err = writeMember(tw, rd, "", in.Scope == "package"); err != nil {
		return err
	}
	return tw.Close()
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
	prefix := parts[0]
	switch o.Kind {
	case "original":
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
	if !validObjectPath(*o) || o.Kind == "copy" && !strings.HasPrefix(o.Path, l.primary.ID+"/") {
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
	j.Stage = "deleted"
	return l.appendEntry(ctx, j)
}
