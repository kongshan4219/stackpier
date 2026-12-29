package backup

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"
	"unicode"

	"github.com/google/uuid"

	"github.com/kongshan4219/stackpier/internal/apperr"
)

type ImportInput struct {
	TemplateID   string     `json:"template_id"`
	Version      int64      `json:"version"`
	Source       string     `json:"source,omitempty"`
	DataAt       *time.Time `json:"data_at"`
	Entries      []Entry    `json:"entries"`
	ConfirmToken string     `json:"confirm_token,omitempty"`
}

type ImportEntry struct {
	Entry
	Index          int    `json:"index"`
	Received       bool   `json:"received"`
	DeclaredSHA256 string `json:"declared_sha256,omitempty"`
}

type ImportSession struct {
	ID         string        `json:"import_id"`
	Status     string        `json:"status"`
	ExpiresAt  string        `json:"expires_at"`
	TemplateID string        `json:"template_id"`
	Version    int64         `json:"version"`
	Source     string        `json:"source,omitempty"`
	DataAt     *time.Time    `json:"data_at,omitempty"`
	Entries    []ImportEntry `json:"entries"`
}

func (in ImportInput) record() Record {
	return Record{SourceKind: "import", TemplateID: in.TemplateID, Version: in.Version, DataAt: in.DataAt}
}

func (l *Library) importScope(ctx context.Context, in ImportInput) (map[string]any, error) {
	if !libraryUUID(in.TemplateID) || in.Version < 1 {
		return nil, invalidLibrary("template_id")
	}
	if len(in.Source) > 512 || strings.IndexFunc(in.Source, unicode.IsControl) >= 0 {
		return nil, invalidLibrary("source")
	}
	for _, e := range in.Entries {
		if e.Mode != 0 {
			return nil, invalidLibrary("entries.mode")
		}
	}
	n, err := l.validatePayload(in.record(), in.Entries, true)
	if err != nil {
		return nil, err
	}
	in.ConfirmToken = ""
	raw, err := json.Marshal(in)
	if err != nil {
		return nil, invalidLibrary("entries")
	}
	scope := map[string]any{"template_id": in.TemplateID, "version": in.Version, "entry_count": len(in.Entries), "size_bytes": n, "store_id": l.StoreID(), "digest": libraryDigest(raw)}
	if err = l.CheckDestination("", n); err != nil {
		return scope, err
	}
	if l.templates == nil {
		return scope, incompatibleLibrary("snapshot_missing")
	}
	chain, err := l.templates.Chain(ctx, in.TemplateID, in.Version, in.Version)
	if err != nil || len(chain) == 0 {
		return scope, incompatibleLibrary("snapshot_missing")
	}
	_, _, snapDigest, _ := snapshotScriptsAndDigest(chain[len(chain)-1].Entries)
	scope["snapshot_digest"] = snapDigest
	return scope, nil
}

func previewIssues(err error) []map[string]any {
	if err == nil {
		return nil
	}
	return []map[string]any{{"reason": libraryReason(err)}}
}

func plainWarnings(disaster bool) []map[string]any {
	out := []map[string]any{{"reason": "plaintext_backup", "message": "业务数据可能含可直接读取的凭据，请限制所有副本的访问权限。"}}
	if disaster {
		out = append(out, map[string]any{"reason": "plaintext_configuration", "message": "完整灾备包包含部署配置、环境变量、密码及令牌。"})
	}
	return out
}

func (l *Library) PreviewImport(ctx context.Context, in ImportInput) (map[string]any, error) {
	scope, err := l.importScope(ctx, in)
	if err != nil {
		var app *apperr.AppError
		if errors.As(err, &app) && (app.Status == 400 || app.Status == 413) {
			return nil, err
		}
	}
	return Preview("import", scope, previewIssues(err), plainWarnings(false)), nil
}

