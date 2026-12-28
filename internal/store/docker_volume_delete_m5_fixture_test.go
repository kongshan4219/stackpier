package store

// Historical receipt fixture only; no deletion writer in the shipped server.
import (
	"context"
	"database/sql"
	"errors"
)

const (
	VolumeDeleteDeleted = "deleted"
	VolumeDeleteInUse   = "in_use"
	VolumeDeleteAbsent  = "absent"
	VolumeDeleteUnknown = "unknown"
	VolumeDeleteFailed  = "failed"
)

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
