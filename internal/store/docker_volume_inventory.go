package store

import (
	"context"
	"database/sql"
	"errors"
	"strings"
	"time"

	"github.com/google/uuid"
)

const (
	VolumeStateInUse   = "in_use"
	VolumeStateUnused  = "unused"
	VolumeStateAbsent  = "absent"
	VolumeStateUnknown = "unknown"

	VolumeDeleteDeleted = "deleted"
	VolumeDeleteInUse   = "in_use"
	VolumeDeleteAbsent  = "absent"
	VolumeDeleteUnknown = "unknown"
	VolumeDeleteFailed  = "failed"
)

// VolumeMount contains only the Type=volume portion of an actual, verified
// project container Mount. No inspect payload, bind sources or environment.
type VolumeMount struct {
	ContainerID string `json:"container_id"`
	Name        string `json:"name"`
	Destination string `json:"destination"`
	ReadOnly    bool   `json:"read_only"`
}

type DockerVolumeMount struct {
	VolumeMount
	WorkloadID   string `json:"workload_id"`
	WorkloadSlug string `json:"workload_slug"`
	WorkloadName string `json:"workload_name"`
	ProjectName  string `json:"project_name"`
	FirstSeenAt  string `json:"first_seen_at"`
	LastSeenAt   string `json:"last_seen_at"`
	Current      bool   `json:"current"`
}

// DockerVolume identifies a name on a particular server and Engine, not a
// Docker volume instance. Managed is effective eligibility: External vetoes it.
type DockerVolume struct {
	ID               string              `json:"id"`
	ServerID         string              `json:"server_id"`
	Endpoint         string              `json:"endpoint"`
	EngineID         string              `json:"engine_id"`
	Name             string              `json:"name"`
	State            string              `json:"state"`
	StateAt          string              `json:"state_at"`
	Managed          bool                `json:"managed"`
	External         bool                `json:"external"`
	FirstSeenAt      string              `json:"first_seen_at"`
	LastSeenAt       string              `json:"last_seen_at"`
	LastCheckedAt    string              `json:"last_checked_at,omitempty"`
	LastCheckedState string              `json:"last_checked_state,omitempty"`
	LastDeleteResult string              `json:"last_delete_result,omitempty"`
	LastDeleteAt     string              `json:"last_delete_at,omitempty"`
	Mounts           []DockerVolumeMount `json:"mounts"`
}

// One offset and fixed subsecond precision make SQLite's BINARY text order
// exactly chronological, including concurrent observations within one second.
var inventoryZone = time.FixedZone("+08:00", 8*60*60)

func volumeTime(at string) (string, error) {
	t, err := time.Parse(time.RFC3339Nano, at)
	if err != nil {
		return "", errors.New("invalid volume observation time")
	}
	return t.In(inventoryZone).Format("2006-01-02T15:04:05.000000000Z07:00"), nil
}

func volumeTransaction(ctx context.Context, db *sql.DB, f func(*sql.Tx) error) error {
	if db == nil {
		return errors.New("missing volume database")
	}
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := f(tx); err != nil {
		return err
	}
	return tx.Commit()
}

// VolumeProject is the scope copied before an Engine observation. Never
// re-home a delayed sample on the workload's current server/daemon.
type VolumeProject struct{ WorkloadID, ServerID, Endpoint, EngineID string }

