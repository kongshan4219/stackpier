package updater

import (
	"context"
	"database/sql"
	"path/filepath"

	"github.com/kongshan4219/stackpier/internal/certificate/material"
	"github.com/kongshan4219/stackpier/internal/store"
)

const CertificateSnapshotInvalid = "certificate_snapshot_invalid"

type certificateState struct {
	schema int
	used   bool
	keyID  string
}

func inspectCertificates(data, dbFile string, live bool) (certificateState, error) {
	var state certificateState
	ctx := context.Background()
	err := store.Inspect(ctx, filepath.Join(data, dbFile), func(db *sql.DB, schema int) error {
		state.schema = schema
		var err error
		verify := material.Verify
		if live {
			verify = material.VerifyCurrent
		}
		state.used, err = verify(ctx, db, data)
		if err != nil {
			return err
		}
		if schema >= 7 {
			return db.QueryRowContext(ctx, "SELECT key_id FROM certificate_settings WHERE id=1").Scan(&state.keyID)
		}
		return nil
	})
	return state, err
}

func (current certificateState) permits(target certificateState) bool {
	if current.used && (target.schema < 7 || target.keyID == "") {
		return false
	}
	return current.keyID == "" || target.keyID == "" || current.keyID == target.keyID
}
