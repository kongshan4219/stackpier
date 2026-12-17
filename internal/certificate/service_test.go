package certificate

import (
	"database/sql"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/kongshan4219/stackpier/internal/apperr"
	"github.com/kongshan4219/stackpier/internal/certificate/issuance"
	"github.com/kongshan4219/stackpier/internal/certificate/issuance/issuancetest"
	"github.com/kongshan4219/stackpier/internal/clock"
	"github.com/kongshan4219/stackpier/internal/store"
)

func fixture(t *testing.T, opts Options) *Service {
	t.Helper()
	root := t.TempDir()
	db, e := store.Open(t.Context(), filepath.Join(root, "test.db"))
	if e != nil {
		t.Fatal(e)
	}
	t.Cleanup(func() { db.Close() })
	s := New(db, root, opts)
	if e = s.Initialize(); e != nil {
		t.Fatal(e)
	}
	return s
}

func addDefinition(t *testing.T, s *Service, d Definition) {
	t.Helper()
	_, e := s.db.Exec("INSERT INTO certificates(id,name,directory_name,source,auto_renew,account_id,config_json,created_at,updated_at) VALUES(?,?,?,?,?,?,?,?,?)", d.ID, d.Name, d.DirectoryName, d.Source, d.AutoRenew, d.AccountID, encode(d), stamp(s.now().Add(-7*day)), stamp(s.now()))
	if e != nil {
		t.Fatal(e)
	}
}

func basicDefinition() Definition {
	return Definition{ID: uuid.NewString(), Name: "example", DirectoryName: "example.org", Source: "import", PrimaryDomain: "example.org", Revision: 1, RenewBeforeDays: 15, KeyAlgorithm: "ec_p256", AdditionalDomains: []string{}, DNSBindings: []issuance.Binding{}}
}

