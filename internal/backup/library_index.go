package backup

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"
)

func indexPublication(ctx context.Context, tx *sql.Tx, j journalEntry) error {
	o := j.Object
	if o == nil || !libraryUUID(o.ID) || !safeLibraryPath(j.Path) || !libraryUUID(o.StoreID) {
		return unavailableLibrary("reconciliation_required")
	}
	if r := j.Record; r != nil {
		raw, err := json.Marshal(r)
		if err != nil {
			return err
		}
		_, err = tx.ExecContext(ctx, `INSERT INTO workload_backups(id,attempt_id,source_kind,workload_id,server_id,template_id,version,deployed_revision,plan_id,batch_id,data_at,source_verified,saved_at,manifest_digest,archive_digest,size_bytes,entry_count,status,verified_at,metadata_json,compression,recovery_point,storage_mode,dual_sync_status,cleanup_state)
  VALUES(?,nullif(?,''),?,nullif(?,''),nullif(?,''),?,?,?,nullif(?,''),nullif(?,''),?,?,?,?,?,?,?,'available',?,?,coalesce(nullif(?,''),'gzip'),?,coalesce(nullif(?,''),'single'),?,coalesce(nullif(?,''),'clean')) ON CONFLICT(id) DO NOTHING`,
			r.ID, r.AttemptID, r.SourceKind, r.WorkloadID, r.ServerID, r.TemplateID, r.Version, r.DeployedRevision, r.PlanID, r.BatchID, libraryTimestamp(r.DataAt), r.SourceVerified, libraryTimestamp(&r.SavedAt), r.ManifestDigest, r.ArchiveDigest, r.SizeBytes, r.EntryCount, j.CreatedAt, string(raw), r.Compression, r.RecoveryPoint, r.StorageMode, r.DualSyncStatus, r.CleanupState)
		if err != nil {
			return err
		}
		var digest string
		if err = tx.QueryRowContext(ctx, "SELECT manifest_digest FROM workload_backups WHERE id=?", r.ID).Scan(&digest); err != nil || digest != r.ManifestDigest {
			return unavailableLibrary("reconciliation_required")
		}
		if r.AttemptID != "" {
			if _, err = tx.ExecContext(ctx, "UPDATE backup_attempts SET stage='indexed',bytes_done=coalesce(bytes_total,?),bytes_total=coalesce(bytes_total,?),updated_at=? WHERE id=? AND stage!='acknowledged'", r.SizeBytes, r.SizeBytes, j.CreatedAt, r.AttemptID); err != nil {
				return err
			}
		}
		if _, err = tx.ExecContext(ctx, "UPDATE backup_operations SET status='succeeded',stage='indexed',reason='',result_id=?,updated_at=? WHERE id=? AND kind='import'", r.ID, j.CreatedAt, j.OperationID); err != nil {
			return err
		}
	}
	tier := o.StorageTier
	if tier == "" {
		switch o.DestinationID {
		case "":
			tier = "primary"
		case IndependentDestinationID:
			tier = "independent"
		default:
			tier = "legacy"
		}
	}
	_, err := tx.ExecContext(ctx, `INSERT INTO backup_objects(id,kind,rule_id,store_id,parent_id,relative_path,digest,size_bytes,status,verified_at,created_at,storage_tier,recovery_point,compression)
 VALUES(?,?,nullif(?,''),?,nullif(?,''),?,?,?,'available',?,?,?,?,?) ON CONFLICT(id) DO NOTHING`, o.ID, o.Kind, o.RuleID, o.StoreID, o.ParentID, j.Path, o.Digest, o.SizeBytes, j.CreatedAt, j.CreatedAt, tier, o.RecoveryPoint, o.Compression)
	if err != nil {
		return err
	}
	var digest, rel string
	if err = tx.QueryRowContext(ctx, "SELECT digest,relative_path FROM backup_objects WHERE id=?", o.ID).Scan(&digest, &rel); err != nil || digest != o.Digest || rel != j.Path {
		return unavailableLibrary("reconciliation_required")
	}
	for _, id := range o.BackupIDs {
		position := id
		if o.Kind == "original" {
			position = "."
		}
		if _, err = tx.ExecContext(ctx, "INSERT OR IGNORE INTO backup_object_members(object_id,backup_id,position) VALUES(?,?,?)", o.ID, id, position); err != nil {
			return err
		}
		if err = libraryEvent(ctx, tx, j.OperationID, id, o.Kind, ""); err != nil {
			return err
		}
	}
	return nil
}

