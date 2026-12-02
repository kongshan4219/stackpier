package artifact

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"unicode"

	"github.com/google/uuid"
	"github.com/kongshan4219/stackpier/internal/apperr"
	"github.com/kongshan4219/stackpier/internal/clock"
	"github.com/kongshan4219/stackpier/internal/config"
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

	loggerMu sync.RWMutex
	logger   *slog.Logger

	tempMu      sync.Mutex
	activeTemps map[string]struct{}

	reclaimMu        sync.Mutex
	reclaimWarnedErr map[string]string
	reclaimCursorAt  string
	reclaimCursorSHA string

	removeFile func(string) error
}

const opportunisticReclaimBatchSize = 16

// NewService constructs an artifact Service storing content-addressed files under
// <dataDir>/artifacts. Non-positive maxBytes falls back to config.DefaultMaxArtifactSizeBytes.
// Logging defaults to slog.Default() and can be customized via SetLogger.
func NewService(db *sql.DB, dataDir string, maxBytes int64, checks ...ReferenceCheck) *Service {
	if maxBytes <= 0 {
		maxBytes = config.DefaultMaxArtifactSizeBytes
	}
	return &Service{
		db:               db,
		dir:              filepath.Join(dataDir, "artifacts"),
		maxBytes:         maxBytes,
		checks:           checks,
		logger:           slog.Default(),
		activeTemps:      make(map[string]struct{}),
		reclaimWarnedErr: make(map[string]string),
		removeFile:       os.Remove,
	}
}

// SetLogger overrides the logger used for cleanup and reclamation diagnostics.
// Passing nil resets the logger to slog.Default().
func (s *Service) SetLogger(logger *slog.Logger) {
	if s == nil {
		return
	}
	if logger == nil {
		logger = slog.Default()
	}
	s.loggerMu.Lock()
	s.logger = logger
	s.loggerMu.Unlock()
}

func (s *Service) log() *slog.Logger {
	if s == nil {
		return slog.Default()
	}
	s.loggerMu.RLock()
	l := s.logger
	s.loggerMu.RUnlock()
	if l == nil {
		return slog.Default()
	}
	return l
}

func (s *Service) unlink(path string) error {
	if s != nil && s.removeFile != nil {
		return s.removeFile(path)
	}
	return os.Remove(path)
}

func (s *Service) trackTemp(path string) {
	s.tempMu.Lock()
	if s.activeTemps == nil {
		s.activeTemps = make(map[string]struct{})
	}
	s.activeTemps[path] = struct{}{}
	s.tempMu.Unlock()
}

func (s *Service) untrackTemp(path string) {
	s.tempMu.Lock()
	delete(s.activeTemps, path)
	s.tempMu.Unlock()
}

func (s *Service) isActiveTemp(path string) bool {
	s.tempMu.Lock()
	_, active := s.activeTemps[path]
	s.tempMu.Unlock()
	return active
}

func (s *Service) removeTempFile(path, reason string) {
	if path == "" {
		return
	}
	if err := s.unlink(path); err != nil && !errors.Is(err, os.ErrNotExist) {
		s.log().Warn("failed to remove temporary artifact file", "reason", reason, "path", path, "error", err)
	}
}

// Pending holds a complete file until the remaining multipart fields are validated.
type Pending struct {
	service      *Service
	path, digest string
	size         int64

	mu   sync.Mutex
	done bool
}

// Discard removes the staged temporary file if it has not already been published
// or cleaned up. It is safe and idempotent to call multiple times.
func (p *Pending) Discard() {
	if p == nil || p.service == nil {
		return
	}
	p.mu.Lock()
	if p.done {
		p.mu.Unlock()
		return
	}
	p.done = true
	path := p.path
	p.mu.Unlock()

	if path == "" {
		return
	}
	p.service.removeTempFile(path, "discard")
	p.service.untrackTemp(path)
}

func (s *Service) Stage(src io.Reader) (*Pending, error) {
	if err := os.MkdirAll(s.dir, 0o700); err != nil {
		return nil, err
	}
	path := filepath.Join(s.dir, ".tmp-"+uuid.NewString())
	s.trackTemp(path)
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		s.untrackTemp(path)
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
		s.removeTempFile(path, "stage_failed")
		s.untrackTemp(path)
		return nil, err
	}
	return &Pending{service: s, path: path, digest: hex.EncodeToString(hash.Sum(nil)), size: n}, nil
}