// RecordDeployedVolumeSampleTx validates the original observation scope and
// writes both attachments and the IDs (including containers without mounts).
// The deferred FK requires the publishing task's success receipt at commit.
func RecordDeployedVolumeSampleTx(ctx context.Context, tx *sql.Tx, p VolumeProject, taskID string, ids []string, mounts []VolumeMount, at string) error {
	if err := RecordVolumeMountsTx(ctx, tx, p, mounts, at); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM compose_deployed_containers WHERE workload_id=? AND server_id=? AND endpoint=? AND engine_id=?`, p.WorkloadID, p.ServerID, p.Endpoint, p.EngineID); err != nil {
		return err
	}
	for _, id := range ids {
		if _, err := tx.ExecContext(ctx, `INSERT INTO compose_deployed_containers(workload_id,server_id,endpoint,engine_id,container_id,sample_task_id) VALUES(?,?,?,?,?,?)`, p.WorkloadID, p.ServerID, p.Endpoint, p.EngineID, id, taskID); err != nil {
			return err
		}
	}
	for _, m := range mounts {
		if _, err := tx.ExecContext(ctx, `INSERT INTO compose_deployed_mounts(workload_id,server_id,endpoint,engine_id,container_id,destination,name,read_only) VALUES(?,?,?,?,?,?,?,?)`, p.WorkloadID, p.ServerID, p.Endpoint, p.EngineID, m.ContainerID, m.Destination, m.Name, m.ReadOnly); err != nil {
			return err
		}
	}
	return nil
}

// RecordVolumeMounts records a complete, successful project snapshot. An
// empty result ends this project's current uses; it is not a whole-Engine
// assertion that any particular volume has no references.
func RecordVolumeMounts(ctx context.Context, db *sql.DB, p VolumeProject, mounts []VolumeMount, at string) error {
	return volumeTransaction(ctx, db, func(tx *sql.Tx) error { return RecordVolumeMountsTx(ctx, tx, p, mounts, at) })
}

// RecordVolumeMountsTx also works inside the successful deploy/remove task
// transaction. The caller verifies the observed binding and project before
// passing mount facts. A draft, non-Compose or unbound row returns ErrNoRows.
func RecordVolumeMountsTx(ctx context.Context, tx *sql.Tx, p VolumeProject, mounts []VolumeMount, at string) error {
	if tx == nil {
		return errors.New("missing volume transaction")
	}
	at, err := volumeTime(at)
	if err != nil {
		return err
	}
	for _, m := range mounts {
		if strings.TrimSpace(m.ContainerID) == "" || strings.TrimSpace(m.Name) == "" || strings.TrimSpace(m.Destination) == "" {
			return errors.New("incomplete volume mount")
		}
	}
	workloadID, server, endpoint, engine := p.WorkloadID, p.ServerID, p.Endpoint, p.EngineID
	var slug, workloadName string
	err = tx.QueryRowContext(ctx, `
		SELECT slug,name FROM workloads WHERE id=? AND type='docker_compose' AND deployed_revision>0
		  AND server_id=? AND compose_endpoint=? AND compose_engine_id=? AND compose_endpoint<>'' AND compose_engine_id<>''`, workloadID, server, endpoint, engine).
		Scan(&slug, &workloadName)
	if err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `
		INSERT INTO docker_volume_mount_scans(workload_id,endpoint,engine_id,scanned_at) VALUES (?,?,?,?)
		ON CONFLICT(workload_id,endpoint,engine_id) DO UPDATE SET scanned_at=max(scanned_at,excluded.scanned_at)`,
		workloadID, endpoint, engine, at); err != nil {
		return err
	}
	ids := make(map[string]string)
	for _, m := range mounts {
		id, ok := ids[m.Name]
		if !ok {
			err = tx.QueryRowContext(ctx, `
				INSERT INTO docker_volumes(id,server_id,endpoint,engine_id,name,first_seen_at,last_seen_at,state,state_at)
				VALUES(?,?,?,?,?,?,?,'in_use',?)
				ON CONFLICT(server_id,endpoint,engine_id,name) DO UPDATE SET
				    first_seen_at=min(first_seen_at,excluded.first_seen_at),
				    last_seen_at=max(last_seen_at,excluded.last_seen_at),
				    state=CASE WHEN excluded.state_at>state_at THEN 'in_use' ELSE state END,
				    state_at=max(state_at,excluded.state_at)
				RETURNING id`, uuid.NewString(), server, endpoint, engine, m.Name, at, at, at).Scan(&id)
			if err != nil {
				return err
			}
			ids[m.Name] = id
		}
		_, err := tx.ExecContext(ctx, `
			INSERT INTO docker_volume_mounts(volume_id,workload_id,workload_slug,workload_name,project_name,
			    container_id,destination,read_only,first_seen_at,last_seen_at) VALUES(?,?,?,?,?,?,?,?,?,?)
			ON CONFLICT(volume_id,workload_id,project_name,container_id,destination,read_only) DO UPDATE SET
			    workload_name=CASE WHEN excluded.last_seen_at>=last_seen_at THEN excluded.workload_name ELSE workload_name END,
			    first_seen_at=min(first_seen_at,excluded.first_seen_at),
			    last_seen_at=max(last_seen_at,excluded.last_seen_at)`,
			id, workloadID, slug, workloadName, "stackpier-"+slug, m.ContainerID, m.Destination, m.ReadOnly, at, at)
		if err != nil {
			return err
		}
	}
	return nil
}

// SetVolumeState takes the scan's start time, not its completion time. A
// delayed result cannot roll back the state watermark. Unknown never erases
// the last successful check. At equal times prefer a complete over a failed
// check; do not let an ambiguous tie replace an already complete check.
func SetVolumeState(ctx context.Context, db *sql.DB, serverID, volumeID, state, at string) error {
	stamp, err := volumeTime(at)
	if err != nil {
		return err
	}
	return volumeTransaction(ctx, db, func(tx *sql.Tx) error { return setVolumeState(ctx, tx, serverID, volumeID, state, stamp) })
}

func setVolumeState(ctx context.Context, tx *sql.Tx, serverID, volumeID, state, at string) error {
	switch state {
	case VolumeStateInUse, VolumeStateUnused, VolumeStateAbsent, VolumeStateUnknown:
	default:
		return errors.New("invalid volume state")
	}
	r, err := tx.ExecContext(ctx, `
		UPDATE docker_volumes SET
		    state=CASE WHEN :at>state_at OR (:at=state_at AND :at>last_checked_at) THEN :state ELSE state END,
		    state_at=max(:at,state_at),
		    last_checked_state=CASE WHEN :state<>'unknown' AND :at>last_checked_at THEN :state ELSE last_checked_state END,
		    last_checked_at=CASE WHEN :state<>'unknown' THEN max(:at,last_checked_at) ELSE last_checked_at END,
		    last_no_refs_at=CASE WHEN :state IN ('unused','absent') THEN max(:at,last_no_refs_at) ELSE last_no_refs_at END
		WHERE server_id=:server AND id=:volume`,
		sql.Named("state", state), sql.Named("at", at), sql.Named("server", serverID), sql.Named("volume", volumeID))
	if err != nil {
		return err
	}
	return expectOne(r, sql.ErrNoRows)
}

// RecordVolumeDeleteResult atomically appends one bounded outcome and updates
// the observation using the normal ordering guard. Ordinary scans never write
// deletion receipts. No free-form Engine error/inspect data is persisted.
func RecordVolumeDeleteResult(ctx context.Context, db *sql.DB, serverID, volumeID, state, result, at string) error {
	switch result {
	case VolumeDeleteDeleted, VolumeDeleteAbsent:
		if state != VolumeStateAbsent {
			return errors.New("absent volume result requires absent state")
		}
	case VolumeDeleteInUse:
		if state != VolumeStateInUse {
			return errors.New("in-use volume result requires in_use state")
		}
	case VolumeDeleteUnknown, VolumeDeleteFailed:
		if state != VolumeStateUnknown {
			return errors.New("unverified delete requires unknown state")
		}
	default:
		return errors.New("invalid volume delete result")
	}
	at, err := volumeTime(at)
	if err != nil {
		return err
	}
	return volumeTransaction(ctx, db, func(tx *sql.Tx) error {
		if err := setVolumeState(ctx, tx, serverID, volumeID, state, at); err != nil {
			return err
		}
		_, err := tx.ExecContext(ctx, `INSERT INTO docker_volume_delete_results(volume_id,result,recorded_at) VALUES(?,?,?)`, volumeID, result, at)
		return err
	})
}
