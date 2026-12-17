package issuance_test

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"io"
	"net"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/kongshan4219/stackpier/internal/certificate/issuance"
	"github.com/kongshan4219/stackpier/internal/cloudflare"
)

func (f *fixture) credential(t *testing.T, token string) string {
	t.Helper()
	c, apply, err := f.Credentials.Prepare(t.Context(), "", cloudflare.Input{Name: &token, APIToken: &token})
	if err != nil {
		t.Fatal(err)
	}
	f.apply(t, apply)
	return c.ID
}
func (f *fixture) plan(t *testing.T) issuance.Plan {
	t.Helper()
	id := f.account(t)
	if err := f.ContinueAccount(t.Context(), id); err != nil {
		t.Fatal(err)
	}
	first, second := f.credential(t, "first"), f.credential(t, "second")
	plan, err := f.Preflight(t.Context(), id, first, []string{"EXAMPLE.org.", "*.example.org", "other.org", "api.other.org"}, "ec_p256", []issuance.Binding{{ZoneID: "zone2", CredentialID: second}})
	if err != nil || len(plan.Bindings) != 2 || plan.Bindings[0].CredentialID != first || plan.Bindings[1].CredentialID != second || f.p.Writes != 0 || f.p.Calls["/new-order"] != 0 {
		t.Fatalf("preflight %+v: %v", plan, err)
	}
	return plan
}
func (f *fixture) run(t *testing.T, id string) {
	t.Helper()
	_, err := f.db.Exec("INSERT INTO certificate_runs(id,action,trigger,stage,status,created_at,updated_at) VALUES(?,'issue','manual','order','running','','')", id)
	if err != nil {
		t.Fatal(err)
	}
}
func TestDelegationStopsPreflight(t *testing.T) {
	f := setup(t)
	plan := f.plan(t)
	f.p.Delegated["_acme-challenge.api.other.org"] = "unseen"
	_, err := f.Preflight(t.Context(), plan.AccountID, "", plan.Domains, plan.KeyAlgorithm, plan.Bindings)
	if err == nil {
		t.Fatal("would have used an invisible child's parent")
	}
}
func TestCrossZoneIssuanceAndPreciseCleanup(t *testing.T) {
	f := setup(t)
	plan := f.plan(t)
	f.run(t, "run")
	f.p.Records["external"] = map[string]any{"id": "external", "name": "_acme-challenge.example.org", "type": "TXT", "content": "retain"}
	f.p.Reuse["api.other.org"] = true
	f.p.LoseCreation = true
	f.p.LoseDelete = true
	r, err := f.Issue(t.Context(), "run", plan, nil)
	if err != nil {
		t.Fatalf("issue %v: %v, calls %v", r.Reason, err, f.p.Calls)
	}
	pair, err := tls.X509KeyPair([]byte(r.FullchainPEM), []byte(r.PrivateKeyPEM))
	if err != nil {
		t.Fatal(err)
	}
	inter := x509.NewCertPool()
	if cert, err := x509.ParseCertificate(pair.Certificate[1]); err == nil {
		inter.AddCert(cert)
	}
	if _, err := pair.Leaf.Verify(x509.VerifyOptions{Roots: f.p.Roots, Intermediates: inter}); err != nil {
		t.Fatal(err)
	}
	if len(pair.Leaf.DNSNames) != 4 || f.p.Writes != 3 || f.p.Peak != 4 || len(f.p.Records) != 1 || f.p.Records["external"] == nil || r.CleanupState != "completed" {
		t.Fatalf("writes %d, peak %d, remaining %v, cleanup %s", f.p.Writes, f.p.Peak, f.p.Records, r.CleanupState)
	}
}
func TestRecoverProtocolInterruptions(t *testing.T) {
	for _, path := range []string{"/new-order", "/order/1/accept/0", "/order/1/finalize", "/order/1/cert"} {
		t.Run(path, func(t *testing.T) {
			f := setup(t)
			plan := f.plan(t)
			plan.KeyAlgorithm = "rsa_2048"
			f.run(t, "original")
			f.p.Drop[path] = 1
			r, err := f.Issue(t.Context(), "original", plan, nil)
			if err == nil || r.Reason != "outcome_unknown" {
				t.Fatalf("unexpected response %v: %v", r.Reason, err)
			}
			resume := issuance.New(f.db, f.v, f.p.Options())
			r, err = resume.Issue(t.Context(), "original", plan, nil)
			if f.p.Calls["/new-order"] != 1 || f.p.Calls["/order/1/finalize"] > 1 || f.p.Calls["/order/1/accept/0"] > 1 {
				t.Fatalf("write replay %v", f.p.Calls)
			}
			if path == "/new-order" {
				if err == nil || r.Reason != "outcome_unknown" {
					t.Fatal("order blindly recreated")
				}
			} else {
				if err != nil || r.CleanupState != "completed" {
					t.Fatalf("unable to recover: %v %v", err, f.p.Calls)
				}
				if _, err := tls.X509KeyPair([]byte(r.FullchainPEM), []byte(r.PrivateKeyPEM)); err != nil {
					t.Fatal(err)
				}
			}
		})
	}
}
func TestIndependentCleanupRefusesExternalEdits(t *testing.T) {
	f := setup(t)
	plan := f.plan(t)
	f.run(t, "run")
	f.p.DenyDelete = true
	result, err := f.Issue(t.Context(), "run", plan, nil)
	if err != nil || result.CleanupState != "pending" || result.FullchainPEM == "" {
		t.Fatalf("issuance failed %s: %v", result.CleanupState, err)
	}
	f.p.DenyDelete = false
	f.p.Records["r1"]["comment"] = "external-change"
	state, err := f.Cleanup(t.Context(), "run")
	if err == nil || state != "needs_review" || len(f.p.Records) != 1 || f.p.Records["r1"] == nil || f.p.Calls["/new-order"] != 1 {
		t.Fatalf("unsafe cleanup %s: %v", state, err)
	}
}

