package backup

import (
	"context"
	"database/sql"
	"encoding/json"
)

// PauseRestoredPlans revokes snapshot-era automation before a restored
// platform can connect to a machine. Re-enabling requires a fresh preview.
func PauseRestoredPlans(ctx context.Context, db *sql.DB) error {
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	rows, err := tx.QueryContext(ctx, "SELECT plan_json FROM backup_plans WHERE deleted_at IS NULL")
	if err != nil {
		return err
	}
	defer rows.Close()
	var plans []Plan
	for rows.Next() {
		var raw string
		var p Plan
		if err = rows.Scan(&raw); err != nil {
			return err
		}
		if err = json.Unmarshal([]byte(raw), &p); err != nil {
			return err
		}
		plans = append(plans, p)
	}
	if err = rows.Err(); err != nil {
		return err
	}
	for _, p := range plans {
		changed := p.Enabled
		for _, m := range p.members() {
			changed = changed || m.Approved != "" || m.Reason != "plan_scope_changed"
		}
		if !changed {
			continue
		}
		p.Enabled = false
		p.Revision++
		for _, m := range p.members() {
			m.Approved = ""
			m.Reason = "plan_scope_changed"
			if _, err = tx.ExecContext(ctx, "UPDATE backup_members SET member_json=? WHERE plan_id=? AND member_id=?", jsonText(m), p.ID, m.ID); err != nil {
				return err
			}
		}
		if _, err = tx.ExecContext(ctx, "UPDATE backup_plans SET enabled=0,revision=?,plan_json=?,next_at='' WHERE id=?", p.Revision, jsonText(p), p.ID); err != nil {
			return err
		}
	}
	_, err = tx.ExecContext(ctx, `UPDATE backup_batches SET cancelled=1 WHERE status IN ('queued','running','needs_review');
 UPDATE backup_notifications SET status='failed',reason='platform_restored' WHERE status='pending'`)
	if err != nil {
		return err
	}
	return tx.Commit()
}
