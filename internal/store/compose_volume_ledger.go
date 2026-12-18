package store

import (
	"cmp"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
)

// ComposeVolumeLedger records evidence for one workload on one bound daemon.
// Keep this object from Prepare through Confirm. A recovered process must not
// issue receipts for an interrupted action. No method contacts the daemon.
type ComposeVolumeLedger struct {
	db                             *sql.DB
	workloadID, endpoint, engineID string
	mu                             sync.Mutex // protects the live Prepare/Confirm pair, not an Engine lock
	prepared                       string
}

func NewComposeVolumeLedger(db *sql.DB, workloadID, endpoint, engineID string) *ComposeVolumeLedger {
	return &ComposeVolumeLedger{db: db, workloadID: workloadID, endpoint: endpoint, engineID: engineID}
}

type ComposeVolumeIntent struct {
	LogicalName, ActualName string
	External                bool
	Instance                string // external only: empty means a conservative name-wide exclusion
}

type ComposeVolumeReceipt struct{ LogicalName, ActualName, Instance string }
type ComposeVolumeInstance struct{ ActualName, Instance string }
type ComposeVolumePending struct {
	AttemptID               string
	Revision                int
	LogicalName, ActualName string
}

type ComposeVolumeSnapshot struct {
	OriginComplete bool
	Complete       bool                    // trusted origin, recorded attempt(s), no unresolved managed items
	Managed        []ComposeVolumeInstance // distinct historical candidates, never a deletion primitive; nil if incomplete
	External       []ComposeVolumeInstance // all historical exclusions, including pending attempts
	Pending        []ComposeVolumePending  // durable managed intents with no committed receipts
}

// ErrComposeBindConflict means the workload is no longer an unbound, untouched Compose draft.
var ErrComposeBindConflict = errors.New("compose deployment ownership changed")

func (l *ComposeVolumeLedger) transaction(ctx context.Context, f func(*sql.Tx) error) error {
	if l == nil || l.db == nil || strings.TrimSpace(l.workloadID) == "" || strings.TrimSpace(l.endpoint) == "" || strings.TrimSpace(l.engineID) == "" {
		return errors.New("missing Compose volume ledger scope")
	}
	tx, err := l.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := f(tx); err != nil {
		return err
	}
	return tx.Commit()
}

// BindFresh replaces the original BindEngine UPDATE, after checking the empty
// project. Binding and the history starting point commit or roll back together.
func (l *ComposeVolumeLedger) BindFresh(ctx context.Context) error {
	return l.bindEmpty(ctx, true)
}

// ReserveProjectEngine records the verified empty origin without claiming
// the instance directory. Only the subsequent identity intent fences it.
func (l *ComposeVolumeLedger) ReserveProjectEngine(ctx context.Context) error {
	return l.bindEmpty(ctx, false)
}
func (l *ComposeVolumeLedger) bindEmpty(ctx context.Context, touched bool) error {
	return l.transaction(ctx, func(tx *sql.Tx) error {
		r, err := tx.ExecContext(ctx, `UPDATE workloads SET remote_touched=?,compose_endpoint=?,compose_engine_id=?
 WHERE id=? AND type='docker_compose' AND remote_touched=0 AND deployed_revision=0 AND compose_endpoint='' AND compose_engine_id=''`, touched, l.endpoint, l.engineID, l.workloadID)
		if err != nil {
			return err
		}
		if err := expectOne(r, ErrComposeBindConflict); err != nil {
			return err
		}
		if err := l.recordEngineHistory(ctx, tx); err != nil {
			return err
		}
		// Never promote a legacy origin, even for an apparently untouched draft.
		r, err = tx.ExecContext(ctx, `INSERT INTO compose_volume_origins(workload_id,endpoint,engine_id,complete) VALUES (?,?,?,1)
			ON CONFLICT(workload_id) DO UPDATE SET endpoint=excluded.endpoint, engine_id=excluded.engine_id WHERE complete=0`, l.workloadID, l.endpoint, l.engineID)
		if err != nil {
			return err
		}
		return expectOne(r, ErrComposeBindConflict)
	})
}

