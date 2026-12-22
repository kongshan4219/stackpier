package backup

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
)

// No request bodies, program output, environment or SQL are journaled. Each
// operation is durable before the corresponding SQLite cursor advances.
type journalEntry struct {
	StoreID     string  `json:"store_id"`
	Sequence    int64   `json:"sequence"`
	Previous    string  `json:"previous"`
	OperationID string  `json:"operation_id"`
	Stage       string  `json:"stage"`
	CreatedAt   string  `json:"created_at"`
	WorkloadID  string  `json:"workload_id,omitempty"`
	ServerID    string  `json:"server_id,omitempty"`
	Record      *Record `json:"record,omitempty"`
	Object      *Object `json:"object,omitempty"`
	Path        string  `json:"path,omitempty"`
	BackupID    string  `json:"backup_id,omitempty"`
	Protected   bool    `json:"protected,omitempty"`
	Revision    int     `json:"revision,omitempty"`
}

func (j journalEntry) file() string { return fmt.Sprintf("%020d-%s.json", j.Sequence, j.OperationID) }
func (l *Library) Journal(ctx context.Context, op, stage, workload, server string) error {
	switch stage {
	case "exporting", "dispatched", "acknowledged", "resolved", "restoring", "write_intent", "publish_intent", "consumed", "server_destroyed":
	default:
		return invalidLibrary("stage")
	}
	if !libraryUUID(op) || !libraryUUID(workload) || !libraryUUID(server) {
		return invalidLibrary("operation_id")
	}
	if err := l.ensureActiveV2(ctx); err != nil {
		return err
	}
	l.serial.Lock()
	defer l.serial.Unlock()
	if err := l.Ready(); err != nil {
		return err
	}
	if stage == "server_destroyed" {
		var pending bool
		if err := l.db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM backup_abandonments
			WHERE operation_id=? AND workload_id=? AND server_id=?)`, op, workload, server).Scan(&pending); err != nil {
			return err
		}
		if !pending {
			return conflictLibrary("preview_stale")
		}
	}
	return l.appendEntry(ctx, journalEntry{OperationID: op, Stage: stage, WorkloadID: workload, ServerID: server})
}

// Requires l.serial. After a durable write, cancellation cannot skip indexing.
func (l *Library) appendEntry(ctx context.Context, j journalEntry) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if _, err := l.primary.check(); err != nil {
		return err
	}
	if !libraryUUID(j.OperationID) {
		return invalidLibrary("operation_id")
	}
	if err := l.cfg.MarkBackupUsed(l.primary.ID); err != nil {
		return unavailableLibrary("store_unavailable")
	}
	j.StoreID, j.Sequence, j.Previous, j.CreatedAt = l.primary.ID, l.sequence+1, l.head, libraryNow()
	raw, err := json.Marshal(j)
	if err != nil {
		return err
	}
	if err = writePrivate(l.primary.path, "journal/"+j.file(), raw); err == nil {
		err = l.applyEntry(context.WithoutCancel(ctx), j, libraryDigest(raw), false)
	}
	if err != nil {
		l.review.Store(true)
	}
	return err
}

func (l *Library) applyEntry(ctx context.Context, j journalEntry, digest string, replay bool) error {
	tx, err := l.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	switch j.Stage {
	case "published":
		err = indexPublication(ctx, tx, j)
	case "protection":
		_, err = tx.ExecContext(ctx, "UPDATE workload_backups SET protected=?,revision=? WHERE id=? AND revision<=?", j.Protected, j.Revision, j.BackupID, j.Revision)
		if err == nil {
			err = libraryEvent(ctx, tx, j.OperationID, j.BackupID, "protection", fmt.Sprint(j.Protected))
		}
	case "deleted":
		_, err = tx.ExecContext(ctx, `UPDATE backup_objects SET status='deleted' WHERE id=? AND digest=?`, j.Object.ID, j.Object.Digest)
		for _, id := range j.Object.BackupIDs {
			if err != nil {
				break
			}
			_, err = tx.ExecContext(ctx, `UPDATE workload_backups SET status=CASE WHEN NOT EXISTS (SELECT 1 FROM backup_object_members m JOIN backup_objects o ON o.id=m.object_id WHERE m.backup_id=? AND o.status!='deleted') THEN 'deleted' ELSE 'available' END,revision=revision+1 WHERE id=?`, id, id)
			if err == nil {
				err = libraryEvent(ctx, tx, j.OperationID, id, "deleted", "")
			}
		}
	case "exporting", "dispatched", "restoring", "write_intent", "publish_intent", "consumed":
		if replay {
			// A journal entry cannot independently authorize a workload
			// publication. An older DB must verify the actual remote receipt
			// and consume it together with the matching release transaction.
			isExport := j.Stage == "exporting" || j.Stage == "dispatched"
			if !isExport {
				var consumed bool
				if err = tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM backup_restores WHERE id=? AND workload_id=? AND phase='consumed')`, j.OperationID, j.WorkloadID).Scan(&consumed); err != nil {
					return err
				}
				if consumed {
					break
				}
			}
			_, err = tx.ExecContext(ctx, `INSERT INTO backup_claims(workload_id,server_id,operation_id,reason,exporting) VALUES(?,?,?,'needs_review',?) ON CONFLICT(operation_id) DO UPDATE SET reason='needs_review'`, j.WorkloadID, j.ServerID, j.OperationID, isExport)
			if err == nil && !isExport {
				_, err = tx.ExecContext(ctx, `UPDATE backup_restores SET phase='needs_review' WHERE id=? AND phase!='consumed'`, j.OperationID)
			}
		}
	case "acknowledged", "resolved", "server_destroyed":
		if replay {
			err = replayTerminal(ctx, tx, j)
		}
		if err == nil && j.Stage == "server_destroyed" {
			// Clearing the outbox and advancing the journal cursor must be a
			// single commit. A restored database can predate the outbox row.
			_, err = tx.ExecContext(ctx, `DELETE FROM backup_abandonments WHERE operation_id=? AND workload_id=? AND server_id=?`, j.OperationID, j.WorkloadID, j.ServerID)
		}
	case "switched_v2":
		if replay {
			for _, table := range legacyMetadataTables {
				if _, err = tx.ExecContext(ctx, "DELETE FROM "+table); err != nil {
					return err
				}
			}
			if _, err = tx.ExecContext(ctx, `UPDATE backup_stores SET format_version=?`, backupFormatVersionV2); err == nil {
				_, err = tx.ExecContext(ctx, `UPDATE backup_system_state SET mode=?, switched_at=? WHERE id=1`, BackupModeV2Active, j.CreatedAt)
			}
		}
	case "publish_intended", "delete_intended", "aborted":
	default:
		return unavailableLibrary("reconciliation_required")
	}
	if err != nil {
		return err
	}
	result, err := tx.ExecContext(ctx, `UPDATE backup_stores SET applied_sequence=?,applied_digest=? WHERE id=? AND applied_sequence=? AND applied_digest=?`, j.Sequence, digest, j.StoreID, j.Sequence-1, j.Previous)
	if err != nil {
		return err
	}
	if n, _ := result.RowsAffected(); n != 1 {
		return unavailableLibrary("reconciliation_required")
	}
	if err = tx.Commit(); err != nil {
		return err
	}
	l.sequence, l.head = j.Sequence, digest
	return nil
}

