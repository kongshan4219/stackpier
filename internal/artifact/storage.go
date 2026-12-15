package artifact

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"

	"github.com/google/uuid"
)

func isID(s string) bool {
	u, err := uuid.Parse(s)
	return err == nil && u.String() == s
}

func selector(ref string) string {
	if isID(ref) {
		return "template_id=?"
	}
	return "template_name=?"
}

// Existing clients and newly dropped directories may still supply a name.
// Normalize it before locking or looking up a version. Never resolve a stale
// UUID as a display name, even when the original template has been deleted.
func (p *Projects) templateKey(ctx context.Context, ref string) (string, error) {
	if isID(ref) {
		return ref, nil
	}
	var id string
	err := p.db.QueryRowContext(ctx, "SELECT template_id FROM project_templates WHERE template_name=?", ref).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		return ref, nil
	}
	if err != nil {
		return "", err
	}
	if !isID(id) {
		return "", conflict("history_conflict")
	}
	return id, nil
}

func (p *Projects) dir(ref string) string {
	if !isID(ref) {
		var id string
		err := p.db.QueryRow("SELECT template_id FROM project_templates WHERE template_name=? AND legacy_directory=0", ref).Scan(&id)
		if err == nil && isID(id) {
			ref = id
		} else if !errors.Is(err, sql.ErrNoRows) {
			// Never fall back to a relative path or a namesake on a DB error.
			return filepath.Join(p.root, "\x00")
		}
	}
	return filepath.Join(p.root, ref)
}

// Stage outside .history. A process killed mid-write must not introduce an
// unexpected entry into the immutable version listing.
func (p *Projects) writeBinding(dir string, b templateBinding) error {
	base := filepath.Join(dir, historyDir)
	if _, _, err := checkNode(base, true, p.mount); os.IsNotExist(err) {
		if err = os.Mkdir(base, 0700); err != nil {
			return err
		}
		if err = syncDirectory(dir); err != nil {
			return err
		}
	} else if err != nil {
		return err
	}
	tmp := filepath.Join(p.private, "binding-"+b.ID+".tmp")
	if err := atomicJSON(tmp, b); err != nil {
		return err
	}
	if err := os.Rename(tmp, filepath.Join(base, bindingFile)); err != nil {
		return err
	}
	return syncDirectory(base)
}

// The ID is durable before the exclusive move. On restart the original path
// contains the binding, or the UUID directory does. Never merge two trees.
func (p *Projects) ensureDirectory(ctx context.Context, ref string, h history) (string, string, error) {
	item, known, err := p.project(ctx, ref)
	if err != nil {
		return "", "", err
	}
	if item.Missing {
		return "", "", missingProject()
	}
	id := item.ID
	if !known {
		id = h.templateID
	}
	if id == "" {
		id = uuid.NewString()
	}
	if !isID(id) || h.templateID != "" && id != h.templateID {
		return "", "", conflict("history_conflict")
	}
	dir := p.dir(ref)
	target := filepath.Join(p.root, id)
	if dir == target {
		if h.Binding == nil || h.Binding.Layout != 1 || h.Binding.ID != id || h.Binding.Name != item.Name {
			return "", "", conflict("history_conflict")
		}
		return id, item.Name, nil
	}
	if isID(item.Name) {
		return "", "", conflict("invalid_name")
	}
	if _, e := os.Lstat(target); !os.IsNotExist(e) {
		return "", "", conflict("name_taken")
	}
	b := templateBinding{ID: id, Name: item.Name, LegacyName: item.Name, Layout: 1}
	if h.Binding != nil {
		b.LegacyName = h.Binding.LegacyName
	}
	if v := h.latest(); v != nil {
		b.Through = v.Number
	}
	if p.staging {
		return id, item.Name, nil
	}
	if _, _, err = checkNode(dir, true, p.mount); err != nil {
		return "", "", err
	}
	if err = p.writeBinding(dir, b); err != nil {
		return "", "", err
	}
	if err = durableMove(dir, target); err != nil {
		return "", "", err
	}
	return id, item.Name, nil
}

// The template store survives platform restores. Reconcile all names before
// indexing so a swap or reuse of a previous name cannot redirect a workload.
func (p *Projects) reconcileNames(ctx context.Context) error {
	entries, err := os.ReadDir(p.root)
	if err != nil {
		return err
	}
	var bindings []templateBinding
	for _, d := range entries {
		if !d.IsDir() || !isID(d.Name()) {
			continue
		}
		dir := filepath.Join(p.root, d.Name())
		if _, _, err = checkNode(dir, true, p.mount); err != nil {
			return err
		}
		base := filepath.Join(dir, historyDir)
		if _, _, err = checkNode(base, true, p.mount); err != nil {
			if os.IsNotExist(err) {
				continue
			}
			return err
		}
		b, e := p.readBinding(base)
		if e != nil {
			return e
		}
		if b == nil || b.Layout != 1 {
			continue
		}
		if b.ID != d.Name() || isID(b.Name) {
			return conflict("history_conflict")
		}
		// A move interrupted before the index commit leaves only the UUID
		// tree. If the old tree also exists, neither may take precedence.
		var legacy string
		e = p.db.QueryRowContext(ctx, "SELECT template_name FROM project_templates WHERE template_id=? AND legacy_directory=1", b.ID).Scan(&legacy)
		if e == nil {
			if b.Name != legacy {
				return conflict("history_conflict")
			}
			if _, statErr := os.Lstat(filepath.Join(p.root, legacy)); !os.IsNotExist(statErr) {
				return fmt.Errorf("模板 %q 的原目录和 UUID 目录同时存在，请核对后重试", legacy)
			}
		} else if !errors.Is(e, sql.ErrNoRows) {
			return e
		}
		bindings = append(bindings, *b)
	}
	if len(bindings) == 0 {
		return nil
	}
	tx, err := p.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	for _, b := range bindings {
		if _, err = tx.ExecContext(ctx, "UPDATE project_templates SET template_name=char(1)||template_id WHERE template_id=? AND template_name<>?", b.ID, b.Name); err != nil {
			return err
		}
	}
	for _, b := range bindings {
		_, err = tx.ExecContext(ctx, `INSERT INTO project_templates(template_id,template_name,deployment_relations_verified)
    VALUES(?,?,0) ON CONFLICT(template_id) DO UPDATE SET template_name=excluded.template_name,legacy_directory=0`, b.ID, b.Name)
		if err != nil {
			return fmt.Errorf("核对模板 %s 的名称失败: %w", b.ID, err)
		}
	}
	return tx.Commit()
}