func libraryTimestamp(t *time.Time) any {
	if t == nil {
		return nil
	}
	return t.UTC().Format(time.RFC3339Nano)
}

func (l *Library) Object(ctx context.Context, id string) (*Object, error) {
	var o Object
	err := l.db.QueryRowContext(ctx, `SELECT o.id,o.kind,o.store_id,s.destination_id,coalesce(o.parent_id,''),coalesce(o.rule_id,''),o.relative_path,o.digest,o.size_bytes,o.status,o.storage_tier,o.recovery_point,o.compression FROM backup_objects o JOIN backup_stores s ON o.store_id=s.id WHERE o.id=?`, id).Scan(&o.ID, &o.Kind, &o.StoreID, &o.DestinationID, &o.ParentID, &o.RuleID, &o.Path, &o.Digest, &o.SizeBytes, &o.Status, &o.StorageTier, &o.RecoveryPoint, &o.Compression)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, missingLibrary()
	}
	if err != nil {
		return nil, err
	}
	if o.RecoveryPoint != "" {
		o.Layout = ArchiveLayoutRecoveryV4
	}
	o.BackupIDs, err = l.libraryIDs(ctx, "SELECT backup_id FROM backup_object_members WHERE object_id=? ORDER BY backup_id", id)
	return &o, err
}

func (l *Library) libraryIDs(ctx context.Context, query string, args ...any) ([]string, error) {
	rows, err := l.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var list []string
	for rows.Next() {
		var id string
		if err = rows.Scan(&id); err != nil {
			return nil, err
		}
		list = append(list, id)
	}
	return list, rows.Err()
}

func (l *Library) Record(ctx context.Context, id string) (*Record, error) {
	var r Record
	var raw, status, digest, verified, business string
	var compression, recoveryPoint, storageMode, dualSync, cleanupState string
	var revision int
	var protected bool
	err := l.db.QueryRowContext(ctx, `SELECT metadata_json,status,revision,protected,manifest_digest,coalesce(verified_at,''),compression,recovery_point,storage_mode,dual_sync_status,cleanup_state FROM workload_backups WHERE id=?`, id).Scan(&raw, &status, &revision, &protected, &digest, &verified, &compression, &recoveryPoint, &storageMode, &dualSync, &cleanupState)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, missingLibrary()
	}
	if err != nil {
		return nil, err
	}
	if err = json.Unmarshal([]byte(raw), &r); err != nil || r.ID != id || r.ManifestDigest != digest {
		return nil, unavailableLibrary("reconciliation_required")
	}
	r.Status, r.Revision, r.Protected = status, revision, protected
	r.Compression, r.RecoveryPoint, r.StorageMode, r.DualSyncStatus, r.CleanupState = compression, recoveryPoint, storageMode, dualSync, cleanupState
	r.Verification = "unverified"
	if verified != "" {
		stamp, _ := time.Parse(time.RFC3339Nano, verified)
		r.VerifiedAt = &stamp
	}
	err = l.db.QueryRowContext(ctx, `SELECT verification,verified_at FROM backup_restores WHERE backup_id=? AND verified_at IS NOT NULL ORDER BY verified_at DESC LIMIT 1`, id).Scan(&r.Verification, &business)
	if err == nil {
		stamp, _ := time.Parse(time.RFC3339Nano, business)
		r.BusinessVerifiedAt = &stamp
	} else if !errors.Is(err, sql.ErrNoRows) {
		return nil, err
	}
	ids, err := l.libraryIDs(ctx, `SELECT o.id FROM backup_objects o JOIN backup_object_members m ON m.object_id=o.id WHERE m.backup_id=? AND o.status!='deleted' ORDER BY CASE o.kind WHEN 'original' THEN 0 WHEN 'archive' THEN 1 ELSE 2 END,o.id`, id)
	if err != nil {
		return nil, err
	}
	for _, oid := range ids {
		o, err := l.Object(ctx, oid)
		if err != nil {
			return nil, err
		}
		l.enrichObject(o, id)
		r.Objects = append(r.Objects, *o)
	}
	return &r, nil
}

