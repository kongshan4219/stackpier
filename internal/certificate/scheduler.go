package certificate

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/kongshan4219/stackpier/internal/apperr"
	"github.com/kongshan4219/stackpier/internal/certificate/issuance"
)

func (s *Service) checkRun(ctx context.Context, id, trigger string) (*execution, error) {
	c, err := readRecord(ctx, s.db, id)
	if err != nil {
		return nil, err
	}
	r := newRun("check", trigger)
	r.Definition = c.Definition
	r.CertificateID = &c.ID
	r.AccountID = c.AccountID
	r.BeforeVersionID = c.Current
	_, r.Identity, _ = s.files.Inspect(ctx, id, c.DirectoryName)
	if c.Source == "acme" && c.AutoRenew && c.Current != nil {
		v, e := s.Version(ctx, id, *c.Current)
		if e == nil {
			r.Due = !s.now().Before(renewAt(v.NotBefore, v.NotAfter, c.RenewBeforeDays))
		}
	}
	return r, nil
}

func (s *Service) admitCheck(ctx context.Context, tx *sql.Tx, r *execution, key string) error {
	id := *r.CertificateID
	if e := idle(ctx, tx, "certificate", id); e != nil {
		var ae *apperr.AppError
		if key == "" || !errors.As(e, &ae) {
			return e
		}
		now := s.now()
		r.Status, r.Reason, r.EndedAt = "skipped", "busy", &now
		r.Due = false
		return s.insert(ctx, tx, r, key, nil)
	}
	c, e := readRecord(ctx, tx, id)
	if e != nil {
		return e
	}
	if r.Definition.Revision != c.Revision || value(c.Current) != value(r.BeforeVersionID) {
		return conflict("revision")
	}
	if r.Due {
		unresolved, err := pending(ctx, tx, id)
		if err != nil {
			return err
		}
		waiting, err := waitingForProvider(ctx, tx, id)
		if err != nil {
			return err
		}
		until, err := providerLimit(ctx, tx, id, s.now())
		if err != nil {
			return err
		}
		if unresolved || waiting || c.Pending != nil || !until.IsZero() {
			r.Due = false
			r.Reason = "operation_pending"
		} else {
			// Freeze identity revisions locally. Network preflight belongs to the worker.
			plan := issuance.Plan{AccountID: value(c.AccountID), Domains: c.domains(), KeyAlgorithm: c.KeyAlgorithm, Bindings: c.DNSBindings}
			if err = freezeRevisions(ctx, tx, &plan); err != nil {
				return err
			}
			r.Plan = plan
		}
	}
	return s.insert(ctx, tx, r, key, nil)
}

func freezeRevisions(ctx context.Context, tx *sql.Tx, plan *issuance.Plan) error {
	var environment string
	if err := tx.QueryRowContext(ctx, "SELECT revision,environment FROM certificate_accounts WHERE id=?", plan.AccountID).Scan(&plan.AccountRevision, &environment); err != nil {
		return err
	}
	if plan.Environment != "" && plan.Environment != environment {
		return conflict("account_changed")
	}
	plan.Environment = environment
	for i, b := range plan.Bindings {
		if err := tx.QueryRowContext(ctx, "SELECT revision FROM cloudflare_credentials WHERE id=?", b.CredentialID).Scan(&plan.Bindings[i].CredentialRevision); err != nil {
			return err
		}
	}
	return nil
}

func (s *Service) enter() (func(), bool) {
	if s.opts.Enter == nil {
		return func() {}, true
	}
	return s.opts.Enter()
}

// A single dispatcher owns the in-memory running set. A process exit leaves
// pending/running rows durable, so restart uses the same run and order IDs.
func (s *Service) Run(ctx context.Context) {
	var wg sync.WaitGroup
	defer wg.Wait()
	active := map[string]bool{}
	done := make(chan string, s.opts.Concurrency)
	tick := time.NewTicker(time.Second)
	defer tick.Stop()
	wg.Go(func() { s.notify(ctx) })
	var next time.Time
	for ctx.Err() == nil {
		leave, ok := s.enter()
		if ok {
			if !s.now().Before(next) || next.Sub(s.now()) > time.Minute {
				next = s.schedule(ctx)
			}
			if len(active) < s.opts.Concurrency {
				queue, _ := ids(ctx, s.db, "SELECT id FROM certificate_runs WHERE status IN ('pending','running') ORDER BY rowid LIMIT ?", s.opts.Concurrency)
				for _, id := range queue {
					if len(active) >= s.opts.Concurrency {
						break
					}
					if active[id] {
						continue
					}
					release, ok := s.enter()
					if !ok {
						break
					}
					active[id] = true
					wg.Go(func() {
						defer release()
						s.execute(ctx, id)
						done <- id
					})
				}
			}
			leave()
		}
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		case <-s.wake:
			next = time.Time{}
		case id := <-done:
			delete(active, id)
			next = time.Time{}
		}
	}
}

