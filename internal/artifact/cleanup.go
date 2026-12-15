package artifact

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strconv"

	"github.com/google/uuid"
)

// The workload runtime verifies remote receipts without holding a SQLite transaction.
func (p *Projects) SetHistoryCheck(check func(context.Context, string) (int64, string)) {
	p.boundary = check
}

func (p *Projects) Cleanup(ctx context.Context, name string) (string, error) {
	return p.ConfirmCleanup(ctx, name, nil)
}

type CleanupPreview struct {
	ID      string       `json:"template_id"`
	Impact  BackupImpact `json:"backup_impact"`
	Confirm bool         `json:"requires_confirmation"`
	Scope   string       `json:"scope_digest"`
}

func (p *Projects) PreviewCleanup(ctx context.Context, name string) (CleanupPreview, error) {
	item, known, err := p.project(ctx, name)
	if err != nil {
		return CleanupPreview{}, err
	}
	if !known {
		return CleanupPreview{}, missingProject()
	}
	return cleanupPreview(ctx, p.db, item.ID)
}

func (p *Projects) ConfirmCleanup(ctx context.Context, name string, confirm func(CleanupPreview) error) (string, error) {
	release, err := p.acquire(name)
	if err != nil {
		return "", err
	}
	item, known, err := p.project(ctx, name)
	if err == nil && !known {
		err = missingProject()
	}
	var view CleanupPreview
	if err == nil {
		view, err = cleanupPreview(ctx, p.db, item.ID)
	}
	if err == nil {
		if confirm != nil {
			err = confirm(view)
		} else if view.Confirm {
			err = stale()
		}
	}
	if err != nil {
		release()
		return "", err
	}
	op := Scan{ID: uuid.NewString(), Kind: "cleanup", Template: item.Name, TemplateID: item.ID, Status: "pending", Items: []scanItem{}}
	if err = op.save(ctx, p.db); err != nil {
		release()
		return "", err
	}
	id := op.ID
	p.wg.Go(func() {
		defer release()
		p.runCleanup(p.ctx, &op, view.Scope)
	})
	return id, nil
}

type scopeReader interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
}

// Ignore observation timestamps. A deployment, server change or removal during
// the SSH round trip invalidates the proof. Task refs are checked at reservation.
func cleanupPreview(ctx context.Context, q scopeReader, name string) (CleanupPreview, error) {
	impact, err := templateBackupImpact(ctx, q, name)
	if err != nil {
		return CleanupPreview{}, err
	}
	var scope, versions string
	err = q.QueryRowContext(ctx, `SELECT (SELECT json_group_array(json_array(version,manifest_sha256) ORDER BY version) FROM template_versions WHERE template_id=?1),
 json_group_array(json_array(w.id,s.id,s.host,s.port,s.managed_root,s.host_key_fingerprint,
 w.remote_touched,w.deployed_version,w.synced_version,w.compose_engine_id,w.runtime_json,
 EXISTS(SELECT 1 FROM server_deletions d WHERE d.server_id=s.id AND d.status='running')) ORDER BY w.id)
 FROM workloads w JOIN servers s ON w.server_id=s.id WHERE w.template_id=?1`, name).Scan(&versions, &scope)
	return CleanupPreview{ID: name, Impact: impact, Confirm: impact.Records > 0 || impact.Restores > 0 || impact.Active > 0 || impact.Plans > 0, Scope: fingerprint([]any{name, scope, versions, impact})}, err
}

const unreferenced = ` AND NOT EXISTS(SELECT 1 FROM task_version_refs r WHERE r.template_id=template_versions.template_id AND r.version=template_versions.version)
 AND NOT EXISTS(SELECT 1 FROM backup_refs r WHERE r.template_id=template_versions.template_id AND r.version=template_versions.version)
 AND NOT EXISTS(SELECT 1 FROM backup_restores r WHERE r.template_id=template_versions.template_id AND r.target_version<=template_versions.version AND r.phase NOT IN ('consumed','abandoned'))
 AND NOT EXISTS(SELECT 1 FROM recovery_version_refs r WHERE r.template_id=template_versions.template_id AND r.version=template_versions.version)`

