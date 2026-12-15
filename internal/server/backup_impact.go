package server

import (
	"context"
	"database/sql"
	"encoding/json"
	"slices"
	"time"

	"github.com/google/uuid"
)

type serverBackupImpact struct {
	Dependencies []restoreDependency `json:"restore_dependencies"`
	Restores     int                 `json:"restores"`
	Unretrieved  int                 `json:"unretrieved"`
	Retained     int                 `json:"retained_backups"`
	Plans        []string            `json:"plan_ids"`
	Claims       []serverClaim       `json:"claims"`
}

type restoreDependency struct {
	TemplateID string `json:"template_id"`
	Version    int64  `json:"version"`
}

type serverClaim struct {
	ID       string `json:"operation_id"`
	Workload string `json:"workload_id"`
	Reason   string `json:"reason"`
}

func serverBackups(ctx context.Context, tx *sql.Tx, id string) (serverBackupImpact, string, error) {
	impact := serverBackupImpact{Claims: []serverClaim{}, Plans: []string{}}
	var claims, plans, proof, dependencies string
	err := tx.QueryRowContext(ctx, `SELECT
 (SELECT json_group_array(json_object('template_id',template_id,'version',version) ORDER BY template_id,version) FROM (SELECT DISTINCT template_id,version FROM workload_backups WHERE server_id=?1 AND status!='deleted')),
 (SELECT count(*) FROM backup_restores r JOIN workloads w ON w.id=r.workload_id WHERE w.server_id=?1),
 (SELECT count(*) FROM backup_claims c WHERE c.server_id=?1 AND c.exporting=1 AND NOT EXISTS(SELECT 1 FROM workload_backups b WHERE b.attempt_id=c.operation_id AND b.status='available')),
 (SELECT count(*) FROM workload_backups WHERE server_id=?1 AND status!='deleted'),
 (SELECT json_group_array(json_object('operation_id',operation_id,'workload_id',workload_id,'reason',reason) ORDER BY operation_id) FROM backup_claims WHERE server_id=?1),
 (SELECT json_group_array(id ORDER BY id) FROM backup_plans WHERE deleted_at IS NULL AND id IN (SELECT plan_id FROM backup_members m JOIN workloads w ON w.id=m.workload_id WHERE w.server_id=?1)),
 json_array(
 (SELECT json_group_array(json_array(id,revision,status) ORDER BY id) FROM workload_backups WHERE server_id=?1 AND status!='deleted'),
 (SELECT json_group_array(json_array(operation_id,evidence) ORDER BY operation_id) FROM backup_claims WHERE server_id=?1),
 (SELECT json_group_array(json_array(r.id,r.phase,r.revision) ORDER BY r.id) FROM backup_restores r JOIN workloads w ON w.id=r.workload_id WHERE w.server_id=?1),
 (SELECT json_group_array(json_array(p.id,p.revision) ORDER BY p.id) FROM backup_plans p WHERE p.deleted_at IS NULL AND p.id IN (SELECT plan_id FROM backup_members m JOIN workloads w ON w.id=m.workload_id WHERE w.server_id=?1)))`, id).Scan(&dependencies, &impact.Restores, &impact.Unretrieved, &impact.Retained, &claims, &plans, &proof)
	if err == nil {
		err = json.Unmarshal([]byte(dependencies), &impact.Dependencies)
	}
	if err == nil {
		err = json.Unmarshal([]byte(claims), &impact.Claims)
	}
	if err == nil {
		err = json.Unmarshal([]byte(plans), &impact.Plans)
	}
	return impact, proof, err
}

// The records-only path never opens an SSH session. Preserve local results
// and record precisely which operation can no longer be reconciled.
func abandonBackups(ctx context.Context, tx *sql.Tx, server, op string) error {
	var raw string
	if err := tx.QueryRowContext(ctx, "SELECT scope_json FROM server_deletions WHERE server_id=? AND id=? AND records_only=1 AND status='running'", server, op).Scan(&raw); err != nil {
		return err
	}
	var preview DeletePreview
	if err := json.Unmarshal([]byte(raw), &preview); err != nil {
		return err
	}
	claims := preview.Backups.Claims
	current, _, err := serverBackups(ctx, tx, server)
	if err != nil {
		return err
	}
	if preview.ID != server || !slices.Equal(claims, current.Claims) {
		return deletionBusy()
	}
	stamp := time.Now().UTC().Format(time.RFC3339Nano)
	for _, claim := range claims {
		// Journal only committed deletions. The scheduler transfers this
		// durable record to the independent library even after restart.
		if _, err = tx.ExecContext(ctx, "INSERT INTO backup_abandonments(operation_id,workload_id,server_id) VALUES(?,?,?)", claim.ID, claim.Workload, server); err != nil {
			return err
		}
		_, err := tx.ExecContext(ctx, `UPDATE backup_attempts SET stage=CASE WHEN stage='indexed' THEN 'acknowledged' ELSE 'failed' END,reason='server_destroyed',updated_at=? WHERE id=?`, stamp, claim.ID)
		if err != nil {
			return err
		}
		if _, err = tx.ExecContext(ctx, `INSERT INTO backup_events(operation_id,sequence,backup_id,kind,reason,created_at) VALUES(?,1,coalesce((SELECT id FROM workload_backups WHERE attempt_id=?),''),'server_destroyed',?,?)`, uuid.NewString(), claim.ID, claim.ID, stamp); err != nil {
			return err
		}
	}
	_, err = tx.ExecContext(ctx, "DELETE FROM backup_claims WHERE server_id=?", server)
	return err
}
