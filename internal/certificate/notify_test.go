package certificate

import (
	"context"
	"database/sql"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/kongshan4219/stackpier/internal/certificate/issuance"
	"github.com/kongshan4219/stackpier/internal/certificate/material"
	"github.com/kongshan4219/stackpier/internal/clock"
)

func TestExpiryEventsAndIndependentDelivery(t *testing.T) {
	now := time.Date(2026, 9, 3, 2, 0, 0, 0, clock.Location())
	var sent []string
	s := fixture(t, Options{Now: func() time.Time { return now }, WebhookIDs: []string{"ops"}, Send: func(ctx context.Context, id, body string) string {
		if id != "ops" || strings.Contains(body, "token") || strings.Contains(body, "PRIVATE KEY") {
			t.Fatal("unsafe webhook")
		}
		sent = append(sent, body)
		if len(sent) == 1 {
			return "delivery_failed"
		}
		return ""
	}})
	ctx := t.Context()
	d := basicDefinition()
	addDefinition(t, s, d)
	if _, err := s.UpdateSettings(ctx, uuid.NewString(), SettingsInput{1, "02:00", []string{"ops"}}); err != nil {
		t.Fatal(err)
	}
	v := material.Version{ID: uuid.NewString(), NotAfter: now.Add(2 * day)}
	event := func(status, reason string, renew bool) {
		r := newRun("check", "scheduled")
		r.Status, r.Reason, r.Definition, r.Due = status, reason, d, renew
		r.CertificateID = &d.ID
		r.Stage = "preflight"
		if status == "succeeded" && renew {
			r.AfterVersionID = &v.ID
		}
		if err := s.transaction(ctx, func(tx *sql.Tx) error {
			if e := s.insert(ctx, tx, r, "", nil); e != nil {
				return e
			}
			if e := s.events(ctx, tx, r, &v); e != nil {
				return e
			}
			return s.save(ctx, tx, r)
		}); err != nil {
			t.Fatal(err)
		}
	}
	event("skipped", "", false)
	event("skipped", "", false)
	if e := s.deliver(ctx); e != nil {
		t.Fatal(e)
	}
	if e := s.deliver(ctx); e != sql.ErrNoRows {
		t.Fatalf("duplicate expiration: %v", e)
	}
	now = now.Add(time.Minute)
	if e := s.deliver(ctx); e != nil || len(sent) != 2 || !strings.Contains(sent[1], `"threshold":3`) {
		t.Fatalf("retry: %v %v", sent, e)
	}
	now = now.Add(day)
	for range 3 {
		event("failed", "dns_timeout", true)
	}
	for range 3 {
		if e := s.deliver(ctx); e != nil {
			t.Fatal(e)
		}
	}
	if e := s.deliver(ctx); e != sql.ErrNoRows {
		t.Fatalf("duplicate failure %v", e)
	}
	now = now.Add(day)
	event("succeeded", "", true)
	if e := s.deliver(ctx); e != nil {
		t.Fatal(e)
	}
	if len(sent) != 6 || !strings.Contains(sent[5], "published") {
		t.Fatalf("expected only new publication, got %v", sent)
	}
	if e := s.deliver(ctx); e != sql.ErrNoRows {
		t.Fatalf("old reminder emitted %v", e)
	}
}

func TestExpiryPerDestinationAndUnrelatedCleanup(t *testing.T) {
	ctx := t.Context()
	s := fixture(t, Options{WebhookIDs: []string{"first", "second"}})
	d := basicDefinition()
	addDefinition(t, s, d)
	v := material.Version{ID: uuid.NewString(), NotAfter: s.now().Add(6 * day)}
	check := func(reason string, cleanup bool) {
		r := newRun("check", "manual")
		r.Definition, r.CertificateID = d, &d.ID
		r.CleanupOnly, r.Reason, r.Status = cleanup, reason, "skipped"
		if reason != "" {
			r.Status = "failed"
			r.Due = true
		}
		if cleanup {
			r.Status = "succeeded"
			r.Stage = "cleanup"
		}
		if e := s.transaction(ctx, func(tx *sql.Tx) error {
			if e := s.insert(ctx, tx, r, "", nil); e != nil {
				return e
			}
			return s.events(ctx, tx, r, &v)
		}); e != nil {
			t.Fatal(e)
		}
	}
	for i, targets := range [][]string{{"first"}, {"first", "second"}} {
		if _, e := s.UpdateSettings(ctx, uuid.NewString(), SettingsInput{i + 1, "02:00", targets}); e != nil {
			t.Fatal(e)
		}
		check("", false)
	}
	check("dns_timeout", false)
	check("", true)
	var alerts, recovery int
	if e := s.db.QueryRow("SELECT sum(event='expiration'),sum(event='recovered') FROM certificate_notifications").Scan(&alerts, &recovery); e != nil || alerts != 2 || recovery != 0 {
		t.Fatalf("alerts %d recovery %d: %v", alerts, recovery, e)
	}
}

