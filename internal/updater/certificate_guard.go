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
	schema       int
	used         bool
	syncUsed     bool
	backupV2Used bool
	keyID        string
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
			if err = db.QueryRowContext(ctx, "SELECT key_id FROM certificate_settings WHERE id=1").Scan(&state.keyID); err != nil {
				return err
			}
		}
		if schema >= 8 {
			if err = db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM certificate_sync_targets)
 OR EXISTS(SELECT 1 FROM certificate_sync_pending)
 OR EXISTS(SELECT 1 FROM certificate_sync_tasks)
 OR EXISTS(SELECT 1 FROM certificate_sync_requests)`).Scan(&state.syncUsed); err != nil {
				return err
			}
		}
		if schema >= 9 {
			if err = db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM backup_template_configs)
 OR EXISTS(SELECT 1 FROM backup_template_approvals)
 OR EXISTS(SELECT 1 FROM backup_system_state WHERE id=1 AND switched_at<>'')`).Scan(&state.backupV2Used); err != nil {
				return err
			}
		}
		return nil
	})
	return state, err
}

func (current certificateState) permits(target certificateState) bool {
	if current.used && (target.schema < 7 || target.keyID == "") {
		return false
	}
	if current.syncUsed && target.schema < 8 {
		return false
	}
	if current.backupV2Used && target.schema < 9 {
		return false
	}
	return current.keyID == "" || target.keyID == "" || current.keyID == target.keyID
}
