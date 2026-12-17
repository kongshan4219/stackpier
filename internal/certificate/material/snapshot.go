package material

import (
	"context"
	"database/sql"
	"errors"
	"os"
	"path/filepath"
)

type snapshot struct {
	current, history map[string]string
	keys             map[string]string
	used             bool
}

// Verify authenticates copied data without initializing the vault or
// changing the database. A copy has different inodes from its source.
func Verify(ctx context.Context, db *sql.DB, dataDir string) (bool, error) {
	result, err := verify(ctx, db, dataDir, false)
	return result.used, err
}

// VerifyCurrent additionally checks that live directory identities were
// not exchanged behind the manager's back before snapshot creation.
func VerifyCurrent(ctx context.Context, db *sql.DB, dataDir string) (bool, error) {
	result, err := verify(ctx, db, dataDir, true)
	return result.used, err
}

// Rebind is restricted to a verified platform restore, never normal startup.
func Rebind(ctx context.Context, db *sql.DB, dataDir string) error {
	result, err := verify(ctx, db, dataDir, false)
	if err != nil || !result.used {
		return err
	}
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	for id, identity := range result.current {
		if err = affected(tx.ExecContext(ctx, "UPDATE certificates SET directory_identity=? WHERE id=?", identity, id)); err != nil {
			return err
		}
	}
	for id, identity := range result.history {
		if err = affected(tx.ExecContext(ctx, "UPDATE certificate_versions SET identity=? WHERE id=?", identity, id)); err != nil {
			return err
		}
	}
	for workspace, identity := range result.keys {
		if err = affected(tx.ExecContext(ctx, "UPDATE certificate_key_operations SET identity=? WHERE workspace=?", identity, workspace)); err != nil {
			return err
		}
	}
	return tx.Commit()
}