func importExpiry() string { return time.Now().UTC().Add(24 * time.Hour).Format(time.RFC3339Nano) }
func (l *Library) CreateImport(ctx context.Context, in ImportInput) (ImportSession, error) {
	if err := l.ensureActiveV2(ctx); err != nil {
		return ImportSession{}, err
	}
	scope, err := l.importScope(ctx, in)
	if err != nil {
		return ImportSession{}, err
	}
	if err = Confirm("import", scope, in.ConfirmToken); err != nil {
		return ImportSession{}, err
	}
	if err = l.cfg.MarkBackupUsed(l.StoreID()); err != nil {
		return ImportSession{}, unavailableLibrary("store_unavailable")
	}
	id := uuid.NewString()
	dir, err := makePrivateDir(l.primary.path, ".staging/"+id)
	if err != nil {
		return ImportSession{}, err
	}
	accepted := false
	defer func() {
		if !accepted {
			removePrivate(l.primary.path, ".staging/"+id)
		}
	}()
	for _, entry := range in.Entries {
		if entry.Type == "directory" {
			if _, err = makePrivateDir(dir, "payload/"+entry.Path); err != nil {
				return ImportSession{}, err
			}
		}
	}
	entries := in.Entries
	in.ConfirmToken, in.Entries = "", nil
	metadata, err := json.Marshal(in)
	if err != nil {
		return ImportSession{}, err
	}
	tx, err := l.db.BeginTx(ctx, nil)
	if err != nil {
		return ImportSession{}, err
	}
	defer tx.Rollback()
	now := libraryNow()
	if _, err = tx.ExecContext(ctx, `INSERT INTO backup_operations(id,kind,status,stage,target_id,request_id,request_digest,bytes_total,created_at,updated_at,expires_at,metadata_json) VALUES(?,'import','uploading','uploading',?,?,?,?,?,?,?,?)`, id, in.TemplateID, RequestKey(ctx), scope["digest"], scope["size_bytes"], now, now, importExpiry(), string(metadata)); err != nil {
		return ImportSession{}, err
	}
	stmt, err := tx.PrepareContext(ctx, "INSERT INTO backup_import_entries(operation_id,entry_index,relative_path,entry_type,size_bytes,declared_sha256,received) VALUES(?,?,?,?,?,?,?)")
	if err != nil {
		return ImportSession{}, err
	}
	defer stmt.Close()
	for i, e := range entries {
		if _, err = stmt.ExecContext(ctx, id, i, e.Path, e.Type, e.Size, e.SHA256, e.Type == "directory"); err != nil {
			return ImportSession{}, err
		}
	}
	if err = RecordRequestTx(ctx, tx, "import", id); err != nil {
		return ImportSession{}, err
	}
	if err = tx.Commit(); err != nil {
		return ImportSession{}, err
	}
	accepted = true
	return l.Import(ctx, id)
}

func (l *Library) Import(ctx context.Context, id string) (ImportSession, error) {
	var s ImportSession
	var raw string
	err := l.db.QueryRowContext(ctx, "SELECT id,status,expires_at,metadata_json FROM backup_operations WHERE id=? AND kind='import'", id).Scan(&s.ID, &s.Status, &s.ExpiresAt, &raw)
	if errors.Is(err, sql.ErrNoRows) {
		return s, missingLibrary()
	}
	if err != nil {
		return s, err
	}
	var in ImportInput
	if err = json.Unmarshal([]byte(raw), &in); err != nil {
		return s, err
	}
	s.TemplateID, s.Version, s.Source, s.DataAt = in.TemplateID, in.Version, in.Source, in.DataAt
	rows, err := l.db.QueryContext(ctx, `SELECT entry_index,relative_path,entry_type,size_bytes,CASE WHEN received THEN sha256 ELSE declared_sha256 END,received,declared_sha256 FROM backup_import_entries WHERE operation_id=? ORDER BY entry_index`, id)
	if err != nil {
		return s, err
	}
	defer rows.Close()
	for rows.Next() {
		var e ImportEntry
		if err = rows.Scan(&e.Index, &e.Path, &e.Type, &e.Size, &e.SHA256, &e.Received, &e.DeclaredSHA256); err != nil {
			return s, err
		}
		s.Entries = append(s.Entries, e)
	}
	return s, rows.Err()
}

func (l *Library) lockImport(id string) error {
	if err := l.Ready(); err != nil {
		return err
	}
	if !libraryUUID(id) {
		return missingLibrary()
	}
	if _, ok := l.uploads.LoadOrStore(id, true); ok {
		return conflictLibrary("backup_in_use")
	}
	return nil
}