func TestPendingChallengeAttention(t *testing.T) {
	s := fixture(t, Options{})
	d := basicDefinition()
	addDefinition(t, s, d)
	ctx := t.Context()
	r := newRun("issue", "manual")
	r.CertificateID, r.Definition, r.Status = &d.ID, d, "running"
	if err := s.transaction(ctx, func(tx *sql.Tx) error { return s.insert(ctx, tx, r, "", nil) }); err != nil {
		t.Fatal(err)
	}
	oid := uuid.NewString()
	if _, err := s.db.Exec("INSERT INTO certificate_orders(id,run_id,environment,status,created_at,updated_at) VALUES(?,?,'production','active','','')", oid, r.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.Exec("INSERT INTO certificate_challenges(id,order_id,credential_revision,zone_id,txt_name,status,created_at,updated_at) VALUES(?,?,1,'z','name','pending','','')", uuid.NewString(), oid); err != nil {
		t.Fatal(err)
	}
	for _, status := range []string{"running", "succeeded"} {
		r.Status = status
		if err := s.save(ctx, s.db, r); err != nil {
			t.Fatal(err)
		}
		v, err := s.Detail(ctx, d.ID)
		if err != nil || v.CleanupState != "pending" || v.NeedsAttention != (status != "running") {
			t.Errorf("%s: cleanup=%s attention=%v err=%v", status, v.CleanupState, v.NeedsAttention, err)
		}
	}
}

func TestRunPreservesStart(t *testing.T) {
	now := time.Now()
	s := fixture(t, Options{Now: func() time.Time { now = now.Add(time.Second); return now }})
	d := basicDefinition()
	addDefinition(t, s, d)
	ctx := t.Context()
	resp, err := s.Submit(ctx, uuid.NewString(), "check", d.ID, Input{Revision: 1})
	if err != nil {
		t.Fatal(err)
	}
	var receipt Request
	if err := json.Unmarshal(resp.Data, &receipt); err != nil {
		t.Fatal(err)
	}
	s.execute(ctx, *receipt.RunID)
	r, err := s.RunDetail(ctx, *receipt.RunID)
	if err != nil || r.StartedAt == nil || r.EndedAt == nil || !r.StartedAt.Before(*r.EndedAt) {
		t.Fatalf("start=%v end=%v err=%v", r.StartedAt, r.EndedAt, err)
	}
}

func TestAdmissionRestartPreviewAndDailyCursor(t *testing.T) {
	now := time.Date(2026, 8, 23, 4, 0, 0, 0, clock.Location())
	s := fixture(t, Options{Now: func() time.Time { return now }})
	d := basicDefinition()
	addDefinition(t, s, d)
	ctx := t.Context()
	key := uuid.NewString()
	in := Input{Revision: 1, Name: optional("new")}
	p, err := s.Preview(ctx, "configure", d.ID, in)
	if err != nil || p.ConfirmToken == "" {
		t.Fatalf("preview: %+v %v", p, err)
	}
	in.ConfirmToken = p.ConfirmToken
	now = p.ExpiresAt
	if _, err = s.Submit(ctx, key, "configure", d.ID, in); err == nil {
		t.Fatal("accepted expired preview")
	}
	resp, err := s.Submit(ctx, uuid.NewString(), "check", d.ID, Input{Revision: 1})
	if err != nil {
		t.Fatal(err)
	}
	var receipt Request
	if e := json.Unmarshal(resp.Data, &receipt); e != nil {
		t.Fatal(e)
	}
	_, err = s.Submit(ctx, uuid.NewString(), "check", d.ID, Input{Revision: 1})
	var ae *apperr.AppError
	if !errors.As(err, &ae) || ae.Status != 409 || !strings.Contains(encode(ae.Details), *receipt.RunID) {
		t.Fatalf("busy: %v", err)
	}
	s.schedule(ctx)
	now = now.Add(-3 * day)
	s.schedule(ctx)
	s = New(s.db, filepath.Dir(s.files.Paths("example.org").Directory)+"/..", s.opts)
	s.execute(ctx, *receipt.RunID)
	run, e := s.RunDetail(ctx, *receipt.RunID)
	if e != nil || run.Status != "skipped" || run.EndedAt == nil {
		t.Fatalf("restart: %+v %v", run, e)
	}
	list, total, e := s.Runs(ctx, Filter{Limit: 10})
	if e != nil || total != 2 || len(list) != 2 {
		t.Fatalf("extra daily check on clock rollback: %+v %v", list, e)
	}
	now = now.Add(3 * day)
	in.ConfirmToken = ""
	p, e = s.Preview(ctx, "configure", d.ID, in)
	if e != nil {
		t.Fatal(e)
	}
	in.ConfirmToken = p.ConfirmToken
	if _, e = s.Submit(ctx, key, "configure", d.ID, in); e != nil {
		t.Fatal(e)
	}
	if _, e = s.Submit(ctx, uuid.NewString(), "configure", d.ID, in); e == nil {
		t.Fatal("stale revision accepted")
	}
}

func TestAccountConcurrentAdmission(t *testing.T) {
	provider := issuancetest.New(t)
	s := fixture(t, Options{Issuance: provider.Options(), Roots: provider.Roots})
	key := uuid.NewString()
	in := issuance.AccountInput{Name: optional("account"), Email: optional("test@example.org"), TermsURL: issuancetest.Terms, Environment: "production"}
	ctx := t.Context()
	var group sync.WaitGroup
	for range 5 {
		group.Go(func() {
			if _, e := s.Account(ctx, key, "account_register", "", in); e != nil {
				t.Error(e)
			}
		})
	}
	group.Wait()
	entries, e := os.ReadDir(filepath.Join(filepath.Dir(s.files.Paths("example.org").Directory), ".accounts"))
	if e != nil || len(entries) != 1 {
		t.Fatalf("unowned account keys %d: %v", len(entries), e)
	}
	result, e := s.Request(ctx, key)
	if e != nil || result.Status != 202 {
		t.Fatalf("receipt %+v %v", result, e)
	}
	s.execute(ctx, *result.RunID)
	account, e := s.issuer.GetAccount(ctx, *result.ResourceID)
	if e != nil || account.Status != "active" {
		t.Fatalf("account: %+v %v", account, e)
	}
	if provider.Calls["/new-account"] != 1 {
		t.Fatalf("duplicate registration %v", provider.Calls)
	}
}

func TestPausedWithoutProvider(t *testing.T) {
	s := fixture(t, Options{})
	d := basicDefinition()
	d.Source = "acme"
	d.AutoRenew = true
	d.AccountID = optional(uuid.NewString())
	_, e := s.db.Exec("INSERT INTO certificate_accounts(id,name,environment,email,status,created_at,updated_at) VALUES(?,'x','production','x@example.org','disabled','','')", d.AccountID)
	if e != nil {
		t.Fatal(e)
	}
	addDefinition(t, s, d)
	off := false
	in := Input{Revision: 1, AutoRenew: &off}
	p, e := s.Preview(t.Context(), "configure", d.ID, in)
	if e != nil {
		t.Fatal(e)
	}
	in.ConfirmToken = p.ConfirmToken
	if _, e = s.Submit(t.Context(), uuid.NewString(), "configure", d.ID, in); e != nil {
		t.Fatal(e)
	}
	v, e := s.Detail(t.Context(), d.ID)
	if e != nil || v.AutoRenew || v.RenewalState != "paused" {
		t.Fatalf("%+v %v", v, e)
	}
}

func TestPlatformRestoreFreezesExternalWriteAndReusesReceipt(t *testing.T) {
	ctx := t.Context()
	s := fixture(t, Options{})
	d := basicDefinition()
	addDefinition(t, s, d)
	key := uuid.NewString()
	reply, err := s.Submit(ctx, key, "check", d.ID, Input{Revision: 1})
	if err != nil {
		t.Fatal(err)
	}
	dir := filepath.Dir(filepath.Dir(s.files.Paths(d.DirectoryName).Directory))
	for range 2 {
		if err = PauseRestored(ctx, s.db, dir); err != nil {
			t.Fatal(err)
		}
	}
	restored := New(s.db, dir, s.opts)
	old, err := restored.Submit(ctx, key, "check", d.ID, Input{Revision: 1})
	if err != nil || string(old.Data) != string(reply.Data) {
		t.Fatalf("unexpected replay %s %v", old.Data, err)
	}
	receipt, err := restored.Request(ctx, key)
	if err != nil || receipt.RunID == nil {
		t.Fatal(err)
	}
	restored.execute(ctx, *receipt.RunID)
	run, err := restored.RunDetail(ctx, *receipt.RunID)
	if err != nil || run.Status != "needs_review" || run.NextRetryAt != nil || len(run.RetryableStages) != 0 {
		t.Fatalf("stale snapshot replayed %+v %v", run, err)
	}
	summary, err := restored.Detail(ctx, d.ID)
	if err != nil || !summary.NeedsAttention {
		t.Fatalf("pending review hidden: %+v %v", summary, err)
	}
	// The next ordinary check must not silently clear a still unresolved
	// external operation.
	restored.schedule(ctx)
	queued, e := ids(ctx, s.db, "SELECT id FROM certificate_runs WHERE status='pending'")
	if e != nil {
		t.Fatal(e)
	}
	for _, id := range queued {
		restored.execute(ctx, id)
	}
	summary, err = restored.Detail(ctx, d.ID)
	if err != nil || !summary.NeedsAttention {
		t.Fatalf("pending review hidden after check: %+v %v", summary, err)
	}
	// A manually reconciled preflight must neither create an order nor
	// keep a certificate with no outstanding work permanently blocked.
	if _, err = restored.Submit(ctx, uuid.NewString(), "reconcile", run.ID, Input{Revision: run.Revision}); err != nil {
		t.Fatal(err)
	}
	queued, e = ids(ctx, s.db, "SELECT id FROM certificate_runs WHERE status='pending'")
	if e != nil || len(queued) != 1 {
		t.Fatalf("reconcile missing %v %v", queued, e)
	}
	restored.execute(ctx, queued[0])
	if blocked, e := pending(ctx, s.db, d.ID); e != nil || blocked {
		t.Fatalf("unresolved empty preflight %v %v", blocked, e)
	}
}

func TestDeniedPreflightDoesNotLockConfiguration(t *testing.T) {
	ctx := t.Context()
	s := fixture(t, Options{})
	d := basicDefinition()
	addDefinition(t, s, d)
	r := newRun("check", "scheduled")
	r.CertificateID, r.Definition, r.Due = &d.ID, d, true
	s.providerBlocked(ctx, r, "credential_denied")
	if err := s.transaction(ctx, func(tx *sql.Tx) error { return s.insert(ctx, tx, r, "", nil) }); err != nil {
		t.Fatal(err)
	}
	if blocked, e := pending(ctx, s.db, d.ID); e != nil || blocked || r.Status != "failed" {
		t.Fatalf("blocked on rejected preflight %+v %v", r.Run, e)
	}
	if _, err := s.db.Exec("INSERT INTO certificate_orders(id,run_id,environment,status,created_at,updated_at) VALUES(?,?,'production','creating','','')", uuid.NewString(), r.ID); err != nil {
		t.Fatal(err)
	}
	s.providerBlocked(ctx, r, "credential_denied")
	if r.Status != "needs_review" {
		t.Fatal("unresolved order treated as terminal")
	}
}

func TestManualReconcileRestoredOrderAfterRotation(t *testing.T) {
	ctx := t.Context()
	s := fixture(t, Options{})
	d := basicDefinition()
	account, credential, order := uuid.NewString(), uuid.NewString(), uuid.NewString()
	d.Source, d.AccountID, d.AutoRenew = "acme", &account, true
	d.DNSBindings = []issuance.Binding{{ZoneID: "one", ZoneName: "example.org", CredentialID: credential, CredentialRevision: 1, Domains: d.domains()}}
	if err := s.files.SaveKey("account", account, []byte("test")); err != nil {
		t.Fatal(err)
	}
	if err := s.files.SaveKey("order", order, []byte("test")); err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.Exec("INSERT INTO certificate_accounts(id,name,environment,email,status,created_at,updated_at) VALUES(?,'test','production','test@example.org','active','','')", account); err != nil {
		t.Fatal(err)
	}
	token, err := s.files.Seal("cloudflare", credential, []byte("test"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err = s.db.Exec("INSERT INTO cloudflare_credentials(id,name,token,created_at,updated_at) VALUES(?,'test',?,'','')", credential, token); err != nil {
		t.Fatal(err)
	}
	addDefinition(t, s, d)
	orig := newRun("check", "scheduled")
	orig.Definition, orig.CertificateID, orig.AccountID, orig.Identity, orig.Due = d, &d.ID, &account, "old-directory", true
	orig.Plan = issuance.Plan{AccountID: account, Environment: "production", AccountRevision: 1, Domains: d.domains(), KeyAlgorithm: d.KeyAlgorithm, Bindings: d.DNSBindings}
	orig.Stage = "order"
	orig.fail("provider_unavailable", s.now(), time.Time{})
	if err = s.transaction(ctx, func(tx *sql.Tx) error { return s.insert(ctx, tx, orig, "", nil) }); err != nil {
		t.Fatal(err)
	}
	if _, err = s.db.Exec("INSERT INTO certificate_orders(id,run_id,account_id,environment,order_url,status,created_at,updated_at) VALUES(?,?,?,'production','https://example.org/order/1','active','','')", order, orig.ID, account); err != nil {
		t.Fatal(err)
	}
	dir := filepath.Dir(filepath.Dir(s.files.Paths(d.DirectoryName).Directory))
	for range 2 {
		if err = PauseRestored(ctx, s.db, dir); err != nil {
			t.Fatal(err)
		}
	}
	frozen, err := readRun(ctx, s.db, orig.ID)
	if err != nil || frozen.Status != "needs_review" || frozen.NextRetryAt != nil {
		t.Fatalf("not frozen %+v %v", frozen, err)
	}
	if _, err = s.db.Exec("UPDATE cloudflare_credentials SET revision=2,enabled=0"); err != nil {
		t.Fatal(err)
	}
	if _, err = s.Submit(ctx, uuid.NewString(), "reconcile", orig.ID, Input{Revision: frozen.Revision}); err == nil {
		t.Fatal("disabled token accepted")
	}
	if _, err = s.db.Exec("UPDATE cloudflare_credentials SET revision=3,enabled=1"); err != nil {
		t.Fatal(err)
	}
	if _, err = s.db.Exec("UPDATE certificate_accounts SET revision=2"); err != nil {
		t.Fatal(err)
	}
	key := uuid.NewString()
	if _, err = s.Submit(ctx, key, "reconcile", orig.ID, Input{Revision: frozen.Revision}); err != nil {
		t.Fatal(err)
	}
	result, err := s.Request(ctx, key)
	if err != nil {
		t.Fatal(err)
	}
	ready, err := readRun(ctx, s.db, *result.RunID)
	if err != nil {
		t.Fatal(err)
	}
	_, identity, err := s.files.Inspect(ctx, d.ID, d.DirectoryName)
	if err != nil {
		t.Fatal(err)
	}
	if !ready.VerifyOnly || ready.Identity != identity || ready.Definition.AutoRenew || ready.Definition.Revision != 2 || ready.OriginalID != orig.ID {
		t.Fatalf("restore not rebound %+v", ready)
	}
	orig.Plan.AccountRevision = 2
	orig.Plan.Bindings[0].CredentialRevision = 3
	if encode(ready.Plan) != encode(orig.Plan) {
		t.Fatalf("plan changed %+v", ready.Plan)
	}
	frozen, err = readRun(ctx, s.db, orig.ID)
	if err != nil || frozen.Plan.Bindings[0].CredentialRevision != 1 {
		t.Fatal("original evidence overwritten")
	}
}

func TestCleanupHonorsProviderBackoff(t *testing.T) {
	s := fixture(t, Options{})
	d := basicDefinition()
	addDefinition(t, s, d)
	ctx := t.Context()
	r := newRun("issue", "manual")
	r.Definition, r.CertificateID = d, &d.ID
	r.Stage, r.CleanupState = "publish", "pending"
	until := s.now().Add(10 * time.Hour)
	r.ProviderNotBefore = until
	s.published(r, uuid.NewString(), nil)
	if r.NextRetryAt == nil || r.NextRetryAt.Before(until) {
		t.Errorf("lost Retry-After %+v", r.Run)
	}
	if err := s.transaction(ctx, func(tx *sql.Tx) error { return s.insert(ctx, tx, r, "", nil) }); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Submit(ctx, uuid.NewString(), "retry", r.ID, Input{Revision: r.Revision, Stage: "cleanup"}); err == nil {
		t.Fatal("manual cleanup bypassed Retry-After")
	}
}

func TestFailuresKeepCleanupAndPublicationIndependent(t *testing.T) {
	s := fixture(t, Options{})
	r := newRun("renew", "manual")
	r.Status = "running"
	r.Stage = "publish"
	vid := uuid.NewString()
	s.published(r, vid, errors.New("remove old staging failed"))
	if value(r.AfterVersionID) != vid || r.NextRetryAt == nil || r.Status != "succeeded" || r.Reason != "file_cleanup_failed" {
		t.Errorf("committed publication was rolled back in run: %+v", r.Run)
	}
	r = newRun("issue", "manual")
	r.Stage = "issuance"
	d := basicDefinition()
	addDefinition(t, s, d)
	r.Definition, r.CertificateID = d, &d.ID
	r.Status, r.Reason, r.CleanupState = "failed", "ca_rejected", "pending"
	if e := s.transaction(t.Context(), func(tx *sql.Tx) error { return s.insert(t.Context(), tx, r, "", nil) }); e != nil {
		t.Fatal(e)
	}
	if e := s.finish(t.Context(), r); e != nil {
		t.Fatal(e)
	}
	saved, e := s.RunDetail(t.Context(), r.ID)
	if e != nil || saved.Status != "failed" || saved.Reason != "ca_rejected" || saved.Stage != "cleanup" || saved.NextRetryAt == nil {
		t.Fatalf("failed order lost cleanup: %+v %v", saved, e)
	}
}