type failingDNS struct {
	issuance.DNS
	err error
}

func (d failingDNS) TXT(context.Context, string, cloudflare.Zone) ([]string, error) {
	return nil, d.err
}

func TestDNSQueryFailures(t *testing.T) {
	for reason, cause := range map[string]error{
		"dns_query_timeout": &net.DNSError{IsTimeout: true},
		"dns_query_failed":  &net.DNSError{Err: "private detail"},
		"dns_timeout":       &net.DNSError{IsNotFound: true},
	} {
		t.Run(reason, func(t *testing.T) {
			f := setup(t)
			plan := f.plan(t)
			f.run(t, "run")
			opts := f.p.Options()
			opts.DNS = failingDNS{opts.DNS, cause}
			r, err := issuance.New(f.db, f.v, opts).Issue(t.Context(), "run", plan, nil)
			if err == nil || err.Error() != reason || r.Reason != reason || len(f.p.Records) != 0 {
				t.Fatalf("reason=%s err=%v cleanup=%s", r.Reason, err, r.CleanupState)
			}
		})
	}
}

func TestPropagationDeadlineAndOrderReuse(t *testing.T) {
	f := setup(t)
	plan := f.plan(t)
	f.run(t, "run")
	f.p.Hidden = true
	f.p.Reuse["api.other.org"] = true
	f.p.Reuse["other.org"] = true
	opts := f.p.Options()
	var total time.Duration
	opts.Wait = func(ctx context.Context, d time.Duration) error {
		if total == 0 && d != 3*time.Second || d > 15*time.Second {
			t.Errorf("delay %s", d)
		}
		total += d
		return ctx.Err()
	}
	r, err := issuance.New(f.db, f.v, opts).Issue(t.Context(), "run", plan, nil)
	if err == nil || r.Reason != "dns_timeout" || total != 5*time.Minute || len(f.p.Records) != 0 {
		t.Fatalf("bad timeout %v %v %s", err, total, r.CleanupState)
	}
	f.p.Hidden = false
	r, err = f.Issue(t.Context(), "run", plan, nil)
	if err != nil || f.p.Calls["/new-order"] != 1 {
		t.Fatalf("new order %s %v", r.Reason, err)
	}
}
func TestConcurrentSharedValue(t *testing.T) {
	f := setup(t)
	plan := f.plan(t)
	for _, name := range []string{"a", "b"} {
		f.run(t, name)
	}
	ready := make(chan struct{}, 2)
	resume := make(chan struct{})
	opts := f.p.Options()
	opts.Wait = func(ctx context.Context, d time.Duration) error {
		ready <- struct{}{}
		<-resume
		return ctx.Err()
	}
	f.p.Reuse["api.other.org"] = true
	f.p.Reuse["other.org"] = true
	engine := issuance.New(f.db, f.v, opts)
	done := make(chan error, 2)
	for _, name := range []string{"a", "b"} {
		go func() { _, err := engine.Issue(t.Context(), name, plan, nil); done <- err }()
	}
	for range 2 {
		select {
		case <-ready:
		case err := <-done:
			t.Fatal(err)
		case <-time.After(5 * time.Second):
			t.Fatal("blocked")
		}
	}
	close(resume)
	for range 2 {
		if err := <-done; err != nil {
			t.Fatal(err)
		}
	}
	for _, name := range []string{"a", "b"} {
		if _, err := engine.Cleanup(t.Context(), name); err != nil {
			t.Fatal(err)
		}
	}
	if f.p.Writes != 2 || len(f.p.Records) != 0 {
		t.Fatalf("writes %d records %v", f.p.Writes, f.p.Records)
	}
}
func TestWrongSANIsRejected(t *testing.T) {
	f := setup(t)
	plan := f.plan(t)
	f.run(t, "r")
	f.p.WrongSAN = true
	result, err := f.Issue(t.Context(), "r", plan, nil)
	if err == nil || result.Reason != "invalid_material" || result.FullchainPEM != "" {
		t.Fatalf("%v %v", result.Reason, err)
	}
}
func TestDeletionInterruptionMustRecheckID(t *testing.T) {
	f := setup(t)
	plan := f.plan(t)
	f.run(t, "run")
	f.p.RenameOnDelete = true
	result, err := f.Issue(t.Context(), "run", plan, nil)
	if err != nil || result.CleanupState != "needs_review" || len(f.p.Records) != 4 {
		t.Fatalf("external rename misreported as deleted: cleanup %s remaining %d err %v", result.CleanupState, len(f.p.Records), err)
	}
}

