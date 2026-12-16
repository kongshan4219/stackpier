package material

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"strings"

	"github.com/google/uuid"
)

// The initial reservation also protects partially written history. Until
// history is durable the journal carries only public PEM and a sealed key.
type intent struct {
	Operation
	ID, Action, Stage   string
	Before, After       string
	Original, Candidate fingerprint
	New                 *record
	Digest              string
	Archive             files
	Remove              map[string]fingerprint
	HistoryID           string
	Orders              []string
}

func (s *Store) start(ctx context.Context, op Operation, action string) (*intent, resource, error) {
	if err := s.Supported(); err != nil {
		return nil, resource{}, err
	}
	if !validID(op.CertificateID) || !validID(op.RunID) {
		return nil, resource{}, ErrConflict
	}
	c, err := s.resource(ctx, op.CertificateID)
	if err != nil {
		return nil, c, err
	}
	_, identity, err := s.Inspect(ctx, op.CertificateID, op.Directory)
	if err != nil || identity != op.Identity || op.Revision != c.revision || c.pending != "" {
		return nil, c, ErrConflict
	}
	j := &intent{Operation: op, ID: uuid.NewString(), Action: action, Before: c.current}
	if c.current != "" {
		r, err := s.version(ctx, op.CertificateID, c.current)
		if err != nil {
			return nil, c, err
		}
		j.Original = r.Public
		j.Original.ID = c.identity
	}
	return j, c, nil
}

func (s *Store) boundary(stage string) error {
	if s.checkpoint != nil {
		return s.checkpoint(stage)
	}
	return nil
}

type writer interface {
	ExecContext(context.Context, string, ...any) (sql.Result, error)
}

func affected(result sql.Result, err error) error {
	if err != nil {
		return err
	}
	n, err := result.RowsAffected()
	if err != nil || n != 1 {
		return ErrConflict
	}
	return nil
}

func (s *Store) register(ctx context.Context, j *intent) error {
	now := s.timestamp()
	return affected(s.db.ExecContext(ctx, `INSERT INTO certificate_file_operations(id,run_id,certificate_id,action,stage,before_version_id,after_version_id,data_json,created_at,updated_at)
 SELECT ?,?,?,?, ?,nullif(?,''),nullif(?,''),?,?,? FROM certificates c JOIN certificate_runs r ON r.certificate_id=c.id
 WHERE c.id=? AND c.revision=? AND c.directory_name=? AND coalesce(c.current_version_id,'')=? AND c.pending_version_id IS NULL AND r.id=?
 AND NOT EXISTS(SELECT 1 FROM certificate_file_operations f WHERE f.certificate_id=c.id AND f.stage<>'done')`,
		j.ID, j.RunID, j.CertificateID, j.Action, j.Stage, j.Before, j.After, encode(j), now, now, j.CertificateID, j.Revision, j.Directory, j.Before, j.RunID))
}

func (s *Store) advance(ctx context.Context, q writer, j *intent, next string) error {
	old := j.Stage
	j.Stage = next
	raw := encode(j)
	if next == "done" {
		raw = "{}"
	}
	return affected(q.ExecContext(ctx, "UPDATE certificate_file_operations SET stage=?,data_json=?,updated_at=? WHERE id=? AND stage=?", next, raw, s.timestamp(), j.ID, old))
}

func (s *Store) Recover(ctx context.Context, runID string) (string, error) {
	var raw, stage, after string
	err := s.db.QueryRowContext(ctx, "SELECT data_json,stage,coalesce(after_version_id,'') FROM certificate_file_operations WHERE run_id=?", runID).Scan(&raw, &stage, &after)
	if err != nil {
		return "", err
	}
	if stage == "done" {
		return after, nil
	}
	var j intent
	if json.Unmarshal([]byte(raw), &j) != nil || j.RunID != runID || j.Stage != stage || !validID(j.ID) || !validID(j.CertificateID) {
		return "", ErrUnknown
	}
	if err = s.Supported(); err != nil {
		return "", err
	}
	return s.resume(ctx, &j)
}

func (s *Store) resume(ctx context.Context, j *intent) (string, error) {
	root, err := s.dir(false)
	if err != nil {
		return "", err
	}
	defer root.Close()
	base, _, _ := strings.Cut(j.Identity, ":")
	if base != root.id {
		return "", ErrUnknown
	}
	if dir, e := Directory(j.Directory, ""); e != nil || dir != j.Directory {
		return "", ErrUnknown
	}
	c, err := s.resource(ctx, j.CertificateID)
	if err != nil || c.directory != j.Directory {
		return "", ErrUnknown
	}
	if j.Stage != "cleanup" && (c.revision != j.Revision || c.current != j.Before) {
		return "", ErrUnknown
	}
	if j.Action == "delete" || j.Action == "delete_version" {
		return "", s.erase(ctx, root, j)
	}
	if j.Stage == "saving" {
		if err = s.saveHistory(ctx, j); err != nil {
			return "", err
		}
	}
	if j.Stage == "staging" {
		if err = s.prepare(ctx, j); err != nil {
			return "", err
		}
	}
	if j.Stage == "ready" {
		if err = s.exchange(ctx, root, j); err != nil {
			return "", err
		}
	}
	if j.Stage != "cleanup" || !j.Candidate.match(root, j.Directory) {
		return "", ErrUnknown
	}
	if err = s.cleanup(ctx, j); err != nil {
		return j.After, err
	}
	return j.After, nil
}

func (s *Store) cleanup(ctx context.Context, j *intent) error {
	d, err := s.dir(false, staging)
	if err != nil {
		return err
	}
	defer d.Close()
	if err = j.Original.clear(d, j.ID); err != nil {
		return err
	}
	var id string
	err = s.db.QueryRowContext(ctx, "SELECT id FROM certificate_orders WHERE run_id=?", j.RunID).Scan(&id)
	if err == nil {
		if err = s.DeleteKey("order", id); err != nil {
			return err
		}
	} else if !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	return s.advance(ctx, s.db, j, "done")
}