func (p *Projects) planCleanup(ctx context.Context, op *Scan, h history, scope string, before int64) error {
	tx, err := p.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	current, err := cleanupPreview(ctx, tx, op.TemplateID)
	if err != nil {
		return err
	}
	if current.Scope != scope {
		return conflict("scope_changed")
	}
	var ok bool
	if err = tx.QueryRowContext(ctx, `SELECT deployment_relations_verified AND NOT directory_missing AND latest_version=?
 AND NOT EXISTS(SELECT 1 FROM workloads w JOIN server_deletions d ON w.server_id=d.server_id WHERE w.template_id=? AND d.status='running')
 FROM project_templates WHERE template_id=?`, h.latest().Number, op.TemplateID, op.TemplateID).Scan(&ok); err != nil {
		return err
	}
	if !ok {
		return conflict("scope_changed")
	}
	plan := *op
	plan.Before = &before
	for _, v := range h.Versions {
		if v.Number >= before || v.State == "pruned" {
			continue
		}
		// planned excludes new pins, but cannot explain a single missing file.
		res, e := tx.ExecContext(ctx, `UPDATE template_versions SET state=CASE WHEN state='complete' THEN 'planned' ELSE state END
 WHERE template_id=? AND version=? AND manifest_sha256=? AND state IN ('complete','incomplete')`+unreferenced, op.TemplateID, v.Number, v.Digest)
		if e != nil {
			return e
		}
		if n, _ := res.RowsAffected(); n == 1 {
			plan.Items = append(plan.Items, scanItem{Version: v.Number, Result: "not_started"})
		}
	}
	plan.Total = new(len(plan.Items))
	if err = plan.save(ctx, tx); err != nil {
		return err
	}
	if err = tx.Commit(); err != nil {
		return err
	}
	*op = plan
	return nil
}

func (p *Projects) runCleanup(ctx context.Context, op *Scan, scope string) {
	finish := func(status, reason string) {
		op.Status = status
		op.Reason = reason
		_, _ = p.db.ExecContext(ctx, "UPDATE template_versions SET state='complete' WHERE template_id=? AND state='planned'", op.TemplateID)
		_ = op.save(ctx, p.db)
	}
	op.Status = "running"
	if err := op.save(ctx, p.db); err != nil {
		finish("failed", "storage_error")
		return
	}
	item, _, err := p.project(ctx, op.TemplateID)
	if err != nil || item.Missing || !item.Verified || p.boundary == nil {
		finish("deferred", "relations_unverified")
		return
	}
	before, reason := p.boundary(ctx, op.TemplateID)
	if reason != "" || before == 0 {
		if reason == "" {
			reason = "no_deployment"
		}
		finish("deferred", reason)
		return
	}
	h, err := p.history(ctx, op.TemplateID)
	if err != nil {
		if v := h.latest(); v != nil && v.State == "damaged" {
			op.Items = append(op.Items, scanItem{Version: v.Number, Result: "failed", Reason: reasonOf(err)})
		}
		finish("failed", reasonOf(err))
		return
	}
	if !slices.ContainsFunc(h.Versions, func(v VersionInfo) bool { return v.Number == before && v.State == "complete" }) {
		finish("deferred", "version_unverified")
		return
	}
	if err = p.planCleanup(ctx, op, h, scope, before); err != nil {
		if reasonOf(err) == "scope_changed" {
			finish("deferred", "scope_changed")
		} else {
			finish("failed", "storage_error")
		}
		return
	}
	versions := make(map[int64]VersionInfo, len(h.Versions))
	for _, v := range h.Versions {
		versions[v.Number] = v
	}
	for i := range op.Items {
		it := &op.Items[i]
		v := versions[it.Version]
		if err = p.prune(ctx, op, it, v, scope); err != nil {
			if it.Result == "running" || v.State == "incomplete" {
				it.Result = "incomplete"
			} else {
				it.Result = "failed"
			}
			it.Reason = reasonOf(err)
			finish("failed", it.Reason)
			return
		}
	}
	finish("completed", "")
}

func remainingEntries(original, actual []Entry) bool {
	expected := make(map[string]Entry, len(original))
	for _, e := range original {
		expected[e.Path] = e
	}
	for _, e := range actual {
		if expected[e.Path] != e {
			return false
		}
	}
	return true
}

