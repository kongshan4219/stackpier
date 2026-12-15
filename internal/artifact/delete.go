package artifact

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

	"github.com/google/uuid"
	"github.com/kongshan4219/stackpier/internal/clock"
)

// The journal travels with storage. Only the transaction deleting the index
// can issue the matching receipt, even for a never-indexed directory.
type deleteRecord struct {
	ID       string            `json:"id"`
	Name     string            `json:"name"`
	Nodes    map[string]string `json:"nodes"`
	Checksum string            `json:"checksum,omitempty"`
}

func (r deleteRecord) path(p *Projects) string { return filepath.Join(p.private, "delete-"+r.ID) }
func (r deleteRecord) key() string             { return "template-delete:" + r.ID }
func (r deleteRecord) digest() string {
	r.Checksum = ""
	return fingerprint(r)
}

// Only paths discovered by walking the actual tree are used for removal.
// Missing entries are allowed on replay, replacements and additions are not.
func (p *Projects) deletionNodes(ctx context.Context, base string, visit func(string, string) error) error {
	return filepath.WalkDir(base, func(path string, entry os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if err = ctx.Err(); err != nil {
			return err
		}
		rel, err := filepath.Rel(base, path)
		if err != nil {
			return err
		}
		st, id, err := checkNode(path, path == base || entry.IsDir(), p.mount)
		if err != nil {
			return err
		}
		if !st.IsDir() {
			id = fmt.Sprintf("%s:%d:%d", id, st.Size(), st.ModTime().UnixNano())
		}
		return visit(rel, id)
	})
}

func (p *Projects) prepareDelete(ctx context.Context, result DeletePreview) (deleteRecord, error) {
	r := deleteRecord{ID: uuid.NewString(), Name: result.Name, Nodes: map[string]string{}}
	err := p.deletionNodes(ctx, result.Path, func(rel, id string) error {
		r.Nodes[rel] = id
		return nil
	})
	if err != nil {
		return r, err
	}
	r.Checksum = r.digest()
	return r, atomicJSON(r.path(p)+".json", r)
}

func (p *Projects) deleteProject(ctx context.Context, result DeletePreview) (err error) {
	var r deleteRecord
	if !result.Missing {
		r, err = p.prepareDelete(ctx, result)
		if err != nil {
			return err
		}
		defer func() {
			if e := p.finishDelete(r); e != nil {
				p.block(result.Name)
				err = errors.Join(err, e)
			}
		}()
		if err = durableMove(result.Path, r.path(p)); err != nil {
			return stale()
		}
		state, e := p.inspectAt(ctx, result.Name, r.path(p))
		if e != nil || state.Work.Locked || state.Work.ID != r.Nodes["."] || result.content != fingerprint(state) {
			return stale()
		}
	}
	tx, err := p.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, e := os.Lstat(result.Path); !os.IsNotExist(e) {
		return stale()
	}
	var active, indexed bool
	err = tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM tasks WHERE template_id=? AND status IN ('pending','running')),
 EXISTS(SELECT 1 FROM project_templates WHERE template_id=?)`, result.ID, result.ID).Scan(&active, &indexed)
	if err != nil {
		return err
	}
	if active || indexed != result.indexed {
		return stale()
	}
	impact, err := templateBackupImpact(ctx, tx, result.ID)
	if err != nil {
		return err
	}
	if result.BackupImpact != impact {
		return stale()
	}
	if indexed {
		res, e := tx.ExecContext(ctx, "DELETE FROM project_templates WHERE template_id=? AND deployment_relations_verified=1", result.ID)
		if e != nil {
			return conflict("template_in_use")
		}
		if count, e := res.RowsAffected(); e != nil || count != 1 {
			return stale()
		}
	}
	if !result.Missing {
		_, err = tx.ExecContext(ctx, "INSERT INTO system_settings(key,value,updated_at) VALUES(?,?,?)", r.key(), r.Checksum, clock.FormatRFC3339(clock.Now()))
		if err != nil {
			return err
		}
	}
	return tx.Commit()
}

func (p *Projects) finishDelete(r deleteRecord) error {
	trash := r.path(p)
	var receipt string
	err := p.db.QueryRow("SELECT value FROM system_settings WHERE key=?", r.key()).Scan(&receipt)
	_, id, statErr := checkNode(trash, true, p.mount)
	if (statErr != nil && !os.IsNotExist(statErr)) || (statErr == nil && id != r.Nodes["."]) {
		return conflict("recovery_required")
	}
	switch {
	case errors.Is(err, sql.ErrNoRows):
		if statErr == nil {
			if err = durableMove(trash, p.dir(r.Name)); err != nil {
				return err
			}
		} else if _, id, err = checkNode(p.dir(r.Name), true, p.mount); err != nil || id != r.Nodes["."] {
			return conflict("recovery_required")
		}
	case err != nil || receipt != r.Checksum:
		return conflict("recovery_required")
	case statErr == nil:
		if err = p.purgeDeletionContents(trash, r); err != nil {
			return err
		}
		if _, id, err = checkNode(trash, true, p.mount); err != nil || id != r.Nodes["."] {
			return conflict("recovery_required")
		}
		if err = os.Remove(trash); err != nil {
			return err
		}
	}
	if err = syncDirectory(p.private); err != nil {
		return err
	}
	if err = os.Remove(trash + ".json"); err != nil {
		return err
	}
	if err = syncDirectory(p.private); err != nil {
		return err
	}
	_, err = p.db.Exec("DELETE FROM system_settings WHERE key=?", r.key())
	return err
}

func (p *Projects) purgeDeletionContents(trash string, r deleteRecord) error {
	root, err := os.OpenRoot(trash)
	if err != nil {
		return err
	}
	defer root.Close()
	var paths []string
	err = p.deletionNodes(context.Background(), trash, func(rel, id string) error {
		if r.Nodes[rel] != id {
			return conflict("recovery_required")
		}
		if rel != "." {
			paths = append(paths, rel)
		}
		return nil
	})
	if err != nil {
		return err
	}
	for _, rel := range slices.Backward(paths) {
		if err = root.Remove(rel); err != nil {
			return err
		}
	}
	return nil
}

func (p *Projects) restoreDeletes() error {
	entries, err := os.ReadDir(p.private)
	if err != nil {
		return err
	}
	for _, entry := range entries {
		key := entry.Name()
		if !strings.HasPrefix(key, "delete-") || !strings.HasSuffix(key, ".json") {
			continue
		}
		path := filepath.Join(p.private, key)
		if _, _, err = checkNode(path, false, p.mount); err != nil {
			return err
		}
		raw, err := os.ReadFile(path)
		var r deleteRecord
		if err != nil || json.Unmarshal(raw, &r) != nil || validateName(r.Name) != nil {
			return conflict("recovery_required")
		}
		id, err := uuid.Parse(r.ID)
		if err != nil || id.String() != r.ID || key != "delete-"+r.ID+".json" || r.Nodes["."] == "" || r.digest() != r.Checksum || p.finishDelete(r) != nil {
			p.block(r.Name)
		}
	}
	return nil
}