func TestAmbiguousCreateDoesNotAuthorizeOrDelete(t *testing.T) {
	f := setup(t)
	plan := f.plan(t)
	f.run(t, "run")
	f.p.DuplicateOnCreate = true
	r, err := f.Issue(t.Context(), "run", plan, nil)
	if err == nil || r.Reason != "outcome_unknown" || r.CleanupState != "needs_review" || len(f.p.Records) != 2*f.p.Writes {
		t.Fatalf("unknown record ownership not protected: %s %s %v", r.Reason, r.CleanupState, err)
	}
	if f.p.Calls["/order/1/accept/0"] != 0 {
		t.Fatal("accepted ambiguous challenge")
	}
}

type limitOnce struct {
	next   http.RoundTripper
	path   string
	method string
	status int
	calls  int
}

func (l *limitOnce) RoundTrip(req *http.Request) (*http.Response, error) {
	if req.URL.Path == l.path && (l.method == "" || l.method == req.Method) {
		l.calls++
		if l.calls == 1 {
			if l.status == 403 || l.status == 400 {
				return &http.Response{StatusCode: l.status, Header: http.Header{"Content-Type": {"application/problem+json"}}, Body: io.NopCloser(strings.NewReader(`{"type":"urn:ietf:params:acme:error:badNonce","detail":"private-marker"}`))}, nil
			}
			return &http.Response{StatusCode: 429, Header: http.Header{"Retry-After": {"3600"}, "Content-Type": {"application/problem+json"}}, Body: io.NopCloser(strings.NewReader(`{"type":"urn:ietf:params:acme:error:rateLimited","detail":"private-marker"}`))}, nil
		}
	}
	return l.next.RoundTrip(req)
}

func TestRespectACMERateLimits(t *testing.T) {
	for _, path := range []string{"/new-order", "/order/1/accept/0", "/order/1/finalize"} {
		t.Run(path, func(t *testing.T) {
			f := setup(t)
			plan := f.plan(t)
			f.run(t, "run")
			opts := f.p.Options()
			transport := &limitOnce{next: f.p, path: path}
			opts.Transport = transport
			now := time.Now()
			opts.Now = func() time.Time { return now }
			engine := issuance.New(f.db, f.v, opts)
			r, err := engine.Issue(t.Context(), "run", plan, nil)
			if err == nil || strings.Contains(err.Error(), "private-marker") || r.Reason != "rate_limited" || !r.RetryAfter.Equal(now.Add(time.Hour)) || transport.calls != 1 {
				t.Fatalf("rate limit %s %v calls %d", r.Reason, err, transport.calls)
			}
			now = now.Add(2 * time.Hour)
			ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
			defer cancel()
			r, err = engine.Issue(ctx, "run", plan, nil)
			if err != nil || f.p.Calls["/new-order"] != 1 || f.p.Calls["/order/1/finalize"] != 1 {
				t.Fatalf("unable to continue after explicit refusal %s %v", r.Reason, err)
			}
		})
	}
}

