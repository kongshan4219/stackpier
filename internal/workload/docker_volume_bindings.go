package workload

import (
	"context"
	"database/sql"

	"github.com/kongshan4219/stackpier/internal/workload/driver"
)

// Read the same successful sample as the container receipt. A refresh, an
// older deployment, or a named declaration (even a generated-looking name)
// cannot explain an undeclared mount on this control action.
func (o *Operations) controlVolumeMounts(ctx context.Context, w Workload, ref driver.WorkloadRef) ([]driver.VolumeMount, error) {
	if w.DeployedRevision == 0 || ref.ComposeEngine == nil {
		return nil, nil
	}
	rows, err := o.workloads.db.QueryContext(ctx, `SELECT m.container_id,m.name,m.destination,m.read_only
		FROM compose_deployed_mounts m JOIN compose_deployed_containers c USING(workload_id,server_id,endpoint,engine_id,container_id)
		JOIN workloads w ON w.id=c.workload_id AND w.server_id=c.server_id AND w.compose_endpoint=c.endpoint AND w.compose_engine_id=c.engine_id
		JOIN compose_volume_attempts a ON a.workload_id=c.workload_id AND a.attempt_id=c.sample_task_id AND a.endpoint=c.endpoint AND a.engine_id=c.engine_id AND a.revision=w.deployed_revision AND a.confirmed=1
		WHERE w.id=? AND w.server_id=? AND c.endpoint=? AND c.engine_id=? AND w.deployed_revision=?
		AND NOT EXISTS (SELECT 1 FROM compose_volume_items i WHERE i.workload_id=c.workload_id AND i.attempt_id=c.sample_task_id AND i.actual_name=m.name)`, w.ID, w.ServerID, ref.ComposeEngine.Endpoint, ref.ComposeEngine.ID, w.DeployedRevision)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var mounts []driver.VolumeMount
	for rows.Next() {
		var m driver.VolumeMount
		if err := rows.Scan(&m.ContainerID, &m.Name, &m.Destination, &m.ReadOnly); err != nil {
			return nil, err
		}
		mounts = append(mounts, m)
	}
	return mounts, rows.Err()
}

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
