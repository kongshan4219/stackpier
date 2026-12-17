package material

import (
	"context"
	"database/sql"
	"maps"

	"github.com/google/uuid"
)

// SyncBundle holds a validated, immutable certificate version ready for remote
// synchronization. Private key material lives only in memory for the duration
// of the transfer.
type SyncBundle struct {
	CertificateID string
	VersionID     string
	DirectoryName string
	ManagerID     string
	Files         map[string][]byte
	Hashes        map[string]string
}

// ManagerID returns the stable management instance identifier bound to the
// local certificate vault key.
func (s *Store) ManagerID() (string, error) {
	if _, err := s.key(); err != nil {
		return "", err
	}
	return s.keyID, nil
}

// ExportForSync verifies the local published directory and version integrity,
// decrypts the protected history version in memory, validates the certificate
// chain and key pairing, and returns the exact four files and their SHA-256 digests.
func (s *Store) ExportForSync(ctx context.Context, certID, versionID string) (SyncBundle, error) {
	if !validID(certID) || !validID(versionID) {
		return SyncBundle{}, ErrInvalid
	}
	if _, err := s.key(); err != nil {
		return SyncBundle{}, err
	}
	c, err := s.resource(ctx, certID)
	if err != nil {
		return SyncBundle{}, err
	}
	if c.current != versionID {
		return SyncBundle{}, ErrConflict
	}
	state, _, err := s.Inspect(ctx, certID, c.directory)
	if err != nil || state != "consistent" {
		return SyncBundle{}, ErrInvalid
	}
	r, err := s.version(ctx, certID, versionID)
	if err != nil {
		return SyncBundle{}, err
	}
	in, err := s.decrypt(certID, r)
	if err != nil {
		return SyncBundle{}, err
	}
	v, f, err := s.validate(in, r.Domains)
	if err != nil || v.Digest != r.Digest {
		return SyncBundle{}, ErrInvalid
	}
	hashes := make(map[string]string, 4)
	outFiles := make(map[string][]byte, 4)
	for _, name := range []string{fullName, keyName, leafName, chainName} {
		data, ok := f[name]
		if !ok {
			return SyncBundle{}, ErrInvalid
		}
		sum := digest(data)
		if want, ok := r.Public.Hashes[name]; !ok || want != sum {
			return SyncBundle{}, ErrInvalid
		}
		hashes[name] = sum
		outFiles[name] = append([]byte(nil), data...)
	}
	return SyncBundle{
		CertificateID: certID,
		VersionID:     versionID,
		DirectoryName: c.directory,
		ManagerID:     s.keyID,
		Files:         outFiles,
		Hashes:        hashes,
	}, nil
}

// VersionHashes returns the recorded public file SHA-256 digests for a version
// without decrypting its private key. Used for read-only remote reconciliation.
func (s *Store) VersionHashes(ctx context.Context, certID, versionID string) (map[string]string, error) {
	if !validID(certID) || !validID(versionID) {
		return nil, ErrInvalid
	}
	r, err := s.version(ctx, certID, versionID)
	if err != nil {
		return nil, err
	}
	out := make(map[string]string, len(r.Public.Hashes))
	maps.Copy(out, r.Public.Hashes)
	return out, nil
}

// recordPublicationTx durably records a committed local publication and fans
// out transactional pending sync intents for enabled, unfrozen targets.
func recordPublicationTx(ctx context.Context, tx *sql.Tx, certID, versionID, operationID, now string) (bool, error) {
	if certID == "" || versionID == "" || operationID == "" {
		return false, nil
	}
	var exists bool
	if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM sqlite_schema WHERE name='certificate_publications')`).Scan(&exists); err != nil {
		return false, err
	}
	if !exists {
		return false, nil
	}
	pubID := uuid.NewString()
	res, err := tx.ExecContext(ctx, `
		INSERT INTO certificate_publications(id, certificate_id, version_id, operation_id, created_at)
		VALUES(?, ?, ?, ?, ?)
		ON CONFLICT(operation_id) DO NOTHING`,
		pubID, certID, versionID, operationID, now,
	)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	if err != nil || n == 0 {
		return false, err
	}
	var seq int64
	if err := tx.QueryRowContext(ctx, `SELECT seq, id FROM certificate_publications WHERE operation_id=?`, operationID).Scan(&seq, &pubID); err != nil {
		return false, err
	}
	if _, err := tx.ExecContext(ctx, `
		INSERT INTO certificate_sync_pending(target_id, certificate_id, publication_id, publication_seq, version_id, target_revision, created_at, updated_at)
		SELECT id, certificate_id, ?, ?, ?, revision, ?, ?
		FROM certificate_sync_targets
		WHERE certificate_id=? AND auto_sync=1 AND frozen=0 AND needs_review=0
		ON CONFLICT(target_id) DO UPDATE SET
			publication_id=excluded.publication_id,
			publication_seq=excluded.publication_seq,
			version_id=excluded.version_id,
			target_revision=excluded.target_revision,
			updated_at=excluded.updated_at
		WHERE excluded.publication_seq > certificate_sync_pending.publication_seq`,
		pubID, seq, versionID, now, now, certID,
	); err != nil {
		return false, err
	}
	return true, nil
}
