package certificate

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"slices"
	"time"

	"github.com/google/uuid"
	"github.com/kongshan4219/stackpier/internal/certificate/issuance"
)

// Only metadata goes into data_json. Imported PEM travels in sealed_input,
// encrypted for the original operation and removed as soon as it is no longer needed.
type execution struct {
	Run
	Definition        Definition
	Plan              issuance.Plan
	Identity          string
	VersionID         string
	OriginalID        string
	Operation         string
	Attempt           int
	Due               bool
	CleanupOnly       bool
	NotificationOnly  bool
	ProviderNotBefore time.Time
	VerifyOnly        bool
}

func newRun(action, trigger string) *execution {
	id := uuid.NewString()
	return &execution{Run: Run{ID: id, Revision: 1, Action: action, Trigger: trigger, Status: "pending", Stage: "preflight", RetryableStages: []string{}, Stages: []Stage{}, CleanupState: "not_required", NotificationState: "not_required"}, OriginalID: id, Operation: action}
}

func (r *execution) accepted(resource string, apply func(*sql.Tx) error) change {
	return change{status: 202, resource: resource, run: r.ID, result: Request{Status: 202, ResourceID: &resource, RunID: &r.ID}, apply: apply}
}

func (s *Service) insert(ctx context.Context, tx *sql.Tx, r *execution, scheduled string, sealed []byte) error {
	now := stamp(s.now())
	_, err := tx.ExecContext(ctx, `INSERT INTO certificate_runs(id,action,trigger,status,stage,certificate_id,account_id,parent_run_id,before_version_id,schedule_key,data_json,sealed_input,created_at,updated_at) VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?,?)`, r.ID, r.Action, r.Trigger, r.Status, r.Stage, r.CertificateID, r.AccountID, r.ParentRunID, r.BeforeVersionID, optional(scheduled), encode(r), sealed, now, now)
	return err
}

type writer interface {
	ExecContext(context.Context, string, ...any) (sql.Result, error)
}

func (s *Service) save(ctx context.Context, q writer, r *execution) error {
	r.Revision++
	res, err := q.ExecContext(ctx, `UPDATE certificate_runs SET revision=?,status=?,stage=?,after_version_id=coalesce(?,after_version_id),data_json=?,updated_at=? WHERE id=? AND revision=?`, r.Revision, r.Status, r.Stage, r.AfterVersionID, encode(r), stamp(s.now()), r.ID, r.Revision-1)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n != 1 {
		return conflict("revision")
	}
	return nil
}

func readRun(ctx context.Context, q queryer, id string) (*execution, error) {
	var raw string
	var r execution
	var after *string
	err := q.QueryRowContext(ctx, "SELECT data_json,after_version_id FROM certificate_runs WHERE id=?", id).Scan(&raw, &after)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, missing("certificate_run", id)
	}
	if err != nil {
		return nil, err
	}
	if err = json.Unmarshal([]byte(raw), &r); err != nil {
		return nil, err
	}
	r.AfterVersionID = after
	return &r, nil
}

func (s *Service) RunDetail(ctx context.Context, id string) (Run, error) {
	r, err := readRun(ctx, s.db, id)
	if err != nil {
		return Run{}, err
	}
	return r.Run, nil
}

type Filter struct {
	Source, Validity, Q           string
	Attention                     *bool
	CertificateID, Action, Status string
	From, To                      time.Time
	Limit, Offset                 int
}

func (s *Service) Runs(ctx context.Context, f Filter) ([]Run, int, error) {
	if f.Status != "" && !slices.Contains([]string{"pending", "running", "succeeded", "skipped", "needs_review", "failed"}, f.Status) {
		return nil, 0, invalid("status")
	}
	if f.Action != "" && !slices.Contains([]string{"account_register", "account_update", "issue", "renew", "import", "configure", "check", "restore", "delete", "delete_version", "retry", "reconcile"}, f.Action) {
		return nil, 0, invalid("action")
	}
	where := " FROM certificate_runs WHERE 1=1"
	var args []any
	for _, pair := range [][2]string{{"certificate_id", f.CertificateID}, {"action", f.Action}, {"status", f.Status}} {
		if pair[1] != "" {
			where += " AND " + pair[0] + "=?"
			args = append(args, pair[1])
		}
	}
	if !f.From.IsZero() {
		where += " AND created_at>=?"
		args = append(args, stamp(f.From))
	}
	if !f.To.IsZero() {
		where += " AND created_at<=?"
		args = append(args, stamp(f.To))
	}
	var total int
	if err := s.db.QueryRowContext(ctx, "SELECT count(*)"+where, args...).Scan(&total); err != nil {
		return nil, 0, err
	}
	rows, err := s.db.QueryContext(ctx, "SELECT data_json,after_version_id"+where+" ORDER BY created_at DESC,id DESC LIMIT ? OFFSET ?", append(args, f.Limit, f.Offset)...)
	if err != nil {
		return nil, 0, err
	}
	defer rows.Close()
	out := []Run{}
	for rows.Next() {
		var raw string
		var after *string
		if err = rows.Scan(&raw, &after); err != nil {
			return nil, 0, err
		}
		var r Run
		if err = json.Unmarshal([]byte(raw), &r); err != nil {
			return nil, 0, err
		}
		r.AfterVersionID = after
		out = append(out, r)
	}
	return out, total, rows.Err()
}

