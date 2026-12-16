package material

import (
	"context"
	"database/sql"
	"errors"
	"os"
)

func (s *Store) DeleteVersion(ctx context.Context, op Operation, vid string) error {
	j, _, err := s.start(ctx, op, "delete_version")
	if err != nil {
		return err
	}
	r, err := s.version(ctx, op.CertificateID, vid)
	if err != nil {
		return err
	}
	versions, err := s.Versions(ctx, op.CertificateID, op.Domains)
	if err != nil {
		return err
	}
	for _, v := range versions {
		if v.ID == vid && len(v.ProtectedReasons) > 0 {
			return ErrProtected
		}
	}
	return s.remove(ctx, j, []record{r})
}

func (s *Store) Delete(ctx context.Context, op Operation) error {
	j, _, err := s.start(ctx, op, "delete")
	if err != nil {
		return err
	}
	if err = s.canDelete(ctx, op); err != nil {
		return err
	}
	rows, err := s.db.QueryContext(ctx, `SELECT o.id FROM certificate_orders o JOIN certificate_runs r ON r.id=o.run_id WHERE r.certificate_id=?`, op.CertificateID)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var oid string
		if err = rows.Scan(&oid); err != nil {
			return err
		}
		j.Orders = append(j.Orders, oid)
	}
	if err = rows.Err(); err != nil {
		return err
	}
	records, err := s.records(ctx, op.CertificateID)
	if err != nil {
		return err
	}
	return s.remove(ctx, j, records)
}

func (s *Store) canDelete(ctx context.Context, op Operation) error {
	var blocked bool
	err := s.db.QueryRowContext(ctx, `SELECT EXISTS(
 SELECT 1 FROM certificate_runs r LEFT JOIN certificate_orders o ON o.run_id=r.id
 LEFT JOIN certificate_challenges c ON c.order_id=o.id
 WHERE r.certificate_id=? AND (
 (r.id<>? AND coalesce(json_extract(r.data_json,'$.OriginalID'),r.parent_run_id,'')<>? AND r.status IN ('pending','running'))
 OR o.status NOT IN ('completed','failed') OR c.status NOT IN ('completed','failed')))`, op.CertificateID, op.RunID, op.RunID).Scan(&blocked)
	if err != nil {
		return err
	}
	if blocked {
		return ErrProtected
	}
	return nil
}

func (s *Store) remove(ctx context.Context, j *intent, records []record) error {
	j.Stage = "removing"
	j.Remove = map[string]fingerprint{}
	for _, r := range records {
		if _, err := s.historical(j.CertificateID, r); err != nil {
			return err
		}
		j.Remove[r.ID] = r.History
	}
	d, err := s.dir(false, history, j.CertificateID)
	if err == nil {
		defer d.Close()
		j.HistoryID = d.id
		if j.Action == "delete" {
			names, e := d.names()
			if e != nil {
				return e
			}
			if len(names) != len(records) {
				return ErrConflict
			}
		}
		d.Close()
	} else if !errors.Is(err, os.ErrNotExist) || len(records) != 0 {
		return ErrConflict
	}
	if err = s.register(ctx, j); err != nil {
		return err
	}
	_, err = s.resume(ctx, j)
	return err
}

// Move the entire published directory out of view before removing its
// members. On restart we only unlink files matching the frozen scope.
func (s *Store) detach(ctx context.Context, root *directory, j *intent) error {
	if err := s.canDelete(ctx, j.Operation); err != nil {
		return err
	}
	temp, err := s.dir(false, staging)
	if err != nil {
		return err
	}
	defer temp.Close()
	if j.Original.ID != "" {
		if j.Original.match(root, j.Directory) {
			if err = s.switchDir(root, j.Directory, temp, j.ID, false); err != nil {
				return err
			}
			if err = errors.Join(root.sync(), temp.sync()); err != nil {
				return ErrUnknown
			}
		}
		if !j.Original.match(temp, j.ID) {
			return ErrUnknown
		}
	}
	if !(fingerprint{}).match(root, j.Directory) {
		return ErrUnknown
	}
	if err = s.boundary("detach"); err != nil {
		return err
	}
	return s.advance(ctx, s.db, j, "detached")
}

func (s *Store) erase(ctx context.Context, root *directory, j *intent) error {
	all := j.Action == "delete"
	if all {
		if j.Stage == "removing" {
			if err := s.detach(ctx, root, j); err != nil {
				return err
			}
		}
		if j.Stage != "detached" || !(fingerprint{}).match(root, j.Directory) {
			return ErrUnknown
		}
		temp, err := s.dir(false, staging)
		if err != nil {
			return err
		}
		defer temp.Close()
		if err = j.Original.clear(temp, j.ID); err != nil {
			return err
		}
		for _, id := range j.Orders {
			if err = s.deleteKey("order", id, j.ID); err != nil {
				return err
			}
		}
	} else if !j.Original.match(root, j.Directory) {
		return ErrUnknown
	}
	if err := s.eraseHistory(j); err != nil {
		return err
	}
	if err := s.boundary("erased"); err != nil {
		return err
	}
	if all && !(fingerprint{}).match(root, j.Directory) {
		return ErrUnknown
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if all {
		if err = eraseResource(ctx, tx, j); err != nil {
			return err
		}
	} else {
		for vid := range j.Remove {
			if err = affected(tx.ExecContext(ctx, "DELETE FROM certificate_versions WHERE certificate_id=? AND id=?", j.CertificateID, vid)); err != nil {
				return err
			}
		}
	}
	if err = s.advance(ctx, tx, j, "done"); err != nil {
		return err
	}
	return tx.Commit()
}

func (s *Store) eraseHistory(j *intent) error {
	parent, err := s.dir(false, history)
	if err != nil {
		return err
	}
	defer parent.Close()
	d, err := parent.sub(j.CertificateID, false)
	if errors.Is(err, os.ErrNotExist) && j.Action == "delete" {
		return nil
	}
	if err != nil {
		return err
	}
	defer d.Close()
	if d.id != j.HistoryID {
		return ErrUnknown
	}
	for vid, fp := range j.Remove {
		if err = fp.clear(d, vid); err != nil {
			return err
		}
		if err = s.boundary("remove_version"); err != nil {
			return err
		}
	}
	if j.Action == "delete" {
		d.Close()
		return parent.remove(j.CertificateID, true)
	}
	return nil
}

func eraseResource(ctx context.Context, tx *sql.Tx, j *intent) error {
	for _, query := range []string{
		`UPDATE certificates SET current_version_id=NULL WHERE id=?`,
		`DELETE FROM certificate_versions WHERE certificate_id=?`,
		`DELETE FROM certificate_challenges WHERE order_id IN (SELECT o.id FROM certificate_orders o JOIN certificate_runs r ON r.id=o.run_id WHERE r.certificate_id=?)`,
		`DELETE FROM certificate_orders WHERE run_id IN (SELECT id FROM certificate_runs WHERE certificate_id=?)`,
		`DELETE FROM certificate_notifications WHERE certificate_id=?`,
		`UPDATE certificate_runs SET sealed_input=NULL WHERE certificate_id=?`,
		`DELETE FROM certificate_file_operations WHERE certificate_id=? AND stage='done'`,
	} {
		if _, err := tx.ExecContext(ctx, query, j.CertificateID); err != nil {
			return err
		}
	}
	return affected(tx.ExecContext(ctx, "DELETE FROM certificates WHERE id=? AND revision=? AND pending_version_id IS NULL", j.CertificateID, j.Revision))
}