func TestUnknownOutcomeReconcileOnly(t *testing.T) {
	s := fixture(t, Options{})
	ctx := t.Context()
	d := basicDefinition()
	addDefinition(t, s, d)
	r := newRun("check", "manual")
	r.Definition = d
	r.CertificateID = &d.ID
	r.review("outcome_unknown")
	if err := s.transaction(ctx, func(tx *sql.Tx) error { return s.insert(ctx, tx, r, "", nil) }); err != nil {
		t.Fatal(err)
	}
	if _, e := s.Submit(ctx, uuid.NewString(), "retry", r.ID, Input{Revision: 1, Stage: r.Stage}); e == nil {
		t.Fatal("unknown replayed")
	}
	if _, e := s.Submit(ctx, uuid.NewString(), "reconcile", r.ID, Input{Revision: 1}); e != nil {
		t.Fatal(e)
	}
}

func TestFailedWebhookRetryDoesNotReopenOrder(t *testing.T) {
	now := clock.Now()
	sends := 0
	s := fixture(t, Options{Now: func() time.Time { return now }, WebhookIDs: []string{"ops"}, Send: func(context.Context, string, string) string {
		sends++
		if sends < 5 {
			return "timeout"
		}
		return ""
	}})
	ctx := t.Context()
	d := basicDefinition()
	addDefinition(t, s, d)
	if _, e := s.UpdateSettings(ctx, uuid.NewString(), SettingsInput{1, "02:00", []string{"ops"}}); e != nil {
		t.Fatal(e)
	}
	r := newRun("renew", "manual")
	r.Definition, r.CertificateID = d, &d.ID
	r.Status, r.Stage, r.AfterVersionID = "succeeded", "publish", optional(uuid.NewString())
	if e := s.transaction(ctx, func(tx *sql.Tx) error { return s.insert(ctx, tx, r, "", nil) }); e != nil {
		t.Fatal(e)
	}
	if e := s.finish(ctx, r); e != nil {
		t.Fatal(e)
	}
	for range 4 {
		if e := s.deliver(ctx); e != nil {
			t.Fatal(e)
		}
		now = now.Add(time.Hour)
	}
	old, e := s.RunDetail(ctx, r.ID)
	if e != nil || old.Status != "succeeded" || old.NotificationState != "failed" {
		t.Fatalf("publication changed: %+v %v", old, e)
	}
	key := uuid.NewString()
	if _, e = s.Submit(ctx, key, "retry", r.ID, Input{Revision: old.Revision, Stage: "notification"}); e != nil {
		t.Fatal(e)
	}
	receipt, e := s.Request(ctx, key)
	if e != nil {
		t.Fatal(e)
	}
	s.execute(ctx, *receipt.RunID)
	if e = s.deliver(ctx); e != nil {
		t.Fatal(e)
	}
	latest, e := s.RunDetail(ctx, *receipt.RunID)
	if e != nil || sends != 5 || latest.NotificationState != "sent" || latest.Stage != "notification" || latest.Status != "succeeded" {
		t.Fatalf("retried %+v %d %v", latest, sends, e)
	}
	old, e = s.RunDetail(ctx, r.ID)
	if e != nil || old.NotificationState != "sent" || len(old.RetryableStages) > 0 {
		t.Fatalf("stale publication notification: %+v %v", old, e)
	}
}

func TestSwitchDefaultPreservesZoneOverrides(t *testing.T) {
	d := basicDefinition()
	d.DefaultCredentialID = optional("one")
	d.DNSBindings = []issuance.Binding{{ZoneID: "a", CredentialID: "one"}, {ZoneID: "b", CredentialID: "two"}}
	if e := applyBindings(&d, Input{DefaultCredentialID: optional("three")}); e != nil {
		t.Fatal(e)
	}
	if len(d.DNSBindings) != 1 || d.DNSBindings[0].CredentialID != "two" || value(d.DefaultCredentialID) != "three" {
		t.Fatalf("lost override: %+v", d)
	}
}
