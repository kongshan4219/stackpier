package server

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/json"
	"errors"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/kongshan4219/stackpier/internal/apperr"
)

type RemovalBackend interface {
	RemoveForServer(ctx context.Context, workloadID string, precheck bool, previousScope string) error
}

type DeletionItem struct {
	ID     string `json:"workload_id"`
	Result string `json:"result"`
	Reason string `json:"reason,omitempty"`
}
type DeletionProgress struct {
	ID        string         `json:"operation_id"`
	Status    string         `json:"status"`
	Phase     string         `json:"phase"`
	Completed int            `json:"completed"`
	Total     int            `json:"total"`
	Items     []DeletionItem `json:"items"`
	Reason    string         `json:"reason,omitempty"`
}
type receipt struct {
	Status  string `json:"status"`
	Result  string `json:"result"`
	expires time.Time
}
type Deletions struct {
	repo     *Repository
	remote   RemovalBackend
	key      [32]byte
	ctx      context.Context
	cancel   context.CancelFunc
	wg       sync.WaitGroup
	mu       sync.Mutex
	receipts map[string]receipt
}

func (r *Repository) EnableDeletions(remote RemovalBackend) *Deletions {
	ctx, cancel := context.WithCancel(context.Background())
	d := &Deletions{repo: r, remote: remote, ctx: ctx, cancel: cancel, receipts: map[string]receipt{}}
	rand.Read(d.key[:])
	r.deletions = d
	return d
}
func (s *Service) Deletions() *Deletions { return s.repo.deletions }
func (d *Deletions) Close()              { d.cancel(); d.wg.Wait() }

