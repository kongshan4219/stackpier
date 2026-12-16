package material

import (
	"database/sql"
	"errors"
	"os"

	"github.com/google/uuid"
)

// A workspace has a fresh name independent of the caller's resource ID.
// Only this private reservation may be empty before its inode is recorded.
type keyOperation struct {
	kind, id, workspace, identity, digest string
}

func (o keyOperation) work() string { return ".work-" + o.workspace }

func (s *Store) reserveKey(parent *directory, kind, id, sum string) (keyOperation, *directory, error) {
	o := keyOperation{kind, id, uuid.NewString(), parent.id + ":", sum}
	if d, err := parent.sub(id, false); !os.IsNotExist(err) {
		if d != nil {
			d.Close()
		}
		return o, nil, ErrConflict
	}
	if _, err := s.db.Exec(`INSERT INTO certificate_key_operations(kind,id,workspace,identity,digest) VALUES(?,?,?,?,?)`,
		kind, id, o.workspace, o.identity, sum); err != nil {
		return o, nil, err
	}
	if err := parent.mkdir(o.work()); err != nil {
		_, _ = s.db.Exec("DELETE FROM certificate_key_operations WHERE workspace=?", o.workspace)
		return o, nil, err
	}
	if err := parent.sync(); err != nil {
		return o, nil, err
	}
	d, err := parent.sub(o.work(), false)
	if err != nil {
		return o, nil, err
	}
	o.identity += d.id
	err = affected(s.db.Exec("UPDATE certificate_key_operations SET identity=? WHERE workspace=?", o.identity, o.workspace))
	if err == nil && kind != "probe" {
		err = s.boundary("key_reserved")
	}
	if err != nil {
		d.Close()
		return o, nil, err
	}
	return o, d, nil
}

// A completed order owns its private key until publication is committed.
// Keep an order whose run is missing rather than guessing at its outcome.
const keyReferenced = `(k.kind='account' AND EXISTS(SELECT 1 FROM certificate_accounts a WHERE a.id=k.id))
 OR (k.kind='order' AND EXISTS(SELECT 1 FROM certificate_orders o LEFT JOIN certificate_runs r ON r.id=o.run_id
 WHERE o.id=k.id AND o.status<>'failed' AND (o.status<>'completed' OR r.after_version_id IS NULL)))`

func (s *Store) reapKeys(k []byte) error {
	rows, err := s.db.Query("SELECT kind,id,workspace,identity,digest FROM certificate_key_operations k WHERE NOT (" + keyReferenced + ")")
	if err != nil {
		return err
	}
	defer rows.Close()
	var stale []keyOperation
	for rows.Next() {
		var op keyOperation
		if err = rows.Scan(&op.kind, &op.id, &op.workspace, &op.identity, &op.digest); err != nil {
			return err
		}
		stale = append(stale, op)
	}
	if err = rows.Err(); err != nil {
		return err
	}
	for _, op := range stale {
		// A foreign or replaced path is retained, including its intent. It
		// blocks snapshots but must not disable unrelated certificates.
		_ = s.clearKey(op, k)
	}
	return nil
}

func (s *Store) DeleteKey(kind, id string) error {
	return s.deleteKey(kind, id, "")
}

func (s *Store) deleteKey(kind, id, eraseID string) error {
	area, err := keyArea(kind, id)
	if err != nil {
		return err
	}
	k, err := s.key()
	if err != nil {
		return err
	}
	s.keyMu.Lock()
	defer s.keyMu.Unlock()
	op := keyOperation{kind: kind, id: id}
	var used bool
	err = s.db.QueryRow("SELECT workspace,identity,digest,"+keyReferenced+" FROM certificate_key_operations k WHERE kind=? AND id=?", kind, id).
		Scan(&op.workspace, &op.identity, &op.digest, &used)
	if errors.Is(err, sql.ErrNoRows) {
		d, e := s.dir(false, area, id)
		if os.IsNotExist(e) {
			return nil
		}
		if d != nil {
			d.Close()
		}
		return ErrConflict
	}
	if err != nil {
		return err
	}
	if used {
		// Explicit erasure covers an issued but never published order, for
		// example after the returned certificate failed local validation.
		if kind != "order" || eraseID == "" {
			return ErrProtected
		}
		var allowed bool
		if err = s.db.QueryRow(`SELECT EXISTS(SELECT 1 FROM certificate_orders o
 JOIN certificate_runs r ON r.id=o.run_id
 JOIN certificate_file_operations f ON f.certificate_id=r.certificate_id
 WHERE o.id=? AND o.status='completed' AND f.id=? AND f.stage='detached' AND f.action='delete')`, id, eraseID).Scan(&allowed); err != nil {
			return err
		}
		if !allowed {
			return ErrProtected
		}
	}
	return s.clearKey(op, k)
}

func (s *Store) clearKey(o keyOperation, k []byte) error {
	if !validID(o.workspace) || !validID(o.id) {
		return ErrConflict
	}
	area, err := keyArea(o.kind, o.id)
	if o.kind == "probe" {
		area = staging
	} else if err != nil {
		return err
	}
	parent, err := s.dir(false, area)
	if err != nil {
		return err
	}
	defer parent.Close()
	name := o.work()
	d, err := parent.sub(name, false)
	if os.IsNotExist(err) && o.kind != "probe" {
		name = o.id
		d, err = parent.sub(name, false)
	}
	if err == nil {
		defer d.Close()
		entries, e := d.names()
		if e != nil {
			return e
		}
		unbound := name == o.work() && o.identity == parent.id+":" && len(entries) == 0
		if !unbound && o.identity != parent.id+":"+d.id {
			return ErrConflict
		}
		if o.kind == "probe" {
			if err = clearProbe(d, entries, o.id); err != nil {
				return err
			}
		} else if len(entries) > 0 {
			if len(entries) != 1 || entries[0] != secretFile {
				return ErrConflict
			}
			b, e := d.read(secretFile, 0600)
			if e != nil || digest(b) != o.digest {
				return ErrConflict
			}
			if _, err = openSealed(k, o.kind, o.id, b); err != nil {
				return err
			}
			if err = d.remove(secretFile, false); err != nil {
				return err
			}
			if err = s.boundary("key_unlinked"); err != nil {
				return err
			}
		}
		if !sameDirectory(parent, name, d.id) {
			return ErrConflict
		}
		d.Close()
		if err = parent.remove(name, true); err != nil {
			return err
		}
	} else if !os.IsNotExist(err) {
		return err
	}
	return affected(s.db.Exec("DELETE FROM certificate_key_operations WHERE workspace=?", o.workspace))
}

func sameDirectory(parent *directory, name, id string) bool {
	d, err := parent.sub(name, false)
	if err != nil {
		return false
	}
	defer d.Close()
	return d.id == id
}

func clearProbe(parent *directory, names []string, marker string) error {
	for _, name := range names {
		if name != "a" && name != "b" {
			return ErrConflict
		}
		d, err := parent.sub(name, false)
		if err != nil {
			return err
		}
		defer d.Close()
		items, err := d.names()
		if err != nil {
			return err
		}
		if len(items) > 0 {
			if len(items) != 1 || items[0] != "probe" {
				return ErrConflict
			}
			b, err := d.read("probe", 0600)
			if err != nil || string(b) != marker {
				return ErrConflict
			}
			if err = d.remove("probe", false); err != nil {
				return err
			}
		}
		if !sameDirectory(parent, name, d.id) {
			return ErrConflict
		}
		d.Close()
		if err = parent.remove(name, true); err != nil {
			return err
		}
	}
	return nil
}