func (l *Library) Records(ctx context.Context, filters map[string]string, limit, offset int) ([]Record, int, error) {
	var clauses []string
	var args []any
	for key, v := range filters {
		switch key {
		case "workload_id", "server_id", "template_id", "plan_id", "batch_id", "status", "source_kind":
			args = append(args, v)
		case "from":
			from, err := time.Parse(time.RFC3339Nano, v)
			if err != nil {
				return nil, 0, invalidLibrary(key)
			}
			clauses = append(clauses, "julianday(saved_at)>=julianday(?)")
			args = append(args, libraryTimestamp(&from))
			continue
		case "protected":
			b, e := strconv.ParseBool(v)
			if e != nil {
				return nil, 0, invalidLibrary(key)
			}
			args = append(args, b)
		default:
			return nil, 0, invalidLibrary(key)
		}
		clauses = append(clauses, fmt.Sprintf("%s=?", key))
	}
	if filters["status"] == "" {
		clauses = append(clauses, "status!='deleted'")
	}
	predicate := " FROM workload_backups WHERE " + strings.Join(clauses, " AND ")
	var total int
	if err := l.db.QueryRowContext(ctx, "SELECT count(*)"+predicate, args...).Scan(&total); err != nil {
		return nil, 0, err
	}
	ids, err := l.libraryIDs(ctx, "SELECT id"+predicate+" ORDER BY saved_at DESC,id DESC LIMIT ? OFFSET ?", append(args, limit, offset)...)
	if err != nil {
		return nil, 0, err
	}
	var records []Record
	for _, id := range ids {
		r, e := l.Record(ctx, id)
		if e != nil {
			return nil, 0, e
		}
		records = append(records, *r)
	}
	return records, total, nil
}

type LibraryEvent struct {
	OperationID string `json:"operation_id"`
	Sequence    int    `json:"sequence"`
	Kind        string `json:"kind"`
	Reason      string `json:"reason,omitempty"`
	CreatedAt   string `json:"created_at"`
}

type libraryExecutor interface {
	ExecContext(context.Context, string, ...any) (sql.Result, error)
}

func libraryEvent(ctx context.Context, db libraryExecutor, op, id, kind, reason string) error {
	_, err := db.ExecContext(ctx, `INSERT INTO backup_events(operation_id,sequence,backup_id,kind,reason,created_at) SELECT ?,coalesce(max(sequence),0)+1,?,?,?,? FROM backup_events WHERE operation_id=?`, op, id, kind, reason, libraryNow(), op)
	return err
}

func (l *Library) Events(ctx context.Context, id string, limit, offset int) ([]LibraryEvent, int, error) {
	var total int
	if err := l.db.QueryRowContext(ctx, "SELECT count(*) FROM backup_events WHERE backup_id=?", id).Scan(&total); err != nil {
		return nil, 0, err
	}
	rows, err := l.db.QueryContext(ctx, "SELECT operation_id,sequence,kind,reason,created_at FROM backup_events WHERE backup_id=? ORDER BY created_at DESC,operation_id DESC,sequence DESC LIMIT ? OFFSET ?", id, limit, offset)
	if err != nil {
		return nil, 0, err
	}
	defer rows.Close()
	var list []LibraryEvent
	for rows.Next() {
		var e LibraryEvent
		if err = rows.Scan(&e.OperationID, &e.Sequence, &e.Kind, &e.Reason, &e.CreatedAt); err != nil {
			return nil, 0, err
		}
		list = append(list, e)
	}
	return list, total, rows.Err()
}