// BindAfterMappingSync binds a fresh Compose workload whose remote_touched was just set to 1
// by Stage 2 data_mappings sync before Stage 3 Compose publication. Legacy untouched-engine
// records without synced mapping evidence remain rejected.
func (l *ComposeVolumeLedger) BindAfterMappingSync(ctx context.Context) error {
	return l.transaction(ctx, func(tx *sql.Tx) error {
		r, err := tx.ExecContext(ctx, `UPDATE workloads SET remote_touched=1,compose_endpoint=?,compose_engine_id=?
			WHERE id=? AND type='docker_compose' AND remote_touched=1 AND deployed_revision=0 AND compose_endpoint='' AND compose_engine_id=''
			AND (
				EXISTS (
					SELECT 1 FROM workload_mapping_refs r
					JOIN workload_mapping_targets t ON t.id = r.target_id
					WHERE r.workload_id = workloads.id AND t.sync_state IN ('synced', 'unknown')
				)
				OR EXISTS (
					SELECT 1 FROM tasks tk
					JOIN task_mapping_results mr ON mr.task_id = tk.id
					WHERE tk.workload_id = workloads.id
					  AND tk.action = 'deploy'
					  AND (
						mr.result IN ('confirmed', 'unknown')
						OR tk.sync_failure_stage IN ('sync', 'deploy_workload')
					  )
				)
			)`, l.endpoint, l.engineID, l.workloadID)
		if err != nil {
			return err
		}
		if err := expectOne(r, ErrComposeBindConflict); err != nil {
			return err
		}
		if err := l.recordEngineHistory(ctx, tx); err != nil {
			return err
		}
		r, err = tx.ExecContext(ctx, `INSERT INTO compose_volume_origins(workload_id,endpoint,engine_id,complete) VALUES (?,?,?,1)
			ON CONFLICT(workload_id) DO UPDATE SET endpoint=excluded.endpoint, engine_id=excluded.engine_id WHERE complete=0`, l.workloadID, l.endpoint, l.engineID)
		if err != nil {
			return err
		}
		return expectOne(r, ErrComposeBindConflict)
	})
}

func (l *ComposeVolumeLedger) recordEngineHistory(ctx context.Context, tx *sql.Tx) error {
	var hasTable bool
	if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM sqlite_master WHERE type='table' AND name='compose_engine_history')`).Scan(&hasTable); err != nil {
		return err
	}
	if !hasTable {
		return nil
	}
	_, err := tx.ExecContext(ctx, `INSERT OR IGNORE INTO compose_engine_history(server_id,endpoint,engine_id)
		SELECT server_id,?,? FROM workloads WHERE id=?`, l.endpoint, l.engineID, l.workloadID)
	return err
}

func expectOne(r sql.Result, mismatch error) error {
	n, err := r.RowsAffected()
	if err != nil {
		return err
	}
	if n != 1 {
		return mismatch
	}
	return nil
}

// Always check the current workload binding in the same transaction as the
// evidence. An existing workload without a verified origin is not an empty one.
func (l *ComposeVolumeLedger) origin(ctx context.Context, tx *sql.Tx) (bool, error) {
	var complete bool
	err := tx.QueryRowContext(ctx, `SELECT coalesce(o.complete=1 AND o.endpoint=w.compose_endpoint AND o.engine_id=w.compose_engine_id,0)
		FROM workloads w LEFT JOIN compose_volume_origins o ON o.workload_id=w.id
		WHERE w.id=? AND w.type='docker_compose' AND w.compose_endpoint=? AND w.compose_engine_id=? AND (w.remote_touched=1 OR w.deployed_revision>0)`, l.workloadID, l.endpoint, l.engineID).Scan(&complete)
	if err != nil {
		return false, fmt.Errorf("check Compose ledger binding: %w", err)
	}
	return complete, nil
}

// Prepare commits the actual model before the action; nil records a zero-volume attempt.
func (l *ComposeVolumeLedger) Prepare(ctx context.Context, attemptID string, revision int, intents []ComposeVolumeIntent) error {
	if strings.TrimSpace(attemptID) == "" || revision < 1 {
		return errors.New("missing Compose attempt identity or revision")
	}
	byName := make(map[string]ComposeVolumeIntent, len(intents))
	for _, v := range intents {
		if strings.TrimSpace(v.LogicalName) == "" || strings.TrimSpace(v.ActualName) == "" || (!v.External && v.Instance != "") || (v.Instance != "" && strings.TrimSpace(v.Instance) == "") {
			return errors.New("invalid Compose volume intent")
		}
		if prior, ok := byName[v.ActualName]; ok {
			if prior.External != v.External {
				return errors.New("conflicting Compose volume roles")
			}
			if v.Instance == "" {
				continue // keep any concrete observation for comparison with the next alias
			}
			if prior.Instance != "" && prior.Instance != v.Instance {
				return errors.New("conflicting external volume instances in one action model")
			}
		}
		byName[v.ActualName] = v
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	err := l.transaction(ctx, func(tx *sql.Tx) error {
		if _, err := l.origin(ctx, tx); err != nil {
			return err
		}
		if err := l.recordEngineHistory(ctx, tx); err != nil {
			return err
		}
		// Fail closed also for already bound rows created outside BindFresh.
		if _, err := tx.ExecContext(ctx, `INSERT INTO compose_volume_origins(workload_id,endpoint,engine_id,complete) VALUES (?,?,?,0) ON CONFLICT(workload_id) DO NOTHING`, l.workloadID, l.endpoint, l.engineID); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO compose_volume_attempts(workload_id,attempt_id,endpoint,engine_id,revision) VALUES (?,?,?,?,?)`, l.workloadID, attemptID, l.endpoint, l.engineID, revision); err != nil {
			return err
		}
		for _, v := range intents {
			role := "managed"
			if v.External {
				role = "external"
			}
			if _, err := tx.ExecContext(ctx, `INSERT INTO compose_volume_items(workload_id,attempt_id,logical_name,actual_name,role,instance) VALUES (?,?,?,?,?,?)`, l.workloadID, attemptID, v.LogicalName, v.ActualName, role, v.Instance); err != nil {
				return err
			}
		}
		return nil
	})
	if err == nil {
		l.prepared = attemptID
	}
	return err
}