const columns = "id, name, version, filename, sha256, size_bytes, storage_path, created_at"

func containsControlChar(s string) bool {
	for _, r := range s {
		if unicode.IsControl(r) {
			return true
		}
	}
	return false
}

func validationError(field, reason, message string) error {
	return apperr.New(
		http.StatusBadRequest,
		apperr.CodeValidationError,
		message,
		map[string]string{"field": field, "reason": reason},
	)
}

func validateMetadata(name, version, filename string) (string, string, string, error) {
	if containsControlChar(name) {
		return "", "", "", validationError("name", "invalid_characters", "artifact name must not contain control characters")
	}
	name = strings.TrimSpace(name)
	if name == "" {
		return "", "", "", validationError("name", "required", "artifact name is required")
	}

	if containsControlChar(version) {
		return "", "", "", validationError("version", "invalid_characters", "artifact version must not contain control characters")
	}
	version = strings.TrimSpace(version)
	if version == "" {
		return "", "", "", validationError("version", "required", "artifact version is required")
	}

	if containsControlChar(filename) {
		return "", "", "", validationError("filename", "invalid_filename", "artifact filename must not contain control characters")
	}
	if strings.ContainsAny(filename, `/\`) {
		return "", "", "", validationError("filename", "invalid_filename", "artifact filename must not contain path separators")
	}
	filename = strings.TrimSpace(filename)
	if filename == "" || filename == "." || filename == ".." {
		return "", "", "", validationError("filename", "invalid_filename", "artifact filename is invalid")
	}

	return name, version, filename, nil
}

func (p *Pending) Save(ctx context.Context, name, version, filename string) (Artifact, error) {
	if p == nil || p.service == nil {
		return Artifact{}, errors.New("pending artifact is nil")
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.done {
		return Artifact{}, errors.New("pending artifact already consumed")
	}

	validName, validVersion, validFilename, err := validateMetadata(name, version, filename)
	if err != nil {
		return Artifact{}, err
	}

	s := p.service
	a := Artifact{
		ID: uuid.NewString(), Name: validName, Version: validVersion, Filename: validFilename,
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

	_, err = tx.ExecContext(ctx, `INSERT INTO artifacts (`+columns+`) VALUES (?,?,?,?,?,?,?,?)`, a.ID, a.Name, a.Version, a.Filename, a.SHA256, a.SizeBytes, a.StoragePath, a.CreatedAt)
	if err != nil {
		return Artifact{}, err
	}
	if _, err = tx.ExecContext(ctx, `DELETE FROM artifact_pending_deletes WHERE sha256=?`, a.SHA256); err != nil {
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
	if published {
		p.done = true
		s.untrackTemp(p.path)
	}

	if err := tx.Commit(); err != nil {
		// Check the committed state before removing a newly published file.
		if published {
			bgCtx := context.WithoutCancel(ctx)
			var referenced bool
			queryErr := conn.QueryRowContext(bgCtx, `SELECT EXISTS(SELECT 1 FROM artifacts WHERE sha256=?)`, p.digest).Scan(&referenced)
			if queryErr == nil && !referenced {
				if rmErr := s.unlink(target); rmErr != nil && !errors.Is(rmErr, os.ErrNotExist) {
					s.log().Warn("failed to remove newly published artifact after commit error", "sha256", p.digest, "path", target, "error", rmErr)
					if _, insErr := conn.ExecContext(bgCtx, `INSERT OR REPLACE INTO artifact_pending_deletes (sha256, created_at) VALUES (?, ?)`, p.digest, clock.FormatRFC3339(clock.Now())); insErr != nil {
						s.log().Warn("failed to record pending delete after commit error", "sha256", p.digest, "error", insErr)
					}
				}
			}
		}
		return Artifact{}, err
	}

	p.done = true
	if !published {
		s.removeTempFile(p.path, "reused_digest")
		s.untrackTemp(p.path)
	}
	s.clearReclaimWarn(a.SHA256)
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
	// store.Open owns a single pooled connection. Reserve it through commit and
	// reclamation so another upload cannot reuse the digest before unlink.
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
	if !shared {
		if _, err := tx.ExecContext(ctx, `INSERT OR REPLACE INTO artifact_pending_deletes (sha256, created_at) VALUES (?, ?)`, digest, clock.FormatRFC3339(clock.Now())); err != nil {
			return err
		}
	}
	if err := tx.Commit(); err != nil {
		return err
	}

	// Metadata deletion and pending reclamation are durably committed. Attempt immediate
	// file unlink for this digest while holding the single DB connection, then opportunistically
	// rotate through a bounded batch of older pending deletes; if unlink fails (e.g. file lock
	// or permission error), the digest remains persisted for later recovery via Cleanup/ReclaimPendingDeletes.
	bgCtx := context.WithoutCancel(ctx)
	if !shared {
		_ = s.reclaimSingleDigestConn(bgCtx, conn, digest)
	}
	_ = s.reclaimPendingDeletesBatchConn(bgCtx, conn, digest, opportunisticReclaimBatchSize)
	return nil
}

func (s *Service) shouldWarnReclaim(digest, errMsg string) bool {
	s.reclaimMu.Lock()
	defer s.reclaimMu.Unlock()
	if s.reclaimWarnedErr == nil {
		s.reclaimWarnedErr = make(map[string]string)
	}
	if s.reclaimWarnedErr[digest] == errMsg {
		return false
	}
	s.reclaimWarnedErr[digest] = errMsg
	return true
}

func (s *Service) clearReclaimWarn(digest string) {
	s.reclaimMu.Lock()
	delete(s.reclaimWarnedErr, digest)
	s.reclaimMu.Unlock()
}

// ReclaimPendingDeletes retries unlinking any digests persisted in artifact_pending_deletes
// while holding the single DB connection and re-verifying zero references in artifacts.
func (s *Service) ReclaimPendingDeletes(ctx context.Context) error {
	if ctx == nil {
		ctx = context.Background()
	}
	conn, err := s.db.Conn(ctx)
	if err != nil {
		return err
	}
	defer conn.Close()
	return s.reclaimPendingDeletesConn(ctx, conn)
}

func (s *Service) reclaimPendingDeletesConn(ctx context.Context, conn *sql.Conn) error {
	rows, err := conn.QueryContext(ctx, `SELECT sha256 FROM artifact_pending_deletes ORDER BY created_at, sha256`)
	if err != nil {
		s.log().Warn("failed to query pending artifact deletes", "error", err)
		return err
	}
	var digests []string
	for rows.Next() {
		var digest string
		if err := rows.Scan(&digest); err != nil {
			_ = rows.Close()
			return err
		}
		digests = append(digests, digest)
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return err
	}
	if err := rows.Close(); err != nil {
		return err
	}

	var errs []error
	for _, digest := range digests {
		if err := ctx.Err(); err != nil {
			errs = append(errs, err)
			break
		}
		if err := s.reclaimSingleDigestConn(ctx, conn, digest); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

type pendingDeleteEntry struct {
	sha256    string
	createdAt string
}

func (s *Service) reclaimPendingDeletesBatchConn(ctx context.Context, conn *sql.Conn, excludeDigest string, limit int) error {
	if limit <= 0 {
		return nil
	}
	s.reclaimMu.Lock()
	cursorAt, cursorSHA := s.reclaimCursorAt, s.reclaimCursorSHA
	s.reclaimMu.Unlock()

	queryBatch := func(afterAt, afterSHA string) ([]pendingDeleteEntry, error) {
		var (
			rows *sql.Rows
			err  error
		)
		if afterAt == "" && afterSHA == "" {
			rows, err = conn.QueryContext(ctx,
				`SELECT sha256, created_at FROM artifact_pending_deletes WHERE sha256 != ? ORDER BY created_at, sha256 LIMIT ?`,
				excludeDigest, limit,
			)
		} else {
			rows, err = conn.QueryContext(ctx,
				`SELECT sha256, created_at FROM artifact_pending_deletes WHERE (created_at > ? OR (created_at = ? AND sha256 > ?)) AND sha256 != ? ORDER BY created_at, sha256 LIMIT ?`,
				afterAt, afterAt, afterSHA, excludeDigest, limit,
			)
		}
		if err != nil {
			return nil, err
		}
		var batch []pendingDeleteEntry
		for rows.Next() {
			var entry pendingDeleteEntry
			if err := rows.Scan(&entry.sha256, &entry.createdAt); err != nil {
				_ = rows.Close()
				return nil, err
			}
			batch = append(batch, entry)
		}
		if err := rows.Err(); err != nil {
			_ = rows.Close()
			return nil, err
		}
		if err := rows.Close(); err != nil {
			return nil, err
		}
		return batch, nil
	}

	batch, err := queryBatch(cursorAt, cursorSHA)
	if err != nil {
		s.log().Warn("failed to query pending artifact deletes", "error", err)
		return err
	}
	if len(batch) == 0 && (cursorAt != "" || cursorSHA != "") {
		batch, err = queryBatch("", "")
		if err != nil {
			s.log().Warn("failed to query pending artifact deletes", "error", err)
			return err
		}
	}

	var nextAt, nextSHA string
	if len(batch) == limit {
		last := batch[len(batch)-1]
		nextAt, nextSHA = last.createdAt, last.sha256
	}
	s.reclaimMu.Lock()
	s.reclaimCursorAt, s.reclaimCursorSHA = nextAt, nextSHA
	s.reclaimMu.Unlock()

	var errs []error
	for _, entry := range batch {
		if err := ctx.Err(); err != nil {
			errs = append(errs, err)
			break
		}
		if err := s.reclaimSingleDigestConn(ctx, conn, entry.sha256); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

func (s *Service) reclaimSingleDigestConn(ctx context.Context, conn *sql.Conn, digest string) error {
	var referenced bool
	if err := conn.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM artifacts WHERE sha256=?)`, digest).Scan(&referenced); err != nil {
		s.log().Warn("failed to check artifact references before reclamation", "sha256", digest, "error", err)
		return err
	}
	if referenced {
		if _, err := conn.ExecContext(ctx, `DELETE FROM artifact_pending_deletes WHERE sha256=?`, digest); err != nil {
			s.log().Warn("failed to clear referenced pending delete record", "sha256", digest, "error", err)
			return err
		}
		s.clearReclaimWarn(digest)
		return nil
	}
	target := filepath.Join(s.dir, digest)
	if err := s.unlink(target); err != nil && !errors.Is(err, os.ErrNotExist) {
		if s.shouldWarnReclaim(digest, err.Error()) {
			s.log().Warn("failed to remove unreferenced artifact file; deferred for retry", "sha256", digest, "path", target, "error", err)
		} else {
			s.log().Debug("deferred artifact file removal still failing", "sha256", digest, "path", target, "error", err)
		}
		return err
	}
	if _, err := conn.ExecContext(ctx, `DELETE FROM artifact_pending_deletes WHERE sha256=?`, digest); err != nil {
		s.log().Warn("failed to remove reclaimed pending delete record", "sha256", digest, "error", err)
		return err
	}
	s.clearReclaimWarn(digest)
	return nil
}

// CleanupTempFiles removes orphaned .tmp-* staging files under <dataDir>/artifacts
// while preserving any temporary files currently tracked by active in-flight uploads.
func (s *Service) CleanupTempFiles(ctx context.Context) error {
	if ctx == nil {
		ctx = context.Background()
	}
	entries, err := os.ReadDir(s.dir)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	var errs []error
	for _, entry := range entries {
		if err := ctx.Err(); err != nil {
			errs = append(errs, err)
			break
		}
		if entry.IsDir() || !strings.HasPrefix(entry.Name(), ".tmp-") {
			continue
		}
		path := filepath.Join(s.dir, entry.Name())
		if s.isActiveTemp(path) {
			continue
		}
		if err := s.unlink(path); err != nil && !errors.Is(err, os.ErrNotExist) {
			s.log().Warn("failed to remove stale temporary artifact file", "path", path, "error", err)
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

// Cleanup reclaims both deferred unreferenced artifact files and orphaned staging temp files.
func (s *Service) Cleanup(ctx context.Context) error {
	return errors.Join(s.ReclaimPendingDeletes(ctx), s.CleanupTempFiles(ctx))
}