func replayTerminal(ctx context.Context, tx *sql.Tx, j journalEntry) error {
	if !libraryUUID(j.WorkloadID) || !libraryUUID(j.ServerID) {
		return unavailableLibrary("reconciliation_required")
	}
	var mismatched bool
	err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM backup_claims WHERE operation_id=?1 AND (workload_id<>?2 OR server_id<>?3))
	 OR EXISTS(SELECT 1 FROM backup_restores WHERE id=?1 AND workload_id<>?2)
	 OR EXISTS(SELECT 1 FROM backup_abandonments WHERE operation_id=?1 AND (workload_id<>?2 OR server_id<>?3))`, j.OperationID, j.WorkloadID, j.ServerID).Scan(&mismatched)
	if err != nil {
		return err
	}
	if mismatched {
		return unavailableLibrary("reconciliation_required")
	}
	if _, err = tx.ExecContext(ctx, `DELETE FROM backup_claims WHERE operation_id=? AND workload_id=? AND server_id=?`, j.OperationID, j.WorkloadID, j.ServerID); err != nil {
		return err
	}
	// The remote result is final. Keep a completed local publication even
	// when the machine was destroyed before acknowledging the transfer.
	reason := ""
	switch j.Stage {
	case "resolved":
		reason = "resolved_failure"
	case "server_destroyed":
		reason = j.Stage
	}
	if _, err = tx.ExecContext(ctx, `UPDATE backup_attempts SET stage=CASE WHEN EXISTS(
	  SELECT 1 FROM workload_backups WHERE attempt_id=?1) THEN 'acknowledged' ELSE 'failed' END,
	  reason=?2,updated_at=?3 WHERE id=?1`, j.OperationID, reason, j.CreatedAt); err != nil {
		return err
	}
	if j.Stage != "server_destroyed" {
		return nil
	}
	if _, err = tx.ExecContext(ctx, `UPDATE backup_restores SET phase='abandoned',revision=revision+1
	   WHERE id=? AND workload_id=? AND phase NOT IN ('abandoned','consumed')`, j.OperationID, j.WorkloadID); err != nil {
		return err
	}
	if _, err = tx.ExecContext(ctx, `DELETE FROM backup_refs WHERE holder_kind='restore' AND holder_id=?`, j.OperationID); err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, `INSERT INTO backup_events(operation_id,sequence,backup_id,kind,reason,created_at)
	  SELECT ?1,coalesce((SELECT max(sequence) FROM backup_events WHERE operation_id=?1),0)+1,
	  coalesce((SELECT id FROM workload_backups WHERE attempt_id=?1),(SELECT backup_id FROM backup_restores WHERE id=?1),''),
	  'server_destroyed',?1,?2 WHERE NOT EXISTS(SELECT 1 FROM backup_events WHERE kind='server_destroyed' AND reason=?1)`, j.OperationID, j.CreatedAt)
	return err
}

func (l *Library) recoverLibrary(ctx context.Context) error {
	l.serial.Lock()
	defer l.serial.Unlock()
	// The exclusive lock proves that jobs owned by the previous process
	// cannot complete. Replay may still prove an import was published.
	l.staleReads = true
	replayErr := l.replay(ctx, false)
	_, err := l.db.ExecContext(ctx, `UPDATE backup_operations SET status='needs_review',reason='result_unknown',updated_at=? WHERE status IN ('queued','running')`, libraryNow())
	return errors.Join(replayErr, err)
}

func (l *Library) replay(ctx context.Context, confirmed bool) error {
	blocked := unavailableLibrary("reconciliation_required")
	var status string
	err := l.db.QueryRowContext(ctx, `SELECT applied_sequence,applied_digest,status FROM backup_stores WHERE id=?`, l.primary.ID).Scan(&l.sequence, &l.head, &status)
	if err != nil {
		return err
	}
	// A previous attempt may have stopped after recording the rollback
	// barrier. File reconciliation alone cannot reapprove automation.
	if status == "needs_review" {
		if err = PauseRestoredPlans(ctx, l.db); err != nil {
			return err
		}
	}
	journal, err := privatePath(l.primary.path, "journal")
	if err != nil {
		return err
	}
	files, err := os.ReadDir(journal)
	if err != nil {
		return err
	}
	var previous string
	var seq int64
	pending := map[string]journalEntry{}
	var lag []journalEntry
	var hashes []string
	for _, f := range files {
		if strings.HasPrefix(f.Name(), ".writing-") {
			continue
		}
		seq++
		var j journalEntry
		raw, e := readPrivate(journal, f.Name(), 4<<20)
		if e != nil || json.Unmarshal(raw, &j) != nil || !libraryUUID(j.OperationID) || j.StoreID != l.primary.ID || j.Sequence != seq || j.file() != f.Name() || j.Previous != previous {
			return blocked
		}
		previous = libraryDigest(raw)
		if seq == l.sequence && l.head != previous {
			return blocked
		}
		switch j.Stage {
		case "publish_intended", "delete_intended":
			if j.Object == nil || !safeLibraryPath(j.Path) || !libraryUUID(j.Object.ID) {
				return blocked
			}
			if _, exists := pending[j.OperationID]; exists {
				return blocked
			}
			pending[j.OperationID] = j
		case "published", "deleted", "aborted":
			p, ok := pending[j.OperationID]
			if !ok || (j.Stage == "deleted") != (p.Stage == "delete_intended") || j.Object == nil || !sameJournalObject(p, j) {
				return blocked
			}
			delete(pending, j.OperationID)
		}
		if seq > l.sequence {
			lag = append(lag, j)
			hashes = append(hashes, previous)
		}
	}
	if seq < l.sequence || seq == 0 && l.head != "" {
		return blocked
	}
	if len(lag) > 0 {
		hasSwitch := false
		for _, j := range lag {
			if j.Stage == "switched_v2" {
				hasSwitch = true
				break
			}
		}
		// A single unindexed append is a normal crash window. More than that
		// implies that SQLite has fallen behind the external operation history.
		if len(lag) > 1 && !hasSwitch && status != "needs_review" {
			status = "needs_review"
			if _, err = l.db.ExecContext(ctx, `UPDATE backup_stores SET status='needs_review' WHERE id=?`, l.primary.ID); err != nil {
				return err
			}
			if err = PauseRestoredPlans(ctx, l.db); err != nil {
				return err
			}
		}
		// The bytes can already be gone while a durable delete intent is
		// still pending. Replay the earlier index entry for that exact object,
		// then finish its deletion before allowing reads.
		retired := map[string]journalEntry{}
		settled := map[string]journalEntry{}
		for _, j := range lag {
			switch j.Stage {
			case "delete_intended", "deleted":
				retired[j.Object.ID] = j
			case "resolved", "acknowledged", "server_destroyed":
				settled[j.OperationID] = j
			}
		}
		for i, j := range lag {
			if j.Stage == "published" {
				if end, ok := retired[j.Object.ID]; ok {
					if end.Sequence <= j.Sequence || !sameJournalObject(j, end) {
						return blocked
					}
				} else {
					j.Object.Path = j.Path
					if _, e := l.verifyObject(ctx, *j.Object, "", ""); e != nil {
						return blocked
					}
				}
			}
			// Do not revive a transient claim that already ended later in this
			// verified chain. A different, unresolved restore on this workload
			// must keep its own exclusive claim throughout reconstruction.
			replay := true
			switch j.Stage {
			case "exporting", "dispatched", "restoring", "write_intent", "publish_intent", "consumed":
				if end, ok := settled[j.OperationID]; ok {
					if j.Sequence >= end.Sequence || j.WorkloadID != end.WorkloadID || j.ServerID != end.ServerID ||
						(j.Stage != "exporting" && j.Stage != "dispatched" && end.Stage != "server_destroyed") {
						return blocked
					}
					replay = false
				}
			}
			if err = l.applyEntry(ctx, j, hashes[i], replay); err != nil {
				return blocked
			}
		}
	}
	for _, j := range pending {
		j.Object.Path = j.Path
		root := l.roots[j.Object.DestinationID]
		if _, e := root.check(); e != nil || root.ID != j.Object.StoreID {
			return blocked
		}
		if j.Stage == "delete_intended" {
			if err = l.resumeDeletion(ctx, j, root); err != nil {
				return blocked
			}
			continue
		}
		if _, err = os.Lstat(filepath.Join(root.path, j.Path)); errors.Is(err, os.ErrNotExist) {
			j.Stage = "aborted"
		} else {
			if _, err = l.verifyObject(ctx, *j.Object, "", ""); err != nil {
				return blocked
			}
			j.Stage = "published"
		}
		if err = l.appendEntry(ctx, j); err != nil {
			return err
		}
	}
	// A process may exit just after the SQLite deletion claim, before its
	// durable intent. No filesystem mutation was authorized in this window.
	// Release only claims whose old bytes and manifest can still be proven.
	left, err := l.libraryIDs(ctx, "SELECT id FROM backup_objects WHERE status='deleting'")
	if err != nil {
		return err
	}
	for _, id := range left {
		o, err := l.Object(ctx, id)
		if err != nil {
			return err
		}
		if _, err = l.verifyObject(ctx, *o, "", ""); err != nil {
			return blocked
		}
		tx, e := l.db.BeginTx(ctx, nil)
		if e != nil {
			return e
		}
		if _, e = tx.ExecContext(ctx, "UPDATE backup_objects SET status='available' WHERE id=? AND status='deleting'", id); e == nil {
			_, e = tx.ExecContext(ctx, `UPDATE workload_backups SET status='available' WHERE status='deleting'
			AND id IN (SELECT backup_id FROM backup_object_members WHERE object_id=?)`, id)
		}
		if e != nil {
			tx.Rollback()
			return e
		}
		if e = tx.Commit(); e != nil {
			return e
		}
	}
	// A damaged journal can delay this until the first successful manual
	// reconciliation. Do not release readers admitted after startup.
	if l.staleReads {
		if _, err = l.db.ExecContext(ctx, `DELETE FROM backup_refs WHERE holder_kind IN ('read','verify','download','archive','copy')`); err != nil {
			return err
		}
		l.staleReads = false
	}
	if status == "needs_review" && !confirmed {
		return blocked
	}
	if confirmed {
		if _, err = l.db.ExecContext(ctx, `UPDATE backup_stores SET status='ready' WHERE id=?`, l.primary.ID); err != nil {
			return err
		}
		l.review.Store(false)
	}
	return nil
}

func sameJournalObject(a, b journalEntry) bool {
	return a.Path == b.Path && a.Object.ID == b.Object.ID && a.Object.StoreID == b.Object.StoreID &&
		a.Object.DestinationID == b.Object.DestinationID && a.Object.Digest == b.Object.Digest &&
		a.Object.Kind == b.Object.Kind && a.Object.SizeBytes == b.Object.SizeBytes &&
		slices.Equal(a.Object.BackupIDs, b.Object.BackupIDs)
}

func (l *Library) publish(ctx context.Context, root *libraryRoot, op string, o Object, r *Record) error {
	if err := l.ensureActiveV2(ctx); err != nil {
		return err
	}
	l.serial.Lock()
	defer l.serial.Unlock()
	if err := l.Ready(); err != nil {
		return err
	}
	if _, err := root.check(); err != nil {
		return err
	}
	dir, err := makePrivateDir(root.path, filepath.Dir(o.Path))
	if err != nil {
		return err
	}
	from, err := privatePath(root.path, ".staging/"+op)
	if err != nil {
		return err
	}
	j := journalEntry{OperationID: op, Stage: "publish_intended", Object: &o, Record: r, Path: o.Path}
	if err = l.appendEntry(ctx, j); err != nil {
		return err
	}
	if err = movePrivate(from, filepath.Join(dir, filepath.Base(o.Path))); err != nil {
		l.review.Store(true)
		return err
	}
	j.Stage = "published"
	return l.appendEntry(context.WithoutCancel(ctx), j)
}
