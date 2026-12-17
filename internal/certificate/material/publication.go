package material

import (
	"context"
	"database/sql"
	"errors"

	"github.com/google/uuid"
	"github.com/kongshan4219/stackpier/internal/clock"
)

func (s *Store) Publish(ctx context.Context, op Operation, source string, input Input) (string, error) {
	var exact []string
	switch source {
	case "acme":
		if len(op.Domains) == 0 {
			return "", ErrInvalid
		}
		exact = op.Domains
	case "import":
	default:
		return "", ErrInvalid
	}
	v, f, err := s.validate(input, exact)
	if err != nil {
		return "", err
	}
	j, c, err := s.start(ctx, op, "publish")
	if err != nil {
		return "", err
	}
	var prior string
	err = s.db.QueryRowContext(ctx, "SELECT id FROM certificate_versions WHERE certificate_id=? AND digest=?", op.CertificateID, v.Digest).Scan(&prior)
	if err == nil {
		// Re-submitting identical material is a no-op, including when it is
		// already historical. Only an explicit restore may move that pointer.
		return j.Before, nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return "", err
	}
	v.ID, v.Source, v.Number, v.CreatedAt = uuid.NewString(), source, c.counter+1, s.Now().In(clock.Location())
	sealed, err := s.Seal("version", op.CertificateID+"/"+v.ID, f[keyName])
	if err != nil {
		return "", err
	}
	j.Archive = files{fullName: f[fullName], secretFile: sealed, "manifest.json": []byte(encode(v))}
	j.After, j.Digest, j.Stage = v.ID, v.Digest, "saving"
	j.New = &record{Version: v, History: mark("", j.Archive), Public: mark("", f)}
	if err = s.register(ctx, j); err != nil {
		return "", err
	}
	return s.resume(ctx, j)
}

func (s *Store) Restore(ctx context.Context, op Operation, versionID string) (string, error) {
	j, c, err := s.start(ctx, op, "restore")
	if err != nil {
		return "", err
	}
	if versionID == c.current {
		return "", ErrProtected
	}
	r, err := s.version(ctx, op.CertificateID, versionID)
	if err != nil {
		return "", err
	}
	if _, err = s.restorable(op.CertificateID, r, op.Domains); err != nil {
		return "", err
	}
	j.After, j.Stage = versionID, "staging"
	if err = s.register(ctx, j); err != nil {
		return "", err
	}
	return s.resume(ctx, j)
}

// Bind freshly created directories before writing their contents. On a
// retry an unbound directory may only be an empty reservation.
func (s *Store) reserve(ctx context.Context, parent *directory, name string, j *intent, fp *fingerprint) (*directory, error) {
	if !validID(name) {
		return nil, ErrUnknown
	}
	d, err := parent.sub(name, fp.ID == "")
	if err != nil {
		return nil, err
	}
	if fp.ID == "" {
		entries, e := d.names()
		if e != nil || len(entries) != 0 {
			d.Close()
			return nil, ErrUnknown
		}
		fp.ID = d.id
		if err = s.advance(ctx, s.db, j, j.Stage); err != nil {
			d.Close()
			return nil, err
		}
	}
	if fp.ID != d.id {
		d.Close()
		return nil, ErrUnknown
	}
	return d, nil
}