// Confirm takes receipts for ALL managed items of a successful, live action
// only after same-Engine provenance and instance verification, not name/label matching.
func (l *ComposeVolumeLedger) Confirm(ctx context.Context, attemptID string, receipts []ComposeVolumeReceipt) error {
	return l.confirm(ctx, attemptID, receipts, false)
}

// ConfirmByName acknowledges a successful Engine action, not publication or
// ownership of a volume instance. Managed items without receipts stay pending
// in Snapshot even after this confirmation.
func (l *ComposeVolumeLedger) ConfirmByName(ctx context.Context, attemptID string) error {
	return l.confirm(ctx, attemptID, nil, true)
}

// ConfirmProjectVolumesTx runs after the verified release has been written,
// in the same transaction as its container and mount sample. A late receipt
// must match the original attempt, not the current editable configuration.
func ConfirmProjectVolumesTx(ctx context.Context, tx *sql.Tx, p VolumeProject, taskID string) error {
	var status string
	err := tx.QueryRowContext(ctx, `SELECT t.status FROM tasks t
 JOIN workloads w ON w.id=t.workload_id AND w.server_id=t.server_id
 JOIN compose_volume_attempts a ON a.workload_id=w.id AND a.attempt_id=t.id
 WHERE w.id=? AND w.server_id=? AND w.type='docker_compose'
 AND w.compose_endpoint=? AND w.compose_engine_id=? AND a.endpoint=w.compose_endpoint AND a.engine_id=w.compose_engine_id
 AND t.id=? AND t.action='deploy' AND t.status IN ('running','failed')
 AND t.config_revision=a.revision AND a.revision=w.deployed_revision AND t.target_version=w.deployed_version
 AND json_extract(w.runtime_json,'$.ReleaseTask')=t.id`, p.WorkloadID, p.ServerID, p.Endpoint, p.EngineID, taskID).Scan(&status)
	if err != nil {
		return err
	}
	if _, err = tx.ExecContext(ctx, `UPDATE compose_volume_attempts SET confirmed=1
 WHERE workload_id=? AND attempt_id=?`, p.WorkloadID, taskID); err != nil {
		return err
	}
	if status == "running" {
		// Normal completion installs both facts via docker_volume_deploy_succeeded.
		return nil
	}
	// A recovered publication does not change the failed task or fire its
	// success trigger. Keep the external veto and never infer roles from mounts.
	if _, err = tx.ExecContext(ctx, `INSERT INTO compose_volume_deploy_sources
 (workload_id,server_id,endpoint,engine_id,task_id) VALUES(?,?,?,?,?)`,
		p.WorkloadID, p.ServerID, p.Endpoint, p.EngineID, taskID); err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, `INSERT OR IGNORE INTO docker_volume_roles(server_id,endpoint,engine_id,name,role)
 SELECT ?,?,?,actual_name,'managed' FROM compose_volume_items WHERE workload_id=? AND attempt_id=? AND role='managed'`,
		p.ServerID, p.Endpoint, p.EngineID, p.WorkloadID, taskID)
	return err
}