func (p *DeletionProgress) save(ctx context.Context, tx interface {
	ExecContext(context.Context, string, ...any) (sql.Result, error)
}, serverID string) error {
	raw, err := json.Marshal(p)
	if err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, `INSERT INTO server_deletions(id,server_id,status,progress_json) VALUES(?,?,?,?)
 ON CONFLICT(id) DO UPDATE SET status=excluded.status,progress_json=excluded.progress_json`, p.ID, serverID, p.Status, string(raw))
	return err
}
func (d *Deletions) Recover(ctx context.Context) error {
	rows, err := d.repo.db.QueryContext(ctx, "SELECT server_id,progress_json FROM server_deletions WHERE status='running'")
	if err != nil {
		return err
	}
	pending := map[string]*DeletionProgress{}
	for rows.Next() {
		var id, raw string
		if err = rows.Scan(&id, &raw); err != nil {
			rows.Close()
			return err
		}
		var p DeletionProgress
		if err = json.Unmarshal([]byte(raw), &p); err != nil {
			rows.Close()
			return err
		}
		pending[id] = &p
	}
	rows.Close()
	if err = rows.Err(); err != nil {
		return err
	}
	for id, p := range pending {
		p.Status = "interrupted"
		p.Reason = "manager_restarted"
		for i, it := range p.Items {
			if it.Result == "running" {
				p.Items[i].Result = "unknown"
				p.Items[i].Reason = p.Reason
			}
		}
		if err = p.save(ctx, d.repo.db, id); err != nil {
			return err
		}
	}
	return nil
}
func (d *Deletions) latest(ctx context.Context, id string) (*DeletionProgress, error) {
	return readProgress(d.repo.db.QueryRowContext(ctx, "SELECT progress_json FROM server_deletions WHERE server_id=? ORDER BY rowid DESC LIMIT 1", id))
}
func readProgress(row *sql.Row) (*DeletionProgress, error) {
	var data string
	err := row.Scan(&data)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var p DeletionProgress
	err = json.Unmarshal([]byte(data), &p)
	return &p, err
}
func (d *Deletions) Result(ctx context.Context, id string) (any, error) {
	p, err := readProgress(d.repo.db.QueryRowContext(ctx, "SELECT progress_json FROM server_deletions WHERE id=?", id))
	if err != nil || p != nil {
		return p, err
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	if r, ok := d.receipts[id]; ok && time.Now().Before(r.expires) {
		return r, nil
	}
	delete(d.receipts, id)
	return nil, apperr.New(404, apperr.CodeNotFound, "删除操作不存在或回执已失效", nil)
}
func (s *Service) StartDeletion(ctx context.Context, id string, in DeleteConfirmation) (string, error) {
	d := s.repo.deletions
	release, err := s.repo.beginDeletion(id)
	if err != nil {
		return "", err
	}
	accepted := false
	defer func() {
		if !accepted {
			release()
		}
	}()
	tx, err := s.repo.db.BeginTx(ctx, nil)
	if err != nil {
		return "", err
	}
	defer tx.Rollback()
	preview, err := d.confirm(ctx, tx, id, in)
	if err != nil {
		return "", err
	}
	p := DeletionProgress{ID: uuid.NewString(), Phase: "cleanup", Status: "running", Items: []DeletionItem{}}
	result := "no_remote_work"
	retry := map[string]string{}
	if *in.Destroyed {
		result = "records_only"
	} else {
		// Only a previously started, unacknowledged uninstall may be reconciled
		// against a verified absent instance. A missing first-time target blocks.
		rows, err := tx.QueryContext(ctx, `SELECT json_extract(item.value,'$.workload_id'),json_extract(item.value,'$.result'),coalesce(proof.value,'')
 FROM server_deletions d JOIN json_each(d.progress_json,'$.items') item
 LEFT JOIN json_each(d.scope_json,'$.removal_scopes') proof ON proof.key=json_extract(item.value,'$.workload_id')
 WHERE d.server_id=? AND d.records_only=0 AND d.status IN ('failed','interrupted')
 AND json_extract(d.progress_json,'$.phase') IN ('uninstall','cleanup') ORDER BY d.rowid`, id)
		if err != nil {
			return "", err
		}
		for rows.Next() {
			var wid, state, proof string
			if err = rows.Scan(&wid, &state, &proof); err != nil {
				rows.Close()
				return "", err
			}
			if state == "unknown" && proof != "" {
				retry[wid] = proof
			}
			if state == "uninstalled" {
				result = "uninstalled"
			}
		}
		rows.Close()
		if err = rows.Err(); err != nil {
			return "", err
		}
		for _, w := range preview.Workloads {
			if w.Remote {
				p.Items = append(p.Items, DeletionItem{ID: w.ID, Result: "not_started"})
				p.Phase = "precheck"
				result = "uninstalled"
			}
		}
	}
	p.Total = len(p.Items)
	if err = p.save(ctx, tx, id); err != nil {
		return "", err
	}
	preview.Token = ""
	scope, err := json.Marshal(preview)
	if err != nil {
		return "", err
	}
	if _, err = tx.ExecContext(ctx, "UPDATE server_deletions SET records_only=?,scope_json=? WHERE id=?", *in.Destroyed, string(scope), p.ID); err != nil {
		return "", err
	}
	if err = tx.Commit(); err != nil {
		return "", err
	}
	accepted = true
	opID := p.ID
	d.wg.Go(func() {
		defer release()
		d.execute(id, &p, result, retry, s.invalidateConnection)
	})
	return opID, nil
}

// Surface only known diagnostic codes. Remote messages and paths may include secrets.
func removalReason(err error, fallback string) string {
	var ae *apperr.AppError
	if errors.As(err, &ae) {
		var reason string
		switch details := ae.Details.(type) {
		case map[string]any:
			reason, _ = details["reason"].(string)
		case map[string]string:
			reason = details["reason"]
		}
		switch reason {
		case "identity_mismatch", "unverified_ownership", "unit_identity", "unknown_instance_content", "unknown_state", "directory_referenced", "directory_references_unconfirmed", "mount_boundary", "timer_running", "docker_unavailable", "unsafe_entry", "preview_stale", "permission_denied", "stop_failed", "down_failed", "release_unverified", "remove_unverified":
			return reason
		}
		if ae.Code == apperr.CodeSSHHostKeyMismatch {
			return "host_key_mismatch"
		}
	}
	return fallback
}

// RecordRemovalScope is called immediately before the final remote removal.
// A running progress item alone cannot prove that this command was reached.
func (r *Repository) RecordRemovalScope(ctx context.Context, serverID, workloadID, scope string) error {
	res, err := r.db.ExecContext(ctx, `UPDATE server_deletions
 SET scope_json=json_patch(scope_json,json_object('removal_scopes',json_object(?,?)))
 WHERE server_id=? AND status='running' AND records_only=0 AND EXISTS (
 SELECT 1 FROM json_each(progress_json,'$.items') WHERE json_extract(value,'$.workload_id')=?
 AND json_extract(value,'$.result')='running')`, workloadID, scope, serverID, workloadID)
	if err != nil {
		return err
	}
	if n, err := res.RowsAffected(); err != nil || n != 1 {
		return errors.New("server removal is not running for this workload")
	}
	return nil
}

func (d *Deletions) execute(id string, p *DeletionProgress, result string, retry map[string]string, invalidate func(string)) {
	ctx, db := d.ctx, d.repo.db
	fail := func(reason string) {
		if ctx.Err() != nil {
			return
		}
		p.Status = "failed"
		p.Reason = reason
		_ = p.save(ctx, db, id)
	}
	for i, it := range p.Items {
		if err := d.remote.RemoveForServer(ctx, it.ID, true, retry[it.ID]); err != nil {
			p.Items[i].Result = "failed"
			p.Items[i].Reason = removalReason(err, "precheck_failed")
			fail("precheck_failed")
			return
		}
	}
	for i, it := range p.Items {
		p.Phase = "uninstall"
		p.Items[i].Result = "running"
		if err := p.save(ctx, db, id); err != nil {
			p.Items[i].Result = "not_started"
			fail("storage_error")
			return
		}
		if err := d.remote.RemoveForServer(ctx, it.ID, false, retry[it.ID]); err != nil {
			p.Items[i].Result = "unknown"
			p.Items[i].Reason = removalReason(err, "uninstall_unverified")
			if p.Items[i].Reason != "uninstall_unverified" && p.Items[i].Reason != "remove_unverified" {
				p.Items[i].Result = "failed"
			}
			fail("uninstall_unverified")
			return
		}
		p.Items[i].Result = "uninstalled"
		p.Completed++
		if err := d.completeItem(ctx, id, p, it.ID); err != nil {
			p.Completed--
			p.Items[i].Result = "unknown"
			fail("storage_error")
			return
		}
	}
	p.Phase = "cleanup"
	if err := p.save(ctx, db, id); err != nil {
		fail("storage_error")
		return
	}
	if err := d.finish(ctx, id, p.ID, result); err != nil {
		fail("cleanup_failed")
		return
	}
	invalidate(id)
}

func (d *Deletions) completeItem(ctx context.Context, id string, p *DeletionProgress, wid string) error {
	tx, err := d.repo.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err = tx.ExecContext(ctx, "DELETE FROM recovery_version_refs WHERE workload_id=?", wid); err != nil {
		return err
	}
	res, err := tx.ExecContext(ctx, "DELETE FROM workloads WHERE server_id=? AND id=?", id, wid)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n != 1 {
		return errors.New("workload changed")
	}
	if err = p.save(ctx, tx, id); err != nil {
		return err
	}
	return tx.Commit()
}
func (d *Deletions) finish(ctx context.Context, id, op, result string) error {
	tx, err := d.repo.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	// The final cascade removes tasks (including detached history), monitoring,
	// volume inventory and all progress rows for this registration only.
	if result == "records_only" {
		if err = abandonBackups(ctx, tx, id, op); err != nil {
			return err
		}
	}
	for _, query := range []string{
		"DELETE FROM task_version_refs WHERE task_id IN (SELECT id FROM tasks WHERE server_id=?)",
		"DELETE FROM recovery_version_refs WHERE workload_id IN (SELECT id FROM workloads WHERE server_id=?)",
		"DELETE FROM workloads WHERE server_id=?",
	} {
		if _, err = tx.ExecContext(ctx, query, id); err != nil {
			return err
		}
	}
	res, err := tx.ExecContext(ctx, "DELETE FROM servers WHERE id=?", id)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n != 1 {
		return errors.New("server changed")
	}
	// Readers which no longer see the row must also see its receipt.
	d.mu.Lock()
	defer d.mu.Unlock()
	if err = tx.Commit(); err != nil {
		return err
	}
	now := time.Now()
	for key, r := range d.receipts {
		if !now.Before(r.expires) {
			delete(d.receipts, key)
		}
	}
	d.receipts[op] = receipt{Status: "succeeded", Result: result, expires: now.Add(10 * time.Minute)}
	return nil
}
