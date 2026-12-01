package artifact

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"io"
	"net/http"
	"os"
	"path/filepath"

	"github.com/google/uuid"
	"github.com/kongshan4219/stackpier/internal/apperr"
	"github.com/kongshan4219/stackpier/internal/clock"
)

type Artifact struct {
	ID          string `json:"id"`
	Name        string `json:"name"`
	Version     string `json:"version"`
	Filename    string `json:"filename"`
	SHA256      string `json:"sha256"`
	SizeBytes   int64  `json:"size_bytes"`
	StoragePath string `json:"storage_path"`
	CreatedAt   string `json:"created_at"`
}

// ReferenceCheck queries references using the deletion transaction. Implementations
// return ARTIFACT_IN_USE with the referencing IDs, or nil to permit deletion.
type ReferenceCheck func(context.Context, *sql.Tx, string) error

type Service struct {
	db       *sql.DB
	dir      string
	maxBytes int64
	checks   []ReferenceCheck
}

func NewService(db *sql.DB, dataDir string, maxBytes int64, checks ...ReferenceCheck) *Service {
	return &Service{db: db, dir: filepath.Join(dataDir, "artifacts"), maxBytes: maxBytes, checks: checks}
}

// Pending holds a complete file until the remaining multipart fields are validated.
type Pending struct {
	service      *Service
	path, digest string
	size         int64
}

func (p *Pending) Discard() { _ = os.Remove(p.path) }

func (s *Service) Stage(src io.Reader) (*Pending, error) {
	if err := os.MkdirAll(s.dir, 0700); err != nil {
		return nil, err
	}
	path := filepath.Join(s.dir, ".tmp-"+uuid.NewString())
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	if err != nil {
		return nil, err
	}
	hash := sha256.New()
	n, err := io.Copy(io.MultiWriter(f, hash), io.LimitReader(src, s.maxBytes))
	if err == nil && n == s.maxBytes {
		var extra [1]byte
		count, readErr := io.ReadFull(src, extra[:])
		switch {
		case count > 0:
			err = apperr.New(http.StatusRequestEntityTooLarge, apperr.CodePayloadTooLarge, "artifact exceeds maximum size", map[string]int64{"max_bytes": s.maxBytes})
		case readErr != io.EOF:
			err = readErr
		}
	}
	closeErr := f.Close()
	if err == nil {
		err = closeErr
	}
	if err != nil {
		_ = os.Remove(path)
		return nil, err
	}
	return &Pending{s, path, hex.EncodeToString(hash.Sum(nil)), n}, nil
}

const columns = "id, name, version, filename, sha256, size_bytes, storage_path, created_at"

func (p *Pending) Save(ctx context.Context, name, version, filename string) (Artifact, error) {
	s := p.service
	a := Artifact{
		ID: uuid.NewString(), Name: name, Version: version, Filename: filename,
		SHA256: p.digest, SizeBytes: p.size, StoragePath: "artifacts/" + p.digest,
		CreatedAt: clock.FormatRFC3339(clock.Now()),
	}
	conn, err := s.db.Conn(ctx)
	if err != nil {
		return Artifact{}, err
	}
	defer conn.Close()
	tx, err := conn.BeginTx(ctx, nil)
	if err != nil {
		return Artifact{}, err
	}
	defer tx.Rollback()
	_, err = tx.ExecContext(ctx, `INSERT INTO artifacts (`+columns+`) VALUES (?,?,?,?,?,?,?,?)`, a.ID, name, version, filename, a.SHA256, a.SizeBytes, a.StoragePath, a.CreatedAt)
	if err != nil {
		return Artifact{}, err
	}
	target := filepath.Join(s.dir, p.digest)
	_, err = os.Stat(target)
	published := errors.Is(err, os.ErrNotExist)
	if published {
		err = os.Rename(p.path, target)
	}
	if err != nil {
		return Artifact{}, err
	}
	if err := tx.Commit(); err != nil {
		// Check the committed state before removing a newly published file.
		if published {
			var referenced bool
			queryErr := conn.QueryRowContext(context.WithoutCancel(ctx), `SELECT EXISTS(SELECT 1 FROM artifacts WHERE sha256=?)`, p.digest).Scan(&referenced)
			if queryErr == nil && !referenced {
				_ = os.Remove(target)
			}
		}
		return Artifact{}, err
	}
	return a, nil
}
func scan(row interface{ Scan(...any) error }) (Artifact, error) {
	var a Artifact
	err := row.Scan(&a.ID, &a.Name, &a.Version, &a.Filename, &a.SHA256, &a.SizeBytes, &a.StoragePath, &a.CreatedAt)
	return a, err
}
func notFound(id string) error {
	return apperr.New(http.StatusNotFound, apperr.CodeNotFound, "artifact not found", map[string]string{"resource": "artifact", "id": id})
}
func (s *Service) Get(ctx context.Context, id string) (Artifact, error) {
	a, err := scan(s.db.QueryRowContext(ctx, `SELECT `+columns+` FROM artifacts WHERE id=?`, id))
	if errors.Is(err, sql.ErrNoRows) {
		err = notFound(id)
	}
	return a, err
}
func (s *Service) List(ctx context.Context) ([]Artifact, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT `+columns+` FROM artifacts ORDER BY created_at DESC, id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var result []Artifact
	for rows.Next() {
		a, err := scan(rows)
		if err != nil {
			return nil, err
		}
		result = append(result, a)
	}
	return result, rows.Err()
}
func (s *Service) Delete(ctx context.Context, id string) error {
	// store.Open owns a single pooled connection. Reserve it through unlink so
	// another upload cannot reuse the digest between commit and file removal.
	conn, err := s.db.Conn(ctx)
	if err != nil {
		return err
	}
	defer conn.Close()
	tx, err := conn.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var digest string
	err = tx.QueryRowContext(ctx, `SELECT sha256 FROM artifacts WHERE id=?`, id).Scan(&digest)
	if errors.Is(err, sql.ErrNoRows) {
		return notFound(id)
	}
	if err != nil {
		return err
	}
	for _, check := range s.checks {
		if err := check(ctx, tx, id); err != nil {
			return err
		}
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM artifacts WHERE id=?`, id); err != nil {
		return err
	}
	var shared bool
	if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM artifacts WHERE sha256=?)`, digest).Scan(&shared); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	if !shared {
		err = os.Remove(filepath.Join(s.dir, digest))
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return err
	}
	return nil
}