func TestQueriesDoNotInvalidateOrder(t *testing.T) {
	for _, test := range []struct {
		drop, query string
		status      int
	}{
		{"/order/1/accept/0", "/order/1", 400},
		{"/order/1/accept/0", "/order/1/auth/1", 403},
		{"/order/1/finalize", "/order/1/cert", 403},
	} {
		t.Run(test.query, func(t *testing.T) {
			f := setup(t)
			plan := f.plan(t)
			f.run(t, "r")
			f.p.Drop[test.drop] = 1
			if _, err := f.Issue(t.Context(), "r", plan, nil); err == nil {
				t.Fatal("expected interrupted write")
			}
			records := len(f.p.Records)
			var order string
			if err := f.db.QueryRow("SELECT id FROM certificate_orders WHERE run_id='r'").Scan(&order); err != nil {
				t.Fatal(err)
			}
			opts := f.p.Options()
			opts.Transport = &limitOnce{next: f.p, path: test.query, status: test.status}
			r, err := issuance.New(f.db, f.v, opts).Issue(t.Context(), "r", plan, nil)
			_, keyErr := f.v.LoadKey("order", order)
			if err == nil || r.Reason != "provider_unavailable" || keyErr != nil || len(f.p.Records) != records {
				t.Fatalf("transient query failure lost state: reason=%v key=%v retained=%d/%d", r.Reason, keyErr, len(f.p.Records), records)
			}
			r, err = f.Issue(t.Context(), "r", plan, nil)
			if err != nil || r.CleanupState != "completed" || f.p.Calls["/new-order"] != 1 || f.p.Calls["/order/1/finalize"] != 1 {
				t.Fatalf("failed to resume original order: %v %v", err, f.p.Calls)
			}
		})
	}
}

func TestCertificateFetchFailureKeepsSubmittedCSR(t *testing.T) {
	for _, status := range []int{403, 429} {
		f := setup(t)
		plan := f.plan(t)
		f.run(t, "r")
		opts := f.p.Options()
		opts.Transport = &limitOnce{next: f.p, path: "/order/1/cert", status: status}
		r, err := issuance.New(f.db, f.v, opts).Issue(t.Context(), "r", plan, nil)
		var submitted bool
		var url string
		if e := f.db.QueryRow("SELECT json_extract(data_json,'$.submitted'),json_extract(data_json,'$.certificate_url') FROM certificate_orders WHERE run_id='r'").Scan(&submitted, &url); e != nil {
			t.Fatal(e)
		}
		if err == nil || !submitted || !strings.HasSuffix(url, "/order/1/cert") || (status == 403 && r.Reason != "provider_unavailable") || (status == 429 && (r.Reason != "rate_limited" || r.RetryAfter.IsZero())) {
			t.Fatalf("query after finalize %d: submitted=%t, reason=%v", status, submitted, r.Reason)
		}
		if _, err = f.Issue(t.Context(), "r", plan, nil); err != nil || f.p.Calls["/order/1/finalize"] != 1 || f.p.Calls["/new-order"] != 1 {
			t.Fatalf("unexpected replay %v %v", err, f.p.Calls)
		}
	}
}

