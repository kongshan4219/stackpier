package store

import (
	"context"
	"database/sql"
)

// VolumeDeploySources returns committed deploy task IDs for the workload's
// current Compose binding. A bound first deploy has no prior sources; a
// missing workload or mismatched binding returns sql.ErrNoRows instead.
func VolumeDeploySources(ctx context.Context, db *sql.DB, workloadID, endpoint, engineID string) ([]string, error) {
	return volumeSourceIDs(ctx, db, workloadID, endpoint, engineID, `SELECT task_id FROM compose_volume_deploy_sources
		WHERE workload_id=? AND server_id=? AND endpoint=? AND engine_id=? ORDER BY task_id`)
}

// VolumeContainerIDs never bootstraps IDs from labels or mount history. Old
// deployments without a post-action sample have no pinned containers.
func VolumeContainerIDs(ctx context.Context, db *sql.DB, workloadID, endpoint, engineID string) ([]string, error) {
	return volumeSourceIDs(ctx, db, workloadID, endpoint, engineID, `SELECT container_id FROM compose_deployed_containers
		WHERE workload_id=? AND server_id=? AND endpoint=? AND engine_id=? ORDER BY container_id`)
}

func volumeSourceIDs(ctx context.Context, db *sql.DB, workloadID, endpoint, engineID, query string) ([]string, error) {
	var ids []string
	err := volumeTransaction(ctx, db, func(tx *sql.Tx) error {
		var serverID string
		err := tx.QueryRowContext(ctx, `SELECT server_id FROM workloads
			WHERE id=? AND type='docker_compose' AND (remote_touched=1 OR deployed_revision>0)
			AND compose_endpoint=? AND compose_endpoint<>'' AND compose_engine_id=? AND compose_engine_id<>''`,
			workloadID, endpoint, engineID).Scan(&serverID)
		if err != nil {
			return err
		}
		rows, err := tx.QueryContext(ctx, query, workloadID, serverID, endpoint, engineID)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var id string
			if err := rows.Scan(&id); err != nil {
				return err
			}
			ids = append(ids, id)
		}
		return rows.Err()
	})
	if err != nil {
		return nil, err
	}
	return ids, nil
}

func ListDockerVolumes(ctx context.Context, db *sql.DB, serverID string) ([]DockerVolume, error) {
	return readDockerVolumes(ctx, db, serverID, nil)
}

// GetDockerVolume requires the persisted ID (not an Engine volume name).
func GetDockerVolume(ctx context.Context, db *sql.DB, serverID, volumeID string) (DockerVolume, error) {
	vs, err := readDockerVolumes(ctx, db, serverID, &volumeID)
	if err != nil {
		return DockerVolume{}, err
	}
	if len(vs) == 0 {
		return DockerVolume{}, sql.ErrNoRows
	}
	return vs[0], nil
}

func readDockerVolumes(ctx context.Context, db *sql.DB, serverID string, volumeID *string) ([]DockerVolume, error) {
	scope := ` WHERE v.server_id=?`
	args := []any{serverID}
	if volumeID != nil {
		scope += ` AND v.id=?`
		args = append(args, *volumeID)
	}
	volumes := make([]DockerVolume, 0)
	// Two queries in one SQLite snapshot. A shared volume with many
	// mount locations does not repeatedly fetch role or delete history.
	err := volumeTransaction(ctx, db, func(tx *sql.Tx) error {
		rows, err := tx.QueryContext(ctx, `
			SELECT v.id,v.server_id,v.endpoint,v.engine_id,v.name,v.state,v.state_at,
			       v.first_seen_at,v.last_seen_at,v.last_checked_at,v.last_checked_state,
			       managed.role IS NOT NULL,external.role IS NOT NULL,
			       coalesce(d.result,''),coalesce(d.recorded_at,'')
			FROM docker_volumes v
			LEFT JOIN docker_volume_roles managed
			  ON (managed.server_id,managed.endpoint,managed.engine_id,managed.name,managed.role)
			     = (v.server_id,v.endpoint,v.engine_id,v.name,'managed')
			LEFT JOIN docker_volume_roles external
			  ON (external.server_id,external.endpoint,external.engine_id,external.name,external.role)
			     = (v.server_id,v.endpoint,v.engine_id,v.name,'external')
			LEFT JOIN docker_volume_delete_results d ON d.id=(
			    SELECT id FROM docker_volume_delete_results WHERE volume_id=v.id
			    ORDER BY recorded_at DESC,id DESC LIMIT 1
			)`+scope+` ORDER BY v.endpoint,v.engine_id,v.name`, args...)
		if err != nil {
			return err
		}
		defer rows.Close()
		indexes := make(map[string]int)
		for rows.Next() {
			var v DockerVolume
			if err := rows.Scan(&v.ID, &v.ServerID, &v.Endpoint, &v.EngineID, &v.Name, &v.State, &v.StateAt, &v.FirstSeenAt, &v.LastSeenAt, &v.LastCheckedAt, &v.LastCheckedState, &v.Managed, &v.External, &v.LastDeleteResult, &v.LastDeleteAt); err != nil {
				return err
			}
			v.Managed = v.Managed && !v.External
			indexes[v.ID] = len(volumes)
			v.Mounts = []DockerVolumeMount{}
			volumes = append(volumes, v)
		}
		if err := rows.Err(); err != nil {
			return err
		}
		if len(volumes) == 0 {
			return nil
		}
		mounts, err := tx.QueryContext(ctx, `
			SELECT v.id,v.name,m.workload_id,m.workload_slug,m.workload_name,m.project_name,
			       m.container_id,m.destination,m.read_only,m.first_seen_at,m.last_seen_at,
			       coalesce(m.last_seen_at=s.scanned_at AND m.last_seen_at>v.last_no_refs_at,0)
			FROM docker_volumes v JOIN docker_volume_mounts m ON m.volume_id=v.id
			LEFT JOIN workloads w ON w.id=m.workload_id AND w.server_id=v.server_id
			    AND w.compose_endpoint=v.endpoint AND w.compose_engine_id=v.engine_id
			LEFT JOIN docker_volume_mount_scans s ON s.workload_id=w.id
			    AND s.endpoint=v.endpoint AND s.engine_id=v.engine_id`+scope+`
			ORDER BY v.id,m.workload_id,m.project_name,m.container_id,m.destination,m.read_only`, args...)
		if err != nil {
			return err
		}
		defer mounts.Close()
		for mounts.Next() {
			var id string
			var m DockerVolumeMount
			if err := mounts.Scan(&id, &m.Name, &m.WorkloadID, &m.WorkloadSlug, &m.WorkloadName, &m.ProjectName, &m.ContainerID, &m.Destination, &m.ReadOnly, &m.FirstSeenAt, &m.LastSeenAt, &m.Current); err != nil {
				return err
			}
			idx := indexes[id]
			volumes[idx].Mounts = append(volumes[idx].Mounts, m)
		}
		return mounts.Err()
	})
	if err != nil {
		return nil, err
	}
	return volumes, nil
}
