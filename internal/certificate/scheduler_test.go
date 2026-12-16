package certificate

import (
	"database/sql"
	"slices"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/kongshan4219/stackpier/internal/certificate/material"
	"github.com/kongshan4219/stackpier/internal/clock"
)

func TestWindowWakeAndRetryEligibility(t *testing.T) {
	ctx := t.Context()
	due := time.Date(2026, 10, 2, 16, 20, 30, 0, clock.Location())
	now := due.Add(-time.Nanosecond)
	s := fixture(t, Options{Now: func() time.Time { return now }})
	d := basicDefinition()
	d.AutoRenew, d.Source, d.AccountID = true, "acme", optional(uuid.NewString())
	if _, e := s.db.Exec("INSERT INTO certificate_accounts(id,name,environment,email,status,created_at,updated_at) VALUES(?,'test','production','test@example.org','active','','')", d.AccountID); e != nil {
		t.Fatal(e)
	}
	addDefinition(t, s, d)
	orig := newRun("issue", "manual")
	orig.CertificateID, orig.Status = &d.ID, "succeeded"
	if e := s.transaction(ctx, func(tx *sql.Tx) error { return s.insert(ctx, tx, orig, "", nil) }); e != nil {
		t.Fatal(e)
	}
	v := material.Version{ID: uuid.NewString(), Number: 1, Domains: d.domains(), NotBefore: due.Add(-20 * day), NotAfter: due.Add(10 * day)}
	if _, e := s.db.Exec("INSERT INTO certificate_versions(id,certificate_id,number,source,run_id,data_json,digest,identity,created_at) VALUES(?,?,1,'acme',?,?,'test','test',?)", v.ID, d.ID, orig.ID, encode(v), stamp(now)); e != nil {
		t.Fatal(e)
	}
	if _, e := s.db.Exec("UPDATE certificates SET current_version_id=? WHERE id=?", v.ID, d.ID); e != nil {
		t.Fatal(e)
	}
	daily, err := dailyCron("02:00")
	if err != nil {
		t.Fatal(err)
	}
	if _, e := s.db.Exec("UPDATE certificate_settings SET cursor=?", stamp(daily.AtOrBefore(now))); e != nil {
		t.Fatal(e)
	}
	if next := s.schedule(ctx); !next.Equal(due) {
		t.Fatalf("next wake %v, want %v", next, due)
	}
	now = due
	s.schedule(ctx)
	s.schedule(ctx)
	runs, total, e := s.Runs(ctx, Filter{Action: "check", Limit: 10})
	if e != nil || total != 1 || runs[0].Trigger != "scheduled" {
		t.Fatalf("window checks %v %v", runs, e)
	}
	r, e := readRun(ctx, s.db, runs[0].ID)
	if e != nil || !r.Due || r.Plan.AccountRevision != 1 {
		t.Fatalf("due snapshot %+v %v", r, e)
	}
	if _, e = s.Submit(ctx, uuid.NewString(), "check", d.ID, Input{Revision: 1}); e == nil {
		t.Fatal("manual overlap")
	}
	r.Stage = "order"
	r.fail("rate_limited", now, now.Add(2*time.Hour))
	if e = s.save(ctx, s.db, r); e != nil {
		t.Fatal(e)
	}
	if _, e = s.Submit(ctx, uuid.NewString(), "retry", r.ID, Input{Revision: r.Revision, Stage: "order"}); e == nil {
		t.Fatal("manually bypassed Retry-After")
	}
	now = now.Add(2 * time.Hour)
	s.schedule(ctx)
	s.schedule(ctx)
	attempts, total, e := s.Runs(ctx, Filter{Action: "retry", Limit: 10})
	if e != nil || total != 1 || value(attempts[0].ParentRunID) != r.ID {
		t.Fatalf("retry %v %v", attempts, e)
	}
	// A policy change after today's daily slot still wakes an overdue
	// certificate once, even when the window opened on an earlier day.
	if _, e = s.db.Exec("UPDATE certificate_runs SET status='skipped' WHERE status='pending'"); e != nil {
		t.Fatal(e)
	}
	now = now.Add(2 * day)
	if _, e = s.db.Exec("UPDATE certificates SET revision=revision+1,auto_renew=1"); e != nil {
		t.Fatal(e)
	}
	if _, e = s.db.Exec("UPDATE certificate_settings SET cursor=?", stamp(daily.AtOrBefore(now))); e != nil {
		t.Fatal(e)
	}
	s.schedule(ctx)
	s.schedule(ctx)
	checks, total, e := s.Runs(ctx, Filter{Action: "check", Limit: 10})
	if e != nil || total != 2 || checks[0].Status != "pending" {
		t.Fatalf("re-enabled auto-renew did not wake once: %+v %v", checks, e)
	}
}

