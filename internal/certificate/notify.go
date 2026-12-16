package certificate

import (
	"context"
	"database/sql"
	"encoding/json"
	"slices"
	"time"

	"github.com/google/uuid"
	"github.com/kongshan4219/stackpier/internal/certificate/material"
)

type delivery struct {
	RunID string `json:"run_id"`
	Body  string `json:"body"`
	Tries int    `json:"tries"`
}

func (s *Service) events(ctx context.Context, tx *sql.Tx, r *execution, v *material.Version) error {
	var raw string
	if err := tx.QueryRowContext(ctx, "SELECT webhook_ids FROM certificate_settings").Scan(&raw); err != nil {
		return err
	}
	var targets []string
	if err := json.Unmarshal([]byte(raw), &targets); err != nil || len(targets) == 0 {
		return err
	}
	var version string
	var expires *time.Time
	if v != nil {
		version = v.ID
		expires = &v.NotAfter
	}
	var lastReason string
	// Cleanup and notification attempts cannot resolve an issuance fault.
	// A cleanup retry can only report recovery of its own parent attempt.
	if err := tx.QueryRowContext(ctx, `SELECT coalesce((
 SELECT json_extract(data_json,'$.reason') FROM certificate_runs
 WHERE certificate_id=? AND id<>? AND status IN ('succeeded','skipped','failed','needs_review')
 AND coalesce(json_extract(data_json,'$.reason'),'') NOT IN ('busy','operation_pending')
 AND stage<>'notification' AND ((? AND id=?) OR (NOT ? AND stage<>'cleanup'))
 ORDER BY rowid DESC LIMIT 1),'')`, r.CertificateID, r.ID, r.CleanupOnly, r.ParentRunID, r.CleanupOnly).Scan(&lastReason); err != nil {
		return err
	}
	now := s.now()
	emit := func(event, level string, days int) error {
		stage, status, reason := r.Stage, r.Status, r.Reason
		if event == "published" {
			stage, status, reason = "publish", "succeeded", ""
		}
		if event == "cleanup_failed" {
			stage, status = "cleanup", "failed"
		}
		body := encode(map[string]any{"certificate_id": r.CertificateID, "name": r.Definition.Name, "version_id": optional(version), "not_after": expires, "stage": stage, "result": status, "reason": reason, "event": event, "level": level, "threshold": days})
		for _, target := range targets {
			if event == "expiration" {
				var covered bool
				if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM certificate_notifications WHERE certificate_id=? AND version_id=? AND destination_id=? AND event='expiration' AND threshold<=?)`, r.CertificateID, version, target, days).Scan(&covered); err != nil {
					return err
				}
				if covered {
					continue
				}
			}
			id := uuid.NewSHA1(uuid.NameSpaceOID, []byte(encode([]any{r.CertificateID, version, event, days, target}))).String()
			res, e := tx.ExecContext(ctx, `INSERT INTO certificate_notifications(id,event,certificate_id,version_id,threshold,destination_id,status,next_retry_at,data_json,created_at,updated_at) VALUES(?,?,?,?,?,?,'pending',?,?,?,?) ON CONFLICT(id) DO NOTHING`, id, event, r.CertificateID, optional(version), days, target, stamp(now), encode(delivery{RunID: r.ID, Body: body}), stamp(now), stamp(now))
			if e != nil {
				return e
			}
			if n, _ := res.RowsAffected(); n > 0 {
				r.NotificationState = "pending"
			}
		}
		return nil
	}
	if r.AfterVersionID != nil && !r.CleanupOnly && r.Status != "skipped" && (r.Operation == "issue" || r.Operation == "renew" || r.Due) {
		if e := emit("published", "info", -1); e != nil {
			return e
		}
	}
	if r.Reason != "" && r.Reason != "operation_pending" {
		var e error
		switch r.Reason {
		case "cleanup_failed":
			e = emit("cleanup_failed", "warning", -1)
		case "credential_denied", "path_conflict", "publish_failed", "file_cleanup_failed", "key_unavailable", "outcome_unknown", "identity_changed", "publish_unsupported", "public_roots_unavailable":
			e = emit(r.Reason, "error", -1)
		default:
			if r.Operation == "issue" || r.Operation == "renew" || r.Due {
				if lastReason == "" {
					e = emit("renewal_failed", "warning", -1)
				} else {
					e = emit("renewal_failing", "error", -1)
				}
			}
		}
		if e != nil {
			return e
		}
		if r.Reason != "cleanup_failed" && r.Stage == "cleanup" && (r.CleanupState == "pending" || r.CleanupState == "needs_review") {
			if e = emit("cleanup_failed", "warning", -1); e != nil {
				return e
			}
		}
	} else if r.Reason == "" && r.AfterVersionID == nil && (r.CleanupOnly && lastReason == "cleanup_failed" || !r.CleanupOnly && r.Operation == "check" && lastReason == "path_conflict") {
		if e := emit("recovered", "info", -1); e != nil {
			return e
		}
	}
	if r.Operation == "check" && v != nil && r.AfterVersionID == nil && !r.CleanupOnly {
		if days := threshold(v.NotAfter.Sub(now)); days >= 0 {
			return emit("expiration", map[int]string{15: "info", 7: "warning", 3: "high", 1: "urgent", 0: "critical"}[days], days)
		}
	}
	return nil
}

func (s *Service) retryNotification(ctx context.Context, r *execution) {
	res, err := s.db.ExecContext(ctx, `UPDATE certificate_notifications SET status='pending',next_retry_at=?,data_json=json_set(data_json,'$.tries',0,'$.run_id',?) WHERE status='failed' AND json_extract(data_json,'$.run_id')=?`, stamp(s.now()), r.ID, r.ParentRunID)
	if err != nil {
		r.review("outcome_unknown")
		return
	}
	if n, _ := res.RowsAffected(); n == 0 {
		r.Status = "skipped"
		return
	}
	r.NotificationState = "pending"
}

func (s *Service) notify(ctx context.Context) {
	tick := time.NewTicker(time.Second)
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		}
		leave, ok := s.enter()
		if !ok {
			continue
		}
		_ = s.deliver(ctx)
		leave()
	}
}

func (s *Service) deliver(ctx context.Context) error {
	var id, target, raw string
	e := s.db.QueryRowContext(ctx, `SELECT id,destination_id,data_json FROM certificate_notifications n WHERE status='pending' AND next_retry_at<=? AND NOT EXISTS(SELECT 1 FROM certificate_runs r WHERE r.id=json_extract(n.data_json,'$.run_id') AND r.status IN ('pending','running')) ORDER BY next_retry_at,rowid LIMIT 1`, stamp(s.now())).Scan(&id, &target, &raw)
	if e != nil {
		return e
	}
	var d delivery
	if e = json.Unmarshal([]byte(raw), &d); e != nil {
		return e
	}
	d.Tries++
	state := "sent"
	var next *string
	cfg, err := s.Settings(ctx)
	if err != nil {
		return err
	}
	if s.opts.Send == nil || !slices.Contains(cfg.WebhookIDs, target) || s.opts.Send(ctx, target, d.Body) != "" {
		state = "failed"
		if d.Tries <= 3 {
			state = "pending"
			next = optional(stamp(s.now().Add(time.Minute * time.Duration(d.Tries))))
		}
	}
	return s.transaction(ctx, func(tx *sql.Tx) error {
		res, err := tx.ExecContext(ctx, `UPDATE certificate_notifications SET status=?,next_retry_at=?,data_json=?,updated_at=? WHERE id=? AND status='pending'`, state, next, encode(d), stamp(s.now()), id)
		if err != nil {
			return err
		}
		if n, _ := res.RowsAffected(); n == 0 {
			return nil
		}
		r, err := readRun(ctx, tx, d.RunID)
		if err != nil {
			return err
		}
		if err = tx.QueryRowContext(ctx, `SELECT CASE WHEN sum(status='pending')>0 THEN 'pending' WHEN sum(status='failed')>0 THEN 'failed' ELSE 'sent' END FROM certificate_notifications WHERE json_extract(data_json,'$.run_id')=?`, d.RunID).Scan(&r.NotificationState); err != nil {
			return err
		}
		if r.NotificationState == "failed" && !slices.Contains(r.RetryableStages, "notification") {
			r.RetryableStages = append(r.RetryableStages, "notification")
		}
		if err = s.save(ctx, tx, r); err != nil {
			return err
		}
		// Keep the publication's delivery indicator current without changing
		// its successful result or authorizing another order.
		for r.NotificationOnly && r.ParentRunID != nil {
			state := r.NotificationState
			r, err = readRun(ctx, tx, *r.ParentRunID)
			if err != nil {
				return err
			}
			r.NotificationState = state
			if err = s.save(ctx, tx, r); err != nil {
				return err
			}
		}
		return nil
	})
}
