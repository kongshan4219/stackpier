package workload

import (
	"context"
	"database/sql"

	"github.com/kongshan4219/stackpier/internal/workload/driver"
)

// This is the last successful resolved model, not a union across attempts or
// a substitute for actually observing the containers. A failed transaction
// leaves the old revision and all of its bindings intact.
func replacePublishedVolumeBindings(ctx context.Context, tx *sql.Tx, id string, engine driver.ComposeEngine, revision int, bindings []driver.ComposeVolumeBinding) error {
	if _, err := tx.ExecContext(ctx, `DELETE FROM compose_deployed_volume_bindings WHERE workload_id=?`, id); err != nil {
		return err
	}
	for _, b := range bindings {
		if _, err := tx.ExecContext(ctx, `INSERT INTO compose_deployed_volume_bindings(workload_id,endpoint,engine_id,revision,service,target,name,read_only) VALUES(?,?,?,?,?,?,?,?)`, id, engine.Endpoint, engine.ID, revision, b.Service, b.Target, b.ActualName, b.ReadOnly); err != nil {
			return err
		}
	}
	return nil
}

func (o *Operations) publishedVolumeBindings(ctx context.Context, id string, engine driver.ComposeEngine, revision int) ([]driver.ComposeVolumeBinding, error) {
	rows, err := o.workloads.db.QueryContext(ctx, `SELECT b.service,b.target,b.name,b.read_only FROM compose_deployed_volume_bindings b JOIN workloads w ON w.id=b.workload_id AND w.compose_endpoint=b.endpoint AND w.compose_engine_id=b.engine_id AND w.deployed_revision=b.revision WHERE b.workload_id=? AND b.endpoint=? AND b.engine_id=? AND b.revision=?`, id, engine.Endpoint, engine.ID, revision)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var bindings []driver.ComposeVolumeBinding
	for rows.Next() {
		var b driver.ComposeVolumeBinding
		if err := rows.Scan(&b.Service, &b.Target, &b.ActualName, &b.ReadOnly); err != nil {
			return nil, err
		}
		bindings = append(bindings, b)
	}
	return bindings, rows.Err()
}