func (l *ComposeVolumeLedger) confirm(ctx context.Context, attemptID string, receipts []ComposeVolumeReceipt, byName bool) error {
	l.mu.Lock()
	defer l.mu.Unlock()
	if attemptID == "" || attemptID != l.prepared {
		return errors.New("no matching live Compose volume attempt")
	}
	l.prepared = "" // no replay, even if receipt persistence fails
	return l.transaction(ctx, func(tx *sql.Tx) error {
		if _, err := l.origin(ctx, tx); err != nil {
			return err
		}
		instances := make(map[string]string, len(receipts))
		for _, v := range receipts {
			if strings.TrimSpace(v.Instance) == "" {
				return errors.New("missing volume instance in receipt")
			}
			if prev, ok := instances[v.ActualName]; ok && prev != v.Instance {
				return errors.New("conflicting volume instance receipts")
			}
			instances[v.ActualName] = v.Instance
			r, err := tx.ExecContext(ctx, `UPDATE compose_volume_items SET instance=? WHERE workload_id=? AND attempt_id=? AND logical_name=? AND actual_name=? AND role='managed' AND instance=''`, v.Instance, l.workloadID, attemptID, v.LogicalName, v.ActualName)
			if err != nil {
				return err
			}
			if err := expectOne(r, errors.New("volume receipt does not match a pending intent")); err != nil {
				return err
			}
		}
		r, err := tx.ExecContext(ctx, `UPDATE compose_volume_attempts SET confirmed=1 WHERE workload_id=? AND attempt_id=? AND endpoint=? AND engine_id=? AND confirmed=0
			AND (? OR NOT EXISTS(SELECT 1 FROM compose_volume_items WHERE workload_id=? AND attempt_id=? AND role='managed' AND instance=''))`, l.workloadID, attemptID, l.endpoint, l.engineID, byName, l.workloadID, attemptID)
		if err != nil {
			return err
		}
		return expectOne(r, errors.New("incomplete or stale Compose volume receipts"))
	})
}

// Snapshot reads current evidence in one SQLite snapshot. No positive match
// by name alone (including a name-wide external veto) proves instance identity.
func (l *ComposeVolumeLedger) Snapshot(ctx context.Context) (ComposeVolumeSnapshot, error) {
	var s ComposeVolumeSnapshot
	err := l.transaction(ctx, func(tx *sql.Tx) error {
		origin, err := l.origin(ctx, tx)
		if err != nil {
			return err
		}
		s.OriginComplete = origin
		// LEFT JOIN preserves the positive evidence of zero-volume attempts.
		rows, err := tx.QueryContext(ctx, `SELECT a.attempt_id,a.revision,a.endpoint=? AND a.engine_id=?,a.confirmed,
			coalesce(i.logical_name,''),coalesce(i.actual_name,''),coalesce(i.role,''),coalesce(i.instance,'')
			FROM compose_volume_attempts a LEFT JOIN compose_volume_items i USING (workload_id,attempt_id)
			WHERE a.workload_id=? ORDER BY a.attempt_id,i.logical_name`, l.endpoint, l.engineID, l.workloadID)
		if err != nil {
			return err
		}
		defer rows.Close()
		managed := map[ComposeVolumeInstance]bool{}
		external := map[ComposeVolumeInstance]bool{}
		complete, seen := origin, false
		for rows.Next() {
			var v ComposeVolumePending
			var matches, confirmed bool
			var role, instance string
			if err := rows.Scan(&v.AttemptID, &v.Revision, &matches, &confirmed, &v.LogicalName, &v.ActualName, &role, &instance); err != nil {
				return err
			}
			if !matches {
				complete = false
				continue
			}
			seen = true
			key := ComposeVolumeInstance{v.ActualName, instance}
			switch role {
			case "": // zero-volume attempt
			case "external":
				external[key] = true
			case "managed":
				if !confirmed || instance == "" {
					s.Pending = append(s.Pending, v)
					complete = false
				} else {
					managed[key] = true
				}
			default:
				return errors.New("unrecognized Compose volume role")
			}
		}
		if err := rows.Err(); err != nil {
			return err
		}
		s.Complete = complete && seen
		for k := range external {
			s.External = append(s.External, k)
		}
		if s.Complete {
			for k := range managed {
				if external[k] {
					continue // this managed instance is specifically excluded
				}
				if external[ComposeVolumeInstance{k.ActualName, ""}] {
					// The veto prevents deletion, but cannot prove this managed
					// instance became external. Do not report an empty purge set.
					s.Complete = false
					s.Managed = nil
					break
				}
				s.Managed = append(s.Managed, k)
			}
		}
		slices.SortFunc(s.Managed, compareVolume)
		slices.SortFunc(s.External, compareVolume)
		return nil
	})
	if err != nil {
		return ComposeVolumeSnapshot{}, err
	}
	return s, nil
}

func compareVolume(a, b ComposeVolumeInstance) int {
	if byName := cmp.Compare(a.ActualName, b.ActualName); byName != 0 {
		return byName
	}
	return cmp.Compare(a.Instance, b.Instance)
}