func idle(ctx context.Context, q queryer, kind, id string) error {
	filter := "certificate_id=?"
	switch kind {
	case "account":
		filter = "account_id=?"
	case "account_write":
		filter = "certificate_id IS NULL AND account_id=?"
	case "credential":
		filter = "certificate_id IN (SELECT certificate_id FROM certificate_dns_bindings WHERE credential_id=?)"
	}
	var run string
	err := q.QueryRowContext(ctx, "SELECT id FROM certificate_runs WHERE status IN ('pending','running') AND "+filter+" LIMIT 1", id).Scan(&run)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	return busy(run)
}

func (s *Service) retry(ctx context.Context, id, action string, in Input) (change, error) {
	old, err := readRun(ctx, s.db, id)
	if err != nil {
		return change{}, err
	}
	if old.Revision != in.Revision {
		return change{}, conflict("revision")
	}
	if !(action == "retry" && in.Stage == "notification") && s.now().Before(old.ProviderNotBefore) {
		return change{}, conflict("rate_limited")
	}
	if action == "reconcile" {
		if old.Status != "needs_review" || in.Stage != "" && in.Stage != old.Stage {
			return change{}, conflict("not_reconcilable")
		}
		in.Stage = old.Stage
	} else if !slices.Contains(old.RetryableStages, in.Stage) {
		return change{}, conflict("not_retryable")
	}
	return s.resume(ctx, old, action, "manual", in.Stage)
}

func (s *Service) resume(ctx context.Context, old *execution, action, trigger, stage string) (change, error) {
	r := newRun(action, trigger)
	r.Operation = old.Operation
	r.CleanupState = old.CleanupState
	r.VerifyOnly = old.VerifyOnly || old.Reason == "outcome_unknown"
	r.ParentRunID = &old.ID
	r.OriginalID = old.OriginalID
	r.Definition, r.Plan, r.Identity, r.VersionID = old.Definition, old.Plan, old.Identity, old.VersionID
	r.CertificateID, r.AccountID, r.BeforeVersionID = old.CertificateID, old.AccountID, old.BeforeVersionID
	r.CleanupOnly = stage == "cleanup"
	if r.CleanupOnly && old.AfterVersionID != nil {
		r.BeforeVersionID = old.AfterVersionID
	}
	r.NotificationOnly = stage == "notification"
	r.Stage = stage
	r.Due = old.Due
	r.Attempt = old.Attempt + 1
	resource := value(old.CertificateID)
	if resource == "" {
		resource = value(old.AccountID)
	}
	if r.OriginalID == "" {
		return change{}, conflict("superseded")
	}
	return r.accepted(resource, func(tx *sql.Tx) error {
		if r.CertificateID != nil {
			if e := idle(ctx, tx, "certificate", resource); e != nil {
				return e
			}
			var revision int
			var current *string
			if e := tx.QueryRowContext(ctx, "SELECT revision,current_version_id FROM certificates WHERE id=?", resource).Scan(&revision, &current); e != nil {
				if errors.Is(e, sql.ErrNoRows) {
					return missing("certificate", resource)
				}
				return e
			}
			restored := r.Operation == "restore" && old.AfterVersionID != nil && value(current) == *old.AfterVersionID && revision == r.Definition.Revision+1
			if !r.CleanupOnly && !r.NotificationOnly && !restored && (revision != r.Definition.Revision || value(current) != value(r.BeforeVersionID) && value(current) != value(old.AfterVersionID)) {
				return conflict("revision")
			}
			if trigger == "manual" && !r.CleanupOnly && !r.NotificationOnly && r.Plan.AccountID != "" {
				if e := s.refreshOrder(ctx, tx, r); e != nil {
					return e
				}
			}
		} else if e := idle(ctx, tx, "account", resource); e != nil {
			return e
		}
		var superseded bool
		if e := tx.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM certificate_runs WHERE parent_run_id=? AND stage<>'notification')", old.ID).Scan(&superseded); e != nil {
			return e
		}
		if superseded && !r.NotificationOnly {
			return conflict("superseded")
		}
		if r.NotificationOnly {
			old.NotificationState = "pending"
		} else {
			old.NextRetryAt = nil
		}
		old.RetryableStages = slices.DeleteFunc(old.RetryableStages, func(v string) bool { return v == stage })
		if e := s.save(ctx, tx, old); e != nil {
			return e
		}
		return s.insert(ctx, tx, r, "", nil)
	}), nil
}

// Only an explicit user action may pick up rotated credentials for the
// original order. The CA URL, account, environment, Zone IDs and routes
// remain fixed. The issuer rechecks the remote order before continuing.
func (s *Service) refreshOrder(ctx context.Context, tx *sql.Tx, r *execution) error {
	var known bool
	if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM certificate_orders
 WHERE run_id=? AND account_id=? AND environment=? AND order_url<>'')`,
		r.OriginalID, r.Plan.AccountID, r.Plan.Environment).Scan(&known); err != nil || !known {
		return err
	}
	r.Plan.Bindings = slices.Clone(r.Plan.Bindings)
	if err := freezeRevisions(ctx, tx, &r.Plan); err != nil {
		return err
	}
	return s.issuer.Check(tx, r.Plan)
}