func (s *Store) saveHistory(ctx context.Context, j *intent) error {
	parent, err := s.dir(true, history, j.CertificateID)
	if err != nil {
		return err
	}
	defer parent.Close()
	r := j.New
	if r == nil || r.ID != j.After {
		return ErrUnknown
	}
	d, err := s.reserve(ctx, parent, j.After, j, &r.History)
	if err != nil {
		return err
	}
	defer d.Close()
	if err = r.History.fill(d, j.Archive); err != nil {
		return err
	}
	if err = s.boundary("history"); err != nil {
		return err
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err = tx.ExecContext(ctx, `INSERT INTO certificate_versions(id,certificate_id,number,source,run_id,data_json,digest,identity,created_at)
 VALUES(?,?,?,?,?,?,?,?,?)`, j.After, j.CertificateID, r.Number, r.Source, j.RunID, encode(r), j.Digest, r.History.ID, s.timestamp()); err != nil {
		return err
	}
	if err = affected(tx.ExecContext(ctx, `UPDATE certificates SET pending_version_id=?,version_counter=? WHERE id=? AND revision=? AND version_counter=? AND pending_version_id IS NULL`, j.After, r.Number, j.CertificateID, j.Revision, r.Number-1)); err != nil {
		return err
	}
	j.New = nil
	j.Archive = nil
	if err = s.advance(ctx, tx, j, "staging"); err != nil {
		return err
	}
	return tx.Commit()
}

func (s *Store) candidate(ctx context.Context, j *intent) (files, error) {
	r, err := s.version(ctx, j.CertificateID, j.After)
	if err != nil {
		return nil, err
	}
	var required []string
	if j.Action == "restore" {
		required = j.Domains
	}
	return s.restorable(j.CertificateID, r, required)
}

func (s *Store) prepare(ctx context.Context, j *intent) error {
	f, err := s.candidate(ctx, j)
	if err != nil {
		return err
	}
	parent, err := s.dir(false, staging)
	if err != nil {
		return err
	}
	defer parent.Close()
	if j.Candidate.ID == "" {
		j.Candidate = mark("", f)
	}
	d, err := s.reserve(ctx, parent, j.ID, j, &j.Candidate)
	if err != nil {
		return err
	}
	defer d.Close()
	if err = s.boundary("before_write"); err != nil {
		return err
	}
	if err = j.Candidate.fill(d, f); err != nil {
		return err
	}
	if err = s.boundary("candidate"); err != nil {
		return err
	}
	j.Stage = "ready"
	return affected(s.db.ExecContext(ctx, `UPDATE certificate_file_operations SET stage='ready',data_json=json_set(data_json,'$.Stage','ready'),updated_at=?
 WHERE id=? AND stage='staging' AND EXISTS(SELECT 1 FROM certificates c WHERE c.id=? AND c.revision=? AND coalesce(c.current_version_id,'')=? AND coalesce(c.pending_version_id,'')=?)`, s.timestamp(), j.ID, j.CertificateID, j.Revision, j.Before, pending(j)))
}

func pending(j *intent) string {
	if j.Action == "restore" {
		return ""
	}
	return j.After
}

// AcquireSwitch serializes a local publication and the final remote decision for
// one certificate. Never hold a database transaction while waiting on the peer.
func (s *Store) AcquireSwitch(ctx context.Context, certID string) (func(), error) {
	done := make(chan struct{})
	for {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		active, loaded := s.publications.LoadOrStore(certID, done)
		if !loaded {
			return func() { s.publications.Delete(certID); close(done) }, nil
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-active.(chan struct{}):
		}
	}
}

func (s *Store) exchange(ctx context.Context, root *directory, j *intent) error {
	release, err := s.AcquireSwitch(ctx, j.CertificateID)
	if err != nil {
		return err
	}
	defer release()
	parent, err := s.dir(false, staging)
	if err != nil {
		return err
	}
	defer parent.Close()
	if err = s.boundary("intent"); err != nil {
		return err
	}
	if !j.Candidate.match(root, j.Directory) {
		if !j.Original.match(root, j.Directory) || !j.Candidate.match(parent, j.ID) {
			return ErrUnknown
		}
		if _, err = s.candidate(ctx, j); err != nil {
			return err
		}
		c, err := s.resource(ctx, j.CertificateID)
		if err != nil || c.revision != j.Revision || c.current != j.Before || c.pending != pending(j) {
			return ErrConflict
		}
		if err = s.switchDir(parent, j.ID, root, j.Directory, j.Before != ""); err != nil {
			return err
		}
		if err = s.boundary("exchange"); err != nil {
			return err
		}
	}
	if err = errors.Join(parent.sync(), root.sync()); err != nil {
		return ErrUnknown
	}
	if err = s.boundary("confirm"); err != nil {
		return err
	}
	// Confirm the fixed path through a new directory handle. An exchanged
	// or remounted parent invalidates the operation.
	live, err := s.dir(false)
	if err != nil {
		return ErrUnknown
	}
	defer live.Close()
	if live.id != root.id || !j.Candidate.match(live, j.Directory) || !j.Original.match(parent, j.ID) {
		return ErrUnknown
	}
	r, err := s.version(ctx, j.CertificateID, j.After)
	if err != nil {
		return ErrUnknown
	}
	if _, err = s.decrypt(j.CertificateID, r); err != nil {
		return ErrUnknown
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return ErrUnknown
	}
	defer tx.Rollback()
	restore := j.Action == "restore"
	if err = affected(tx.ExecContext(ctx, `UPDATE certificates SET
 current_version_id=?,pending_version_id=NULL,directory_identity=?,updated_at=?,
 auto_renew=CASE WHEN ? THEN 0 ELSE auto_renew END,revision=revision+?
 WHERE id=? AND revision=? AND coalesce(current_version_id,'')=? AND coalesce(pending_version_id,'')=?`,
		j.After, j.Candidate.ID, s.timestamp(), restore, restore, j.CertificateID, j.Revision, j.Before, pending(j))); err != nil {
		return ErrUnknown
	}
	if err = affected(tx.ExecContext(ctx, "UPDATE certificate_runs SET after_version_id=?, sealed_input=NULL WHERE id=?", j.After, j.RunID)); err != nil {
		return ErrUnknown
	}
	publishedNew, err := recordPublicationTx(ctx, tx, j.CertificateID, j.After, j.ID, s.timestamp())
	if err != nil {
		return ErrUnknown
	}
	if err = s.advance(ctx, tx, j, "cleanup"); err != nil {
		return ErrUnknown
	}
	if err = tx.Commit(); err != nil {
		return ErrUnknown
	}
	if publishedNew && s.OnPublish != nil {
		s.OnPublish()
	}
	return s.boundary("committed")
}