func (l *Library) Upload(ctx context.Context, id string, index int, body io.Reader) (ImportEntry, error) {
	var e ImportEntry
	if err := l.ensureActiveV2(ctx); err != nil {
		return e, err
	}
	if err := l.lockImport(id); err != nil {
		return e, err
	}
	defer l.uploads.Delete(id)
	var expiresAt, status string
	err := l.db.QueryRowContext(ctx, `SELECT e.entry_index,e.relative_path,e.entry_type,e.size_bytes,CASE WHEN e.received THEN e.sha256 ELSE e.declared_sha256 END,e.received,e.declared_sha256,o.status,o.expires_at FROM backup_import_entries e JOIN backup_operations o ON o.id=e.operation_id WHERE o.id=? AND e.entry_index=? AND o.kind='import' AND e.entry_type='file'`, id, index).Scan(&e.Index, &e.Path, &e.Type, &e.Size, &e.SHA256, &e.Received, &e.DeclaredSHA256, &status, &expiresAt)
	if errors.Is(err, sql.ErrNoRows) {
		return e, missingLibrary()
	}
	if err != nil {
		return e, err
	}
	if status != "uploading" || expiresAt <= libraryNow() {
		return e, conflictLibrary("preview_stale")
	}
	if e.Received {
		h := sha256.New()
		n, err := io.Copy(h, io.LimitReader(body, e.Size+1))
		if err != nil || n != e.Size || hex.EncodeToString(h.Sum(nil)) != e.SHA256 {
			return e, conflictLibrary("request_mismatch")
		}
		return e, nil
	}
	res, err := l.reserve(l.primary, e.Size, false)
	if err != nil {
		return e, err
	}
	defer res.release()
	dir, err := privatePath(l.primary.path, ".staging/"+id)
	if err != nil {
		return e, err
	}
	if !samePrivateMount(l.primary.path, dir) {
		return e, unavailableLibrary("mount_changed")
	}
	rel := "payload/" + e.Path
	if p, err := privatePath(dir, rel); err == nil {
		// A crash may have left an uncommitted upload. No indexed file is removed.
		prev, err := openPrivate(dir, rel)
		if err != nil {
			return e, err
		}
		if err = prev.Close(); err != nil {
			return e, err
		}
		if err = os.Remove(p); err != nil {
			return e, err
		}
	} else if !os.IsNotExist(err) {
		return e, err
	}
	e.SHA256, err = writeStream(ctx, dir, rel, e.Entry, func(w io.Writer) error {
		n, err := io.CopyN(w, body, e.Size)
		if err != nil || n != e.Size {
			return invalidLibrary("size")
		}
		if n, err = io.Copy(io.Discard, io.LimitReader(body, 1)); n != 0 {
			return apperr.New(413, apperr.CodePayloadTooLarge, "超过登记文件长度", nil)
		}
		return err
	}, res.take)
	if err != nil {
		return e, err
	}
	tx, err := l.db.BeginTx(ctx, nil)
	if err != nil {
		return e, err
	}
	defer tx.Rollback()
	if _, err = tx.ExecContext(ctx, "UPDATE backup_import_entries SET sha256=?,received=1 WHERE operation_id=? AND entry_index=?", e.SHA256, id, index); err != nil {
		return e, err
	}
	if _, err = tx.ExecContext(ctx, "UPDATE backup_operations SET bytes_done=bytes_done+?,updated_at=?,expires_at=? WHERE id=?", e.Size, libraryNow(), importExpiry(), id); err != nil {
		return e, err
	}
	e.Received = true
	return e, tx.Commit()
}

func (l *Library) CommitImport(ctx context.Context, id string) error {
	if err := l.ensureActiveV2(ctx); err != nil {
		return err
	}
	if err := l.lockImport(id); err != nil {
		return err
	}
	defer l.uploads.Delete(id)
	session, err := l.Import(ctx, id)
	if err != nil {
		return err
	}
	if session.Status != "uploading" || session.ExpiresAt <= libraryNow() {
		return conflictLibrary("preview_stale")
	}
	var raw string
	if err = l.db.QueryRowContext(ctx, "SELECT metadata_json FROM backup_operations WHERE id=?", id).Scan(&raw); err != nil {
		return err
	}
	var in ImportInput
	if err = json.Unmarshal([]byte(raw), &in); err != nil {
		return err
	}
	for _, e := range session.Entries {
		if !e.Received {
			return conflictLibrary("result_unknown")
		}
		in.Entries = append(in.Entries, e.Entry)
	}
	return l.startJob(ctx, id, "import", func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `UPDATE backup_operations SET status='queued',stage='queued',updated_at=? WHERE id=? AND status='uploading'`, libraryNow(), id)
		return err
	}, func(ctx context.Context) (string, error) {
		record, err := l.seal(ctx, id, in.record(), in.Entries)
		if err != nil {
			return "", err
		}
		return record.ID, nil
	})
}

func (l *Library) CancelImport(ctx context.Context, id string) error {
	if err := l.lockImport(id); err != nil {
		return err
	}
	defer l.uploads.Delete(id)
	result, err := l.db.ExecContext(ctx, `UPDATE backup_operations SET status='cancelled',stage='cancelled',updated_at=? WHERE kind='import' AND id=? AND status='uploading'`, libraryNow(), id)
	if err != nil {
		return err
	}
	if n, _ := result.RowsAffected(); n != 1 {
		return conflictLibrary("backup_in_use")
	}
	return removePrivate(l.primary.path, filepath.Join(".staging", id))
}

func (l *Library) expireImports(ctx context.Context) {
	if l.Ready() != nil {
		return
	}
	ids, err := l.libraryIDs(ctx, "SELECT id FROM backup_operations WHERE kind='import' AND status='uploading' AND expires_at<=?", libraryNow())
	if err == nil {
		for _, id := range ids {
			_ = l.CancelImport(ctx, id)
		}
	}
}