func TestNotificationRetryCannotConsumeIssuanceRetry(t *testing.T) {
	ctx := t.Context()
	s := fixture(t, Options{})
	d := basicDefinition()
	addDefinition(t, s, d)
	r := newRun("issue", "manual")
	r.Definition, r.CertificateID = d, &d.ID
	r.Stage = "preflight"
	r.fail("provider_unavailable", s.now(), time.Time{})
	r.NotificationState = "failed"
	r.RetryableStages = append(r.RetryableStages, "notification")
	if e := s.transaction(ctx, func(tx *sql.Tx) error { return s.insert(ctx, tx, r, "", nil) }); e != nil {
		t.Fatal(e)
	}
	if _, e := s.Submit(ctx, uuid.NewString(), "retry", r.ID, Input{Revision: 1, Stage: "notification"}); e != nil {
		t.Fatal(e)
	}
	saved, e := s.RunDetail(ctx, r.ID)
	if e != nil || saved.NextRetryAt == nil || len(saved.RetryableStages) != 1 || saved.RetryableStages[0] != "preflight" {
		t.Fatalf("lost retry %+v %v", saved, e)
	}
}

func TestChangedPolicyDoesNotReopenOrBlockOldPreflight(t *testing.T) {
	now := clock.Now()
	s := fixture(t, Options{Now: func() time.Time { return now }})
	ctx := t.Context()
	d := basicDefinition()
	addDefinition(t, s, d)
	r := newRun("renew", "manual")
	r.Definition, r.CertificateID = d, &d.ID
	r.fail("provider_unavailable", now, time.Time{})
	if e := s.transaction(ctx, func(tx *sql.Tx) error { return s.insert(ctx, tx, r, "", nil) }); e != nil {
		t.Fatal(e)
	}
	if _, e := s.db.Exec("UPDATE certificates SET revision=revision+1"); e != nil {
		t.Fatal(e)
	}
	now = now.Add(2 * time.Hour)
	s.schedule(ctx)
	if waiting, e := waitingForProvider(ctx, s.db, d.ID); e != nil || waiting {
		t.Fatalf("stale backoff remains active: %v %v", waiting, e)
	}
	if _, total, e := s.Runs(ctx, Filter{Action: "retry", Limit: 10}); e != nil || total != 0 {
		t.Fatalf("replayed superseded retry %d %v", total, e)
	}
}

func TestChangedPolicyCannotBypassProviderTime(t *testing.T) {
	now := clock.Now()
	s := fixture(t, Options{Now: func() time.Time { return now }})
	ctx := t.Context()
	d := basicDefinition()
	d.Source = "acme"
	addDefinition(t, s, d)
	r := newRun("renew", "manual")
	r.Definition, r.CertificateID = d, &d.ID
	until := now.Add(3 * time.Hour)
	r.fail("rate_limited", now, until)
	if e := s.transaction(ctx, func(tx *sql.Tx) error { return s.insert(ctx, tx, r, "", nil) }); e != nil {
		t.Fatal(e)
	}
	if _, e := s.db.Exec("UPDATE certificates SET revision=2"); e != nil {
		t.Fatal(e)
	}
	s.schedule(ctx)
	if preview, e := s.Preview(ctx, "renew", d.ID, Input{Revision: 2}); e != nil || !slices.Contains(preview.Blockers, "rate_limited") {
		t.Fatalf("reached preflight while throttled %+v %v", preview, e)
	}
	now = until
	if waiting, e := waitingForProvider(ctx, s.db, d.ID); e != nil || waiting {
		t.Fatal("stale retry still active")
	}
}