func TestCleanupReturnsRetryAfter(t *testing.T) {
	f := setup(t)
	plan := f.plan(t)
	f.run(t, "r")
	opts := f.p.Options()
	opts.Transport = &limitOnce{next: f.p, path: "/client/v4/zones/zone1/dns_records/r1", method: "DELETE"}
	f.p.Reuse["other.org"], f.p.Reuse["api.other.org"], f.p.Reuse["*.example.org"] = true, true, true
	before := time.Now()
	r, err := issuance.New(f.db, f.v, opts).Issue(t.Context(), "r", plan, nil)
	if err != nil || r.CleanupState != "pending" || r.RetryAfter.Before(before.Add(time.Hour)) || len(f.p.Records) != 1 {
		t.Fatalf("lost cleanup backoff: %s %v %v", r.CleanupState, r.RetryAfter, err)
	}
	opts.Transport = &limitOnce{next: f.p, path: "/client/v4/zones/zone1/dns_records/r1", method: "GET"}
	state, retryAt, err := issuance.New(f.db, f.v, opts).CleanupWithRetry(t.Context(), "r")
	if err == nil || state != "pending" || retryAt.Before(before.Add(time.Hour)) || len(f.p.Records) != 1 || f.p.Calls["/new-order"] != 1 {
		t.Fatalf("standalone cleanup lost backoff: %s %v %v", state, retryAt, err)
	}
	if state, err := f.Cleanup(t.Context(), "r"); err != nil || state != "completed" || len(f.p.Records) != 0 {
		t.Fatalf("cleanup %s %v", state, err)
	}
}

func TestCreateTXTRateLimitKeepsOrder(t *testing.T) {
	f := setup(t)
	plan := f.plan(t)
	f.run(t, "r")
	f.p.Reuse["other.org"], f.p.Reuse["api.other.org"], f.p.Reuse["*.example.org"] = true, true, true
	opts := f.p.Options()
	opts.Transport = &limitOnce{next: f.p, path: "/client/v4/zones/zone1/dns_records", method: "POST"}
	before := time.Now()
	r, err := issuance.New(f.db, f.v, opts).Issue(t.Context(), "r", plan, nil)
	if err == nil || r.Reason != "rate_limited" || r.RetryAfter.Before(before.Add(time.Hour)) || len(f.p.Records) != 0 || f.p.Calls["/order/1/accept/0"] != 0 {
		t.Fatalf("unexpected create response: %v %s %v", err, r.Reason, r.RetryAfter)
	}
	r, err = f.Issue(t.Context(), "r", plan, nil)
	if err != nil || r.CleanupState != "completed" || f.p.Writes != 1 || f.p.Calls["/new-order"] != 1 {
		t.Fatalf("failed to reuse order: %v %d %v", err, f.p.Writes, f.p.Calls)
	}
}

func TestKnownOrderCredentialRevisionRecovery(t *testing.T) {
	for _, path := range []string{"/order/1/finalize", "/order/1/accept/0"} {
		t.Run(path, func(t *testing.T) {
			f := setup(t)
			plan := f.plan(t)
			f.run(t, "r")
			f.p.Drop[path] = 1
			if _, err := f.Issue(t.Context(), "r", plan, nil); err == nil {
				t.Fatal("expected lost response")
			}
			b := &plan.Bindings[0]
			original := b.CredentialID
			b.CredentialID = f.credential(t, "first")
			calls := f.p.Calls["/order/1"]
			if r, err := f.Issue(t.Context(), "r", plan, nil); err == nil || r.Reason != "identity_changed" || f.p.Calls["/order/1"] != calls {
				t.Fatalf("accepted a different credential identity: %v %v", err, f.p.Calls)
			}
			b.CredentialID = original
			c, apply, err := f.Credentials.Prepare(t.Context(), b.CredentialID, cloudflare.Input{Revision: b.CredentialRevision, Note: new("updated")})
			if err != nil {
				t.Fatal(err)
			}
			f.apply(t, apply)
			b.CredentialRevision = c.Revision
			f.p.Delegated["_acme-challenge.example.org"] = "changed"
			r, err := f.Issue(t.Context(), "r", plan, nil)
			if path == "/order/1/accept/0" {
				if err == nil || f.p.Calls["/order/1"] != 1 || f.p.Calls["/order/1/accept/1"] != 0 {
					t.Fatalf("pending order bypassed delegation check: %v %v", err, f.p.Calls)
				}
				delete(f.p.Delegated, "_acme-challenge.example.org")
				r, err = f.Issue(t.Context(), "r", plan, nil)
			}
			if err != nil || r.CleanupState != "completed" || f.p.Calls["/new-order"] != 1 || f.p.Calls["/order/1/finalize"] != 1 {
				t.Fatalf("known order failed: %v %v", err, f.p.Calls)
			}
		})
	}
}