func (s *Service) schedule(ctx context.Context) time.Time {
	now := s.now()
	next := now.Add(time.Minute)
	var at, cursor string
	var revision int
	if err := s.db.QueryRowContext(ctx, "SELECT check_time,cursor,revision FROM certificate_settings").Scan(&at, &cursor, &revision); err != nil {
		return next
	}
	cron, err := dailyCron(at)
	if err != nil {
		return next
	}
	slot := cron.AtOrBefore(now)
	next = earlier(next, cron.Next(now))
	daily := stamp(slot) > cursor
	// Expire superseded preflights before applying a revised renewal policy.
	// A real order, file operation and cleanup each keep their own evidence.
	_, err = s.db.ExecContext(ctx, `UPDATE certificate_runs AS r SET revision=revision+1,
 data_json=json_set(data_json,'$.next_retry_at',NULL,'$.revision',revision+1,'$.retryable_stages',
 CASE WHEN json_extract(data_json,'$.notification_state')='failed' THEN json_array('notification') ELSE json_array() END),updated_at=?
 WHERE json_extract(data_json,'$.next_retry_at') IS NOT NULL
 AND stage NOT IN ('cleanup','notification','publish')
 AND EXISTS(SELECT 1 FROM certificates c WHERE c.id=r.certificate_id AND (c.revision<>json_extract(r.data_json,'$.Definition.revision') OR c.current_version_id IS NOT r.before_version_id))
 AND NOT EXISTS(SELECT 1 FROM certificate_orders o WHERE o.run_id=json_extract(r.data_json,'$.OriginalID'))
 AND NOT EXISTS(SELECT 1 FROM certificate_file_operations f WHERE f.run_id=json_extract(r.data_json,'$.OriginalID'))`, stamp(now))
	if err != nil {
		return next
	}
	all, err := ids(ctx, s.db, "SELECT id FROM certificates ORDER BY id")
	if err != nil {
		return next
	}
	complete := true
	for _, id := range all {
		c, e := readRecord(ctx, s.db, id)
		if e != nil {
			complete = false
			continue
		}
		scheduled := daily && !slot.Before(c.CreatedAt)
		due := slot
		if c.Current != nil && c.Source == "acme" && c.AutoRenew {
			v, e := s.Version(ctx, id, *c.Current)
			if e == nil {
				window := renewAt(v.NotBefore, v.NotAfter, c.RenewBeforeDays)
				if now.Before(window) {
					next = earlier(next, window)
				} else if stamp(now) >= cursor {
					// A revised policy already inside the window must run now,
					// even if today's daily slot was consumed. Use one key
					// when both the slot and window are overdue.
					if window.After(slot) {
						due = window
					}
					scheduled = true
				}
			}
		}
		if scheduled {
			key := fmt.Sprintf("%s/%d/%d/%s/%s", id, c.Revision, revision, value(c.Current), stamp(due))
			if c.AutoRenew && c.Source == "acme" {
				until, e := providerLimit(ctx, s.db, id, now)
				if e != nil {
					complete = false
					continue
				}
				if !until.IsZero() {
					next = earlier(next, until)
					// Keep daily expiration reminders active during a hold,
					// without consuming the next eligible renewal.
					if !daily {
						continue
					}
					key += "/held"
				}
			}
			var exists bool
			if err = s.db.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM certificate_runs WHERE schedule_key=?)", key).Scan(&exists); err != nil {
				complete = false
				continue
			}
			if !exists {
				r, e := s.checkRun(ctx, id, "scheduled")
				if e == nil {
					e = s.transaction(ctx, func(tx *sql.Tx) error { return s.admitCheck(ctx, tx, r, key) })
				}
				if e != nil {
					complete = false
				}
			}
		}
	}
	if daily && complete {
		_, _ = s.db.ExecContext(ctx, "UPDATE certificate_settings SET cursor=? WHERE revision=? AND cursor<?", stamp(slot), revision, stamp(slot))
	}
	retryIDs, _ := ids(ctx, s.db, `SELECT id FROM certificate_runs WHERE json_extract(data_json,'$.next_retry_at') IS NOT NULL ORDER BY rowid`)
	for _, id := range retryIDs {
		r, e := readRun(ctx, s.db, id)
		if e != nil || r.NextRetryAt == nil {
			continue
		}
		if now.Before(*r.NextRetryAt) {
			next = earlier(next, *r.NextRetryAt)
			continue
		}
		ch, e := s.resume(ctx, r, "retry", "scheduled", r.Stage)
		if e == nil {
			_ = s.transaction(ctx, ch.apply)
		}
	}
	return next
}

func earlier(a, b time.Time) time.Time {
	if b.Before(a) {
		return b
	}
	return a
}

func (s *Service) transaction(ctx context.Context, fn func(*sql.Tx) error) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err = fn(tx); err != nil {
		return err
	}
	return tx.Commit()
}