func (p *Projects) prune(ctx context.Context, op *Scan, it *scanItem, v VersionInfo, scope string) error {
	name := op.TemplateID
	base := filepath.Join(p.dir(name), historyDir, strconv.FormatInt(v.Number, 10))
	project, _, err := p.project(ctx, name)
	if err != nil || project.Missing {
		return conflict("directory_unavailable")
	}
	if _, _, err = checkNode(filepath.Dir(base), true, p.mount); err != nil {
		return err
	}
	t, err := p.readTree(ctx, base, snapshot, "")
	if err != nil {
		return err
	}
	manifest := filepath.Join(base, manifestFile)
	raw, err := os.ReadFile(manifest)
	if err != nil || checksum(raw) != v.Digest || t.Pruned || !remainingEntries(v.manifest.Entries, t.Entries) || v.State == "complete" && !slices.Equal(t.Entries, v.manifest.Entries) {
		return conflict("snapshot_damaged")
	}
	// This transition and the original digest constitute the durable start record.
	tx, err := p.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	now, err := cleanupPreview(ctx, tx, name)
	if err != nil {
		return err
	}
	if now.Scope != scope {
		return conflict("scope_changed")
	}
	res, err := tx.ExecContext(ctx, `UPDATE template_versions SET state='incomplete' WHERE template_id=? AND version=? AND manifest_sha256=? AND state IN ('planned','incomplete')`+unreferenced, name, v.Number, v.Digest)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n != 1 {
		return conflict("scope_changed")
	}
	it.Result = "running"
	if err = op.save(ctx, tx); err == nil {
		err = tx.Commit()
	}
	if err != nil {
		it.Result = "not_started"
		return err
	}
	st, identity, err := checkNode(base, true, p.mount)
	if err != nil || identity != t.ID {
		return conflict("content_changed")
	}
	root, err := os.OpenRoot(base)
	if err != nil {
		return err
	}
	defer root.Close()
	actual, err := root.Stat(".")
	if err != nil || !os.SameFile(st, actual) {
		return conflict("content_changed")
	}
	for _, e := range slices.Backward(t.Entries) {
		if err = ctx.Err(); err != nil {
			return err
		}
		path := filepath.FromSlash(e.Path)
		st, _, e1 := checkNode(filepath.Join(base, path), e.Type == "directory", p.mount)
		actual, e2 := root.Lstat(path)
		if e1 != nil || e2 != nil || !os.SameFile(st, actual) {
			return conflict("content_changed")
		}
		if e.Type == "file" {
			f, e1 := root.Open(path)
			if e1 != nil {
				return e1
			}
			hash := sha256.New()
			_, e1 = io.Copy(hash, f)
			f.Close()
			if e1 != nil || hex.EncodeToString(hash.Sum(nil)) != e.SHA {
				return conflict("content_changed")
			}
		}
		if err = root.Remove(path); err != nil {
			return err
		}
	}
	empty, err := p.readTree(ctx, base, snapshot, "")
	if err != nil {
		return err
	}
	raw, err = os.ReadFile(manifest)
	if err != nil || checksum(raw) != v.Digest || empty.ID != t.ID || len(empty.Entries) > 0 || empty.Pruned {
		return conflict("content_changed")
	}
	if err = syncDirectory(base); err != nil {
		return err
	}
	if err = createMarker(filepath.Join(base, prunedFile)); err != nil {
		return err
	}
	verified, err := p.readTree(ctx, base, snapshot, "")
	if err != nil {
		return err
	}
	raw, err = os.ReadFile(manifest)
	if err != nil || checksum(raw) != v.Digest || verified.ID != t.ID || len(verified.Entries) != 0 || !verified.Pruned {
		return conflict("snapshot_damaged")
	}
	return p.recordCleaned(ctx, op, it)
}

func (p *Projects) recordCleaned(ctx context.Context, op *Scan, it *scanItem) error {
	tx, err := p.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err = tx.ExecContext(ctx, "UPDATE template_versions SET state='pruned' WHERE template_id=? AND version=?", op.TemplateID, it.Version); err != nil {
		return err
	}
	it.Result = "cleaned"
	op.Processed++
	if err = op.save(ctx, tx); err == nil {
		err = tx.Commit()
	}
	if err != nil {
		op.Processed--
		it.Result = "running"
	}
	return err
}

func (p *Projects) reconcileCleanup(ctx context.Context, op *Scan, i int) {
	if op.TemplateID == "" {
		op.TemplateID, _ = p.templateKey(ctx, op.Template)
	}
	h, _ := p.history(ctx, op.TemplateID)
	for _, v := range h.Versions {
		if v.Number != op.Items[i].Version {
			continue
		}
		switch v.State {
		case "pruned":
			op.Items[i].Result = "cleaned"
			op.Processed++
		case "incomplete":
			op.Items[i].Result = "incomplete"
		case "damaged":
			op.Items[i].Result = "failed"
			op.Items[i].Reason = "snapshot_damaged"
		}
	}
}
