package artifact

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"os"

	"github.com/google/uuid"
	"github.com/kongshan4219/stackpier/internal/apperr"
)

type scanItem struct {
	Name    string `json:"template_name,omitempty"`
	Version int64  `json:"version,omitempty"`
	Result  string `json:"result"`
	Reason  string `json:"reason,omitempty"`
	Path    string `json:"path,omitempty"`
}
type Scan struct {
	ID         string         `json:"operation_id"`
	Kind       string         `json:"kind"`
	Status     string         `json:"status"`
	TemplateID string         `json:"template_id,omitempty"`
	Template   string         `json:"template_name,omitempty"`
	Before     *int64         `json:"cleanup_before_version"`
	Total      *int           `json:"total"`
	Processed  int            `json:"processed"`
	Counts     map[string]int `json:"counts"`
	Items      []scanItem     `json:"items"`
	Reason     string         `json:"reason,omitempty"`
}
type recorder interface {
	ExecContext(context.Context, string, ...any) (sql.Result, error)
}

func (s *Scan) save(ctx context.Context, db recorder) error {
	raw, err := json.Marshal(s)
	if err != nil {
		return err
	}
	_, err = db.ExecContext(ctx, `INSERT INTO template_operations(id,status,progress_json) VALUES(?,?,?)
 ON CONFLICT(id) DO UPDATE SET status=excluded.status, progress_json=excluded.progress_json`, s.ID, s.Status, string(raw))
	return err
}
func (p *Projects) interruptOperations(ctx context.Context) error {
	rows, err := p.db.QueryContext(ctx, "SELECT progress_json FROM template_operations WHERE status IN ('pending','running')")
	if err != nil {
		return err
	}
	var ops []Scan
	for rows.Next() {
		var data string
		if err = rows.Scan(&data); err != nil {
			rows.Close()
			return err
		}
		var op Scan
		if err = json.Unmarshal([]byte(data), &op); err != nil {
			rows.Close()
			return err
		}
		ops = append(ops, op)
	}
	rows.Close()
	if err = rows.Err(); err != nil {
		return err
	}
	for _, op := range ops {
		op.Status = "interrupted"
		op.Reason = "manager_restarted"
		for i := range op.Items {
			if op.Items[i].Result == "running" {
				op.Items[i].Result = "interrupted"
				if op.Kind == "cleanup" {
					p.reconcileCleanup(ctx, &op, i)
				}
			}
		}
		if err = op.save(ctx, p.db); err != nil {
			return err
		}
	}
	_, err = p.db.ExecContext(ctx, "UPDATE template_versions SET state='complete' WHERE state='planned'")
	return err
}
func (p *Projects) Operation(ctx context.Context, id string) (Scan, error) {
	var op Scan
	var raw string
	err := p.db.QueryRowContext(ctx, "SELECT progress_json FROM template_operations WHERE id=?", id).Scan(&raw)
	if errors.Is(err, sql.ErrNoRows) {
		return op, missingProject()
	}
	if err != nil {
		return op, err
	}
	err = json.Unmarshal([]byte(raw), &op)
	return op, err
}
func (p *Projects) Scan(ctx context.Context, name string) (string, error) {
	var release func()
	names := []string{name}
	kind := "scan"
	var err error
	if name != "" {
		release, err = p.acquire(name)
		if err != nil {
			return "", err
		}
	} else {
		kind = "scan_all"
		names, err = p.names(ctx)
		if err != nil {
			return "", err
		}
	}
	op := Scan{ID: uuid.NewString(), Kind: kind, Status: "pending", Total: new(len(names)), Items: []scanItem{}, Counts: map[string]int{"registered": 0, "unchanged": 0, "skipped": 0, "failed": 0}}
	for _, n := range names {
		op.Items = append(op.Items, scanItem{Name: n, Result: "not_started"})
	}
	if err = op.save(ctx, p.db); err != nil {
		if release != nil {
			release()
		}
		return "", err
	}
	id := op.ID
	p.wg.Go(func() {
		if release != nil {
			defer release()
		}
		if err := p.runScan(p.ctx, &op); err != nil && p.ctx.Err() == nil {
			op.Status = "failed"
			op.Reason = "storage_error"
			_ = op.save(p.ctx, p.db)
		}
	})
	return id, nil
}
func (p *Projects) runScan(ctx context.Context, op *Scan) error {
	op.Status = "running"
	for i := range op.Items {
		item := &op.Items[i]
		ref := item.Name
		if isID(ref) {
			if project, known, e := p.project(ctx, ref); e == nil && known {
				item.Name = project.Name
			}
		}
		item.Result = "running"
		if err := op.save(ctx, p.db); err != nil {
			return err
		}
		record := func(db recorder, result, reason string) error {
			item.Result = result
			item.Reason = reason
			op.Counts[result]++
			op.Processed++
			if err := op.save(ctx, db); err != nil {
				op.Counts[result]--
				op.Processed--
				item.Result = "running"
				return err
			}
			return nil
		}
		err := func() error {
			if op.Kind == "scan_all" {
				unlock, e := p.acquire(item.Name)
				if e != nil {
					return e
				}
				defer unlock()
			}
			return p.register(ctx, ref, op.ID, func(tx *sql.Tx, result string) error {
				if op.Kind == "scan" {
					if err := tx.QueryRowContext(ctx, "SELECT template_id FROM project_templates WHERE "+selector(ref), ref).Scan(&op.TemplateID); err != nil {
						return err
					}
				}
				return record(tx, result, "")
			})
		}()
		if err != nil {
			if item.Result != "running" {
				op.Counts[item.Result]--
				op.Processed--
			}
			reason := reasonOf(err)
			var failure *apperr.AppError
			if errors.As(err, &failure) {
				if details, ok := failure.Details.(map[string]string); ok {
					item.Path = details["path"]
				}
			}
			result := "failed"
			switch reason {
			case "locked", "template_busy", "recovery_required", "content_changed", "empty_project", "unsafe_entry", "reserved_name", "invalid_path", "mount_boundary":
				result = "skipped"
			}
			if e := record(p.db, result, reason); e != nil {
				return e
			}
		}
	}
	op.Status = "completed"
	return op.save(ctx, p.db)
}
func reasonOf(err error) string {
	var ae *apperr.AppError
	if errors.As(err, &ae) {
		if details, ok := ae.Details.(map[string]string); ok && details["reason"] != "" {
			return details["reason"]
		}
		if ae.Status == 404 {
			return "directory_missing"
		}
	}
	if os.IsNotExist(err) {
		return "content_changed"
	}
	return "read_failed"
}
