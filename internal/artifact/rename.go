package artifact

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"

	"github.com/google/uuid"
)

const bindingFile = "template.json"

// Only a managed rename may explain a historical name. Keep the original
// manifests (including pruned ones) byte-for-byte intact.
type templateBinding struct {
	ID         string `json:"template_id"`
	Name       string `json:"template_name"`
	LegacyName string `json:"legacy_name"`
	Layout     int    `json:"layout,omitempty"`
	Through    int64  `json:"through_version"`
}

func (p *Projects) readBinding(base string) (*templateBinding, error) {
	path := filepath.Join(base, bindingFile)
	if _, _, err := checkNode(path, false, p.mount); err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, err
	}
	raw, err := os.ReadFile(path)
	var b templateBinding
	if err != nil || json.Unmarshal(raw, &b) != nil || !isID(b.ID) || (b.Layout != 0 && b.Layout != 1) || validateName(b.Name) != nil || validateName(b.LegacyName) != nil || b.Through < 0 {
		return nil, conflict("history_conflict")
	}
	return &b, nil
}

// A rename never changes the path or a remote identity. The display name
// snapshot in a completed task or version remains the one recorded then.
func (p *Projects) Rename(ctx context.Context, ref, next, id string) (Project, error) {
	var none Project
	if err := validateName(next); err != nil {
		return none, err
	}
	if isID(next) {
		return none, invalid("invalid_name", next)
	}
	unlock, err := p.acquire(ref)
	if err != nil {
		return none, err
	}
	defer unlock()
	item, known, err := p.project(ctx, ref)
	if err != nil {
		return none, err
	}
	if item.Missing {
		return none, missingProject()
	}
	if gateName(item.Name) == gateName(next) {
		return none, invalid("invalid_name", next)
	}
	if isID(ref) && id == "" {
		id = ref
	}
	if id != item.ID {
		return none, conflict("template_changed")
	}
	if item.Locked {
		return none, conflict("locked")
	}
	if item.Problem != "" {
		return none, conflict(item.Problem)
	}
	if _, taken, e := p.project(ctx, next); e != nil || taken {
		return none, conflict("name_taken")
	}
	other, err := p.acquire(next)
	if err != nil {
		return none, err
	}
	defer other()
	p.directoryMu.Lock()
	defer p.directoryMu.Unlock()
	if _, e := os.Lstat(filepath.Join(p.root, next)); !os.IsNotExist(e) {
		return none, conflict("name_taken")
	}
	state, err := p.inspect(ctx, ref)
	if err != nil {
		return none, err
	}
	if state.Work.Locked {
		return none, conflict("locked")
	}
	if !known {
		if state.History.latest() != nil {
			return none, conflict("relations_unverified")
		}
		if err = p.index(ctx, ref, state.History, nil); err != nil {
			return none, err
		}
		item, _, err = p.project(ctx, ref)
		if err != nil {
			return none, err
		}
		state, err = p.inspect(ctx, item.ID)
		if err != nil {
			return none, err
		}
	}
	h := state.History
	if h.Binding == nil || h.Binding.ID != item.ID || h.Binding.Layout != 1 {
		return none, conflict("history_conflict")
	}
	updated := *h.Binding
	updated.Name = next
	if last := h.latest(); last != nil {
		updated.Through = last.Number
	}
	dir := p.dir(item.ID)
	if _, e := os.Lstat(filepath.Join(dir, lockFile)); !os.IsNotExist(e) {
		return none, conflict("locked")
	}
	tx, err := p.db.BeginTx(ctx, nil)
	if err != nil {
		return none, err
	}
	defer tx.Rollback()
	res, err := tx.ExecContext(ctx, "UPDATE project_templates SET template_name=? WHERE template_id=? AND template_name=?", next, item.ID, item.Name)
	if err != nil {
		return none, err
	}
	if n, e := res.RowsAffected(); e != nil || n != 1 {
		return none, conflict("template_changed")
	}
	if err = p.writeBinding(dir, updated); err != nil {
		p.block(item.ID)
		return none, err
	}
	if err = tx.Commit(); err != nil {
		p.block(item.ID)
		return none, conflict("recovery_required")
	}
	item.Name = next
	return item, nil
}