func verify(ctx context.Context, db *sql.DB, dataDir string, live bool) (snapshot, error) {
	out := snapshot{current: map[string]string{}, history: map[string]string{}, keys: map[string]string{}}
	s := New(db, dataDir)
	s.snapshot = true
	// Do not run initialize, generate a key, probe rename or create directories.
	s.once.Do(func() {})
	var supported bool
	if err := db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM sqlite_schema WHERE name='certificate_settings')`).Scan(&supported); err != nil {
		return out, err
	}
	if supported {
		var busy bool
		err := db.QueryRowContext(ctx, `SELECT key_id,
 EXISTS(SELECT 1 FROM certificates) OR EXISTS(SELECT 1 FROM cloudflare_credentials)
 OR EXISTS(SELECT 1 FROM certificate_accounts) OR EXISTS(SELECT 1 FROM certificate_requests)
 OR EXISTS(SELECT 1 FROM certificate_key_operations)
 OR EXISTS(SELECT 1 FROM certificate_runs) OR revision>1,
 EXISTS(SELECT 1 FROM certificate_file_operations WHERE stage<>'done')
 FROM certificate_settings WHERE id=1`).Scan(&s.keyID, &out.used, &busy)
		if err != nil || busy {
			return out, ErrUnknown
		}
		var syncSupported bool
		if err = db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM sqlite_schema WHERE name='certificate_sync_tasks')`).Scan(&syncSupported); err != nil {
			return out, err
		}
		if syncSupported {
			var syncBusy bool
			if err = db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM certificate_sync_tasks WHERE active=1)
 OR EXISTS(SELECT 1 FROM tasks WHERE action='certificate_sync' AND status IN ('pending','running'))`).Scan(&syncBusy); err != nil || syncBusy {
				return out, ErrUnknown
			}
		}
	}
	if s.keyID == "" {
		if out.used {
			return out, ErrKey
		}
		for _, name := range []string{master, "cert"} {
			if _, e := os.Lstat(filepath.Join(s.data, name)); !errors.Is(e, os.ErrNotExist) {
				return out, ErrKey
			}
		}
		return out, nil
	}
	if _, err := s.key(); err != nil {
		return out, err
	}
	if err := s.verifySecrets(ctx, live, out.keys); err != nil {
		return out, err
	}
	records, err := s.db.QueryContext(ctx, "SELECT id FROM certificates")
	if err != nil {
		return out, err
	}
	var ids []string
	for records.Next() {
		var id string
		if err = records.Scan(&id); err != nil {
			records.Close()
			return out, err
		}
		ids = append(ids, id)
	}
	records.Close()
	if err = records.Err(); err != nil {
		return out, err
	}
	expected := map[string]bool{accounts: true, history: true, staging: true}
	owners := map[string]bool{}
	for _, id := range ids {
		c, err := s.resource(ctx, id)
		if err != nil {
			return out, err
		}
		if !validID(id) || c.pending != "" {
			return out, ErrUnknown
		}
		if name, err := Directory(c.directory, ""); err != nil || name != c.directory {
			return out, ErrConflict
		}
		versions, err := s.records(ctx, id)
		if err != nil {
			return out, err
		}
		if len(versions) != 0 {
			owners[id] = true
			names := map[string]bool{}
			for _, v := range versions {
				names[v.ID] = true
			}
			if err = s.checkNames(names, history, id); err != nil {
				return out, err
			}
		}
		for _, r := range versions {
			d, err := s.dir(false, history, id, r.ID)
			if err != nil {
				return out, err
			}
			d.Close()
			if live && d.id != r.History.ID {
				return out, ErrConflict
			}
			r.History.ID = d.id
			if _, err = s.decrypt(id, r); err != nil {
				return out, err
			}
			out.history[r.ID] = r.History.ID
			if c.current == r.ID {
				d, err = s.dir(false, c.directory)
				if err != nil {
					return out, err
				}
				if live && d.id != c.identity {
					d.Close()
					return out, ErrConflict
				}
				r.Public.ID = d.id
				_, err = r.Public.check(d, false)
				d.Close()
				if err != nil {
					return out, err
				}
				out.current[id] = r.Public.ID
				expected[c.directory] = true
			}
		}
		if c.current != "" && out.current[id] == "" {
			return out, ErrConflict
		}
	}
	if err = s.checkNames(owners, history); err != nil {
		return out, err
	}
	return out, s.checkNames(expected)
}

func (s *Store) checkNames(expected map[string]bool, path ...string) error {
	root, err := s.dir(false, path...)
	if err != nil {
		return err
	}
	defer root.Close()
	names, err := root.names()
	if err != nil {
		return err
	}
	if len(names) != len(expected) {
		return ErrConflict
	}
	for _, name := range names {
		if !expected[name] {
			return ErrConflict
		}
	}
	return nil
}

func (s *Store) verifySecrets(ctx context.Context, live bool, keys map[string]string) error {
	dirs := map[string]map[string]bool{accounts: {}, staging: {}}
	rows, err := s.db.QueryContext(ctx, `WITH expected(kind,id,sealed) AS (SELECT 'cloudflare',id,token FROM cloudflare_credentials
 UNION ALL SELECT 'import',id,sealed_input FROM certificate_runs WHERE sealed_input IS NOT NULL
 UNION ALL SELECT 'account',id,NULL FROM certificate_accounts
 UNION ALL SELECT 'order',o.id,NULL FROM certificate_orders o JOIN certificate_runs r ON r.id=o.run_id
 WHERE o.status<>'failed' AND (o.status<>'completed' OR r.after_version_id IS NULL))
 SELECT e.kind,e.id,e.sealed,coalesce(k.workspace,''),coalesce(k.identity,''),coalesce(k.digest,'')
 FROM expected e LEFT JOIN certificate_key_operations k ON k.kind=e.kind AND k.id=e.id`)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var kind, id, workspace, identity, sum string
		var sealed []byte
		if err = rows.Scan(&kind, &id, &sealed, &workspace, &identity, &sum); err != nil {
			return err
		}
		if kind == "account" || kind == "order" {
			area, e := keyArea(kind, id)
			if e != nil {
				return e
			}
			dirs[area][id] = true
			if e = s.checkNames(map[string]bool{secretFile: true}, area, id); e != nil {
				return e
			}
			if !validID(workspace) || identity == "" {
				return ErrKey
			}
			if !live {
				identity = ""
			}
			keys[workspace], _, err = s.readKey(kind, id, identity, sum)
		} else {
			_, err = s.Open(kind, id, sealed)
		}
		if err != nil {
			return err
		}
	}
	if err = rows.Err(); err != nil {
		return err
	}
	var count int
	if err = s.db.QueryRowContext(ctx, "SELECT COUNT(*) FROM certificate_key_operations").Scan(&count); err != nil {
		return err
	}
	if count != len(keys) {
		return ErrConflict
	}
	for area, names := range dirs {
		if err = s.checkNames(names, area); err != nil {
			return err
		}
	}
	return nil
}
