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
	if err != nil || json.Unmarshal(raw, &b) != nil || uuid.Validate(b.ID) != nil || validateName(b.Name) != nil || validateName(b.LegacyName) != nil || b.Through < 0 {
		return nil, conflict("history_conflict")
	}
	return &b, nil
}

func (p *Projects) SetRenameCheck(check func(context.Context, string, string) (func(), error)) {
	p.prepareRename = check
}

// Called inside task admission's write transaction. Tasks admitted before
// the reservation are detected by the subsequent active-task check.
func (p *Projects) Renaming(name string) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.renaming[gateName(name)]
}

func checkRename(ctx context.Context, q scopeReader, old, next string) error {
	var busy, taken bool
	err := q.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM tasks WHERE template_name=? AND status IN ('pending','running'))
 OR EXISTS(SELECT 1 FROM task_version_refs WHERE template_name=?)
 OR EXISTS(SELECT 1 FROM workloads w JOIN server_deletions d ON w.server_id=d.server_id WHERE w.template_name=? AND d.status='running'),
 EXISTS(SELECT 1 FROM project_templates WHERE template_name=?)`, old, old, old, next).Scan(&busy, &taken)
	if err != nil {
		return err
	}
	if busy {
		return conflict("template_busy")
	}
	if taken {
		return conflict("name_taken")
	}
	return nil
}

func (p *Projects) Rename(ctx context.Context, old, next, id string) (Project, error) {
	var none Project
	if err := validateName(next); err != nil {
		return none, err
	}
	if gateName(old) == gateName(next) {
		return none, invalid("invalid_name", next)
	}
	for _, name := range []string{old, next} {
		unlock, err := p.acquire(name)
		if err != nil {
			return none, err
		}
		defer unlock()
	}
	p.mu.Lock()
	p.renaming[gateName(old)] = true
	p.mu.Unlock()
	defer func() { p.mu.Lock(); delete(p.renaming, gateName(old)); p.mu.Unlock() }()
	item, known, err := p.project(ctx, old)
	if err != nil {
		return none, err
	}
	if item.Missing {
		return none, missingProject()
	}
	if item.ID != id {
		return none, conflict("template_changed")
	}
	if item.Locked {
		return none, conflict("locked")
	}
	if !item.Verified {
		return none, conflict("relations_unverified")
	}
	if _, err = os.Lstat(p.dir(next)); !os.IsNotExist(err) {
		return none, conflict("name_taken")
	}
	if err = checkRename(ctx, p.db, old, next); err != nil {
		return none, err
	}
	state, err := p.inspect(ctx, old)
	if err != nil {
		return none, err
	}
	if state.Work.Locked {
		return none, conflict("locked")
	}
	latest := state.History.latest()
	if !known {
		if latest != nil {
			return none, conflict("relations_unverified")
		}
		if err = p.index(ctx, old, state.History, nil); err != nil {
			return none, err
		}
		item, _, err = p.project(ctx, old)
		if err != nil {
			return none, err
		}
	}
	if (item.Latest == nil) != (latest == nil) || latest != nil && latest.Number != *item.Latest {
		return none, conflict("history_conflict")
	}
	if p.prepareRename != nil {
		release, err := p.prepareRename(ctx, old, item.ID)
		if err != nil {
			return none, err
		}
		defer release()
	} else {
		var needsCheck bool
		err = p.db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM workloads WHERE template_name=? AND
 (remote_touched<>0 OR deployed_version IS NOT NULL OR synced_version IS NOT NULL OR json_extract(runtime_json,'$.Intent')<>''))`, old).Scan(&needsCheck)
		if err != nil {
			return none, err
		}
		if needsCheck {
			return none, conflict("instance_unverified")
		}
	}
	rec := renameRecord{Old: old, Directory: state.Work.ID, Previous: state.History.Binding, Next: templateBinding{ID: item.ID, Name: next, LegacyName: old}}
	if rec.Previous != nil {
		rec.Next.LegacyName = rec.Previous.LegacyName
	}
	if latest != nil {
		rec.Next.Through = latest.Number
	}
	if err = p.moveTemplate(ctx, rec, fingerprint(state)); err != nil {
		return none, err
	}
	item, _, err = p.project(ctx, next)
	return item, err
}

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

func (p *Projects) moveTemplate(ctx context.Context, r renameRecord, expected string) (err error) {
	p.directoryMu.Lock()
	defer p.directoryMu.Unlock()
	old, next := r.Old, r.Next.Name
	r.Checksum = r.digest()
	if err = atomicJSON(r.path(p), r); err != nil {
		return err
	}
	defer func() {
		if e := p.finishRename(r); e != nil {
			p.block(old)
			p.block(next)
			err = conflict("recovery_required")
		}
	}()
	if _, id, e := checkNode(p.dir(old), true, p.mount); e != nil || id != r.Directory {
		return stale()
	}
	if _, e := os.Lstat(filepath.Join(p.dir(old), lockFile)); !os.IsNotExist(e) {
		return conflict("locked")
	}
	if err = durableMove(p.dir(old), p.dir(next)); err != nil {
		if errors.Is(err, os.ErrExist) {
			return conflict("name_taken")
		}
		return err
	}
	state, err := p.inspectAt(ctx, old, p.dir(next))
	if err != nil || state.Work.Locked || fingerprint(state) != expected {
		return stale()
	}
	tx, err := p.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err = checkRename(ctx, tx, old, next); err != nil {
		return err
	}
	if _, err = tx.ExecContext(ctx, "PRAGMA defer_foreign_keys=ON"); err != nil {
		return err
	}
	result, err := tx.ExecContext(ctx, `UPDATE project_templates SET template_name=?
 WHERE template_name=? AND template_id=? AND deployment_relations_verified=1
 AND NOT EXISTS(SELECT 1 FROM workloads WHERE template_name=? AND (remote_touched<>0 OR json_extract(runtime_json,'$.Intent')<>'') AND template_identity<>'uuid')`, next, old, r.Next.ID, old)
	if err != nil {
		return err
	}
	if n, e := result.RowsAffected(); e != nil || n != 1 {
		return conflict("template_changed")
	}
	for _, stmt := range []string{
		"UPDATE template_versions SET template_name=? WHERE template_name=?",
		"UPDATE workloads SET template_name=? WHERE template_name=?",
		"UPDATE recovery_version_refs SET template_name=? WHERE template_name=?",
	} {
		if _, err = tx.ExecContext(ctx, stmt, next, old); err != nil {
			return err
		}
	}
	return tx.Commit()
}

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
	dir := p.dir(name)
	_, id, err := checkNode(dir, true, p.mount)
	switch name {
	case r.Old:
		if os.IsNotExist(err) {
			if _, found, e := checkNode(p.dir(r.Next.Name), true, p.mount); e != nil || found != r.Directory {
				return stale()
			}
			if err = durableMove(p.dir(r.Next.Name), dir); err != nil {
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