// Complete pre-v0.6 rename journals before importing legacy directories.
type renameRecord struct {
	Old, Directory string
	Previous       *templateBinding
	Next           templateBinding
	Checksum       string
}

func (r renameRecord) path(p *Projects) string {
	return filepath.Join(p.private, "rename-"+r.Next.ID+".json")
}
func (r renameRecord) digest() string { r.Checksum = ""; return fingerprint(r) }

// The UUID in SQLite is the commit decision. Never replace a directory that
// appeared while the process was stopped or guess ownership from a path.
func (p *Projects) finishRename(r renameRecord) error {
	var name string
	if err := p.db.QueryRow("SELECT template_name FROM project_templates WHERE template_id=?", r.Next.ID).Scan(&name); err != nil {
		return err
	}
	if name != r.Old && name != r.Next.Name {
		return stale()
	}
	dir := filepath.Join(p.root, name)
	_, id, err := checkNode(dir, true, p.mount)
	switch name {
	case r.Old:
		if os.IsNotExist(err) {
			if _, found, e := checkNode(filepath.Join(p.root, r.Next.Name), true, p.mount); e != nil || found != r.Directory {
				return stale()
			}
			if err = durableMove(filepath.Join(p.root, r.Next.Name), dir); err != nil {
				return err
			}
		} else if err != nil || id != r.Directory {
			return stale()
		}
	case r.Next.Name:
		if err != nil || id != r.Directory {
			return stale()
		}
		base := filepath.Join(dir, historyDir)
		if _, _, err = checkNode(base, true, p.mount); os.IsNotExist(err) && r.Next.Through == 0 && r.Previous == nil {
			if err = os.Mkdir(base, 0700); err != nil {
				return err
			}
			if err = syncDirectory(dir); err != nil {
				return err
			}
		} else if err != nil {
			return err
		}
		current, err := p.readBinding(base)
		if err != nil {
			return err
		}
		if current == nil || *current != r.Next {
			if fingerprint(current) != fingerprint(r.Previous) {
				return stale()
			}
			// Stage outside .history so a crash cannot leave a temporary version.
			tmp := r.path(p) + ".binding"
			if err = atomicJSON(tmp, r.Next); err != nil {
				return err
			}
			if err = os.Rename(tmp, filepath.Join(base, bindingFile)); err != nil {
				return err
			}
		}
		if err = syncDirectory(base); err != nil {
			return err
		}
	}
	if err = os.Remove(r.path(p)); err != nil {
		return err
	}
	return syncDirectory(p.private)
}

func (p *Projects) restoreRenames() error {
	entries, err := os.ReadDir(p.private)
	if err != nil {
		return err
	}
	for _, entry := range entries {
		if !strings.HasPrefix(entry.Name(), "rename-") || !strings.HasSuffix(entry.Name(), ".json") {
			continue
		}
		path := filepath.Join(p.private, entry.Name())
		if _, _, err = checkNode(path, false, p.mount); err != nil {
			return err
		}
		raw, err := os.ReadFile(path)
		var r renameRecord
		if err != nil || json.Unmarshal(raw, &r) != nil || r.Checksum != r.digest() || uuid.Validate(r.Next.ID) != nil || r.path(p) != path ||
			validateName(r.Old) != nil || validateName(r.Next.Name) != nil || gateName(r.Old) == gateName(r.Next.Name) || validateName(r.Next.LegacyName) != nil || r.Directory == "" {
			return errors.New("invalid template rename recovery record")
		}
		if p.finishRename(r) != nil {
			p.block(r.Old)
			p.block(r.Next.Name)
		}
	}
	return nil
}
