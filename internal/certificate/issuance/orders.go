package issuance

import (
	"bytes"
	"context"
	"crypto"
	"crypto/rand"
	"crypto/sha256"
	"crypto/x509"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"errors"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"
	"golang.org/x/crypto/acme"

	"github.com/kongshan4219/stackpier/internal/apperr"
	"github.com/kongshan4219/stackpier/internal/cloudflare"
)

var (
	errUnknown         = errors.New("outcome_unknown")
	errInvalid         = errors.New("invalid_material")
	errRejected        = errors.New("ca_rejected")
	errTimeout         = errors.New("dns_timeout")
	errDNSQueryTimeout = errors.New("dns_query_timeout")
	errDNSQueryFailed  = errors.New("dns_query_failed")
	errIdentity        = errors.New("identity_changed")
)

type orderData struct {
	Plan           Plan      `json:"plan"`
	CSR            []byte    `json:"csr"`
	Digest         string    `json:"csr_sha256"`
	Authorizations []string  `json:"authorizations"`
	FinalizeURL    string    `json:"finalize_url"`
	CertificateURL string    `json:"certificate_url"`
	Expires        time.Time `json:"expires"`
	Submitted      bool      `json:"submitted"`
	CAStatus       string    `json:"ca_status"`
}
type order struct {
	id, runID, url, status string
	orderData
}

func digest(b []byte) string { sum := sha256.Sum256(b); return hex.EncodeToString(sum[:]) }

func (e *Engine) loadOrder(ctx context.Context, runID string) (o order, err error) {
	o.runID = runID
	var data []byte
	err = e.db.QueryRowContext(ctx, `SELECT id,COALESCE(order_url,''),status,data_json FROM certificate_orders WHERE run_id=?`, runID).Scan(&o.id, &o.url, &o.status, &data)
	if err == nil {
		err = json.Unmarshal(data, &o.orderData)
	}
	return
}
func (e *Engine) saveOrder(ctx context.Context, o *order, status string) error {
	err := changed(e.db.ExecContext(ctx, `UPDATE certificate_orders SET order_url=NULLIF(?,''),status=?,data_json=?,updated_at=? WHERE id=?`, o.url, status, jsonText(o.orderData), stamp(e.opts.Now()), o.id))
	if err == nil {
		o.status = status
		if status == "failed" {
			_ = e.vault.DeleteKey("order", o.id)
		}
	}
	return err
}

func (e *Engine) beginOrder(ctx context.Context, o *order, plan Plan) (crypto.Signer, error) {
	o.id, o.status, o.Plan = uuid.NewString(), "creating", plan
	key, err := e.generateKey("order", o.id, plan.KeyAlgorithm)
	if err != nil {
		return nil, err
	}
	o.CSR, err = x509.CreateCertificateRequest(rand.Reader, &x509.CertificateRequest{DNSNames: plan.Domains}, key)
	if err == nil {
		o.Digest = digest(o.CSR)
		now := stamp(e.opts.Now())
		_, err = e.db.ExecContext(ctx, `INSERT INTO certificate_orders(id,run_id,account_id,environment,status,data_json,created_at,updated_at) VALUES(?,?,?,?,?,?,?,?)`, o.id, o.runID, plan.AccountID, plan.Environment, o.status, jsonText(o.orderData), now, now)
	}
	if err != nil {
		_ = e.vault.DeleteKey("order", o.id)
		return nil, err
	}
	return key, nil
}

func sameNames(a, b []string) bool {
	a, b = slices.Clone(a), slices.Clone(b)
	slices.Sort(a)
	slices.Sort(b)
	return slices.Equal(a, b)
}

// A known order pins the account, environment, names and zone assignments.
// Revisions may advance after a token rotation or a metadata-only edit.
func sameScope(a, b Plan) bool {
	if a.AccountID != b.AccountID || a.Environment != b.Environment || a.KeyAlgorithm != b.KeyAlgorithm || !slices.Equal(a.Domains, b.Domains) {
		return false
	}
	return slices.EqualFunc(a.Bindings, b.Bindings, func(x, y Binding) bool {
		return x.ZoneID == y.ZoneID && x.ZoneName == y.ZoneName && x.CredentialID == y.CredentialID && slices.Equal(x.Domains, y.Domains)
	})
}

func refused(err error) bool {
	var ca *acme.Error
	return errors.As(err, &ca) && (ca.StatusCode == 429 || ca.StatusCode == 400 && strings.HasSuffix(ca.ProblemType, ":badNonce"))
}

func sameKey(key crypto.Signer, pub any) bool {
	a, err := x509.MarshalPKIXPublicKey(key.Public())
	if err != nil {
		return false
	}
	b, err := x509.MarshalPKIXPublicKey(pub)
	return err == nil && bytes.Equal(a, b)
}
func (e *Engine) resumeKey(o *order) (crypto.Signer, error) {
	key, err := e.signer("order", o.id)
	if err != nil {
		return nil, err
	}
	csr, err := x509.ParseCertificateRequest(o.CSR)
	if err != nil || o.Digest != digest(o.CSR) || csr.CheckSignature() != nil || !sameKey(key, csr.PublicKey) || !sameNames(o.Plan.Domains, csr.DNSNames) {
		return nil, errIdentity
	}
	return key, nil
}

func (o *order) record(c *acme.Client, r *acme.Order) error {
	if !trusted(c, r.URI) || o.url != "" && o.url != r.URI {
		return errUnknown
	}
	if r.Status != acme.StatusInvalid {
		var names []string
		for _, id := range r.Identifiers {
			if id.Type != "dns" {
				return errIdentity
			}
			names = append(names, id.Value)
		}
		if !sameNames(names, o.Plan.Domains) || !trusted(c, r.FinalizeURL) || o.FinalizeURL != "" && o.FinalizeURL != r.FinalizeURL {
			return errIdentity
		}
		for _, u := range r.AuthzURLs {
			if !trusted(c, u) {
				return errIdentity
			}
		}
		if r.CertURL != "" && !trusted(c, r.CertURL) {
			return errIdentity
		}
	}
	o.url, o.CAStatus, o.Authorizations, o.FinalizeURL, o.CertificateURL, o.Expires = r.URI, r.Status, r.AuthzURLs, r.FinalizeURL, r.CertURL, r.Expires
	return nil
}

func failure(err error, now time.Time) (string, time.Time) {
	var api *apperr.AppError
	var cf *cloudflare.Error
	var ca *acme.Error
	var next time.Time
	switch {
	case errors.Is(err, errUnknown), errors.Is(err, errInvalid), errors.Is(err, errIdentity), errors.Is(err, errTimeout), errors.Is(err, errRejected),
		errors.Is(err, errDNSQueryTimeout), errors.Is(err, errDNSQueryFailed):
		return err.Error(), next
	case errors.As(err, &api):
		if api.Code == apperr.CodeCertificateUnavailable {
			return "key_unavailable", next
		}
		if api.Code == apperr.CodeCertificateProviderFailed {
			return "credential_denied", next
		}
		return "identity_changed", next
	case errors.As(err, &cf):
		if cf.Denied() {
			return "credential_denied", next
		}
		if cf.Status == 429 {
			return "rate_limited", cf.RetryAfter
		}
		next = cf.RetryAfter
	case errors.As(err, &ca):
		next = cloudflare.RetryTime(ca.Header.Get("Retry-After"), now)
		if ca.StatusCode == 429 {
			return "rate_limited", next
		}
		// A query failure says nothing about the order's terminal state.
	}
	return "provider_unavailable", next
}

func (e *Engine) Issue(parent context.Context, runID string, plan Plan, progress func(domain, stage, status string)) (result Result, err error) {
	ctx, cancel := context.WithTimeout(parent, 15*time.Minute)
	defer cancel()
	if progress == nil {
		progress = func(string, string, string) {}
	}
	result.CleanupState = "not_required"
	o, err := e.loadOrder(ctx, runID)
	fresh := errors.Is(err, sql.ErrNoRows)
	if err != nil && !fresh {
		return result, errUnknown
	}
	defer func() {
		cloudflareDelayed := delayed(err)
		if err != nil {
			result.Reason, result.RetryAfter = failure(err, e.opts.Now())
			err = errors.New(result.Reason) // Never surface provider bodies or challenge values.
		}
		if o.id != "" {
			clean, stop := context.WithTimeout(context.WithoutCancel(parent), 30*time.Second)
			defer stop()
			if result.Reason == "ca_rejected" || result.Reason == "invalid_material" {
				_ = e.saveOrder(clean, &o, "failed")
			}
			var retryAfter time.Time
			if cloudflareDelayed {
				if pending, checkErr := e.challenges(clean, o.id); checkErr != nil || len(pending) != 0 {
					result.CleanupState = "pending"
				}
				return
			}
			result.CleanupState, retryAfter, _ = e.CleanupWithRetry(clean, runID)
			if retryAfter.After(result.RetryAfter) {
				result.RetryAfter = retryAfter
			}
		}
	}()
	if !fresh {
		if o.status == "failed" {
			return result, errRejected
		}
		if o.url == "" {
			return result, errUnknown
		}
		if !sameScope(o.Plan, plan) {
			return result, errIdentity
		}
	}
	progress("", "preflight", "running")
	var routes map[string]route
	preflight := func() error {
		current, selected, err := e.routes(ctx, plan.AccountID, "", plan.Domains, plan.KeyAlgorithm, plan.Bindings)
		if err != nil {
			return err
		}
		if jsonText(current) != jsonText(plan) {
			return errIdentity
		}
		routes = selected
		return nil
	}
	if fresh {
		if err = preflight(); err != nil {
			return result, err
		}
	}
	a, err := e.load(ctx, plan.AccountID)
	if err != nil || a.Revision != plan.AccountRevision || a.Status != "active" || a.Environment != plan.Environment || a.url == "" {
		return result, errIdentity
	}
	c, err := e.acmeClient(a)
	if err != nil {
		return result, err
	}
	progress("", "preflight", "succeeded")
	progress("", "order", "running")
	var key crypto.Signer
	var remote *acme.Order
	if fresh {
		if _, err = c.Discover(ctx); err != nil {
			return result, err
		}
		key, err = e.beginOrder(ctx, &o, plan)
		if err != nil {
			o.id = ""
			return result, err
		}
		remote, err = c.AuthorizeOrder(ctx, acme.DomainIDs(plan.Domains...))
		if err != nil {
			var api *acme.Error
			if errors.As(err, &api) && api.StatusCode >= 400 && api.StatusCode < 500 && api.StatusCode != 408 {
				if refused(err) {
					// A rejected request created no CA order. Permit a scheduled retry.
					if _, dbErr := e.db.ExecContext(ctx, `DELETE FROM certificate_orders WHERE id=? AND order_url IS NULL`, o.id); dbErr != nil {
						return result, errUnknown
					}
					_ = e.vault.DeleteKey("order", o.id)
					o.id = ""
					return result, err
				}
				return result, errRejected
			}
			return result, errUnknown
		}
	} else {
		key, err = e.resumeKey(&o)
		if err != nil {
			return result, err
		}
		remote, err = c.GetOrder(ctx, o.url)
		if err != nil {
			return result, err
		}
	}
	if err = o.record(c, remote); err != nil {
		return result, err
	}
	if err = e.saveOrder(ctx, &o, "active"); err != nil {
		return result, errUnknown
	}
	progress("", "order", "succeeded")
	if o.CAStatus == acme.StatusInvalid || o.CAStatus != acme.StatusValid && !o.Expires.IsZero() && !o.Expires.After(e.opts.Now()) {
		return result, errRejected
	}
	if o.CAStatus == acme.StatusPending {
		// Query an existing order before DNS checks. A completed certificate
		// can still be retrieved if the zone has since moved.
		if !fresh {
			if err = preflight(); err != nil {
				return result, err
			}
		}
		if err = e.authorize(ctx, c, &o, routes, progress); err != nil {
			return result, err
		}
	}
	if o.CAStatus == acme.StatusPending || o.CAStatus == acme.StatusProcessing {
		remote, err = c.WaitOrder(ctx, o.url)
		if err != nil {
			var oe *acme.OrderError
			if errors.As(err, &oe) {
				return result, errRejected
			}
			return result, err
		}
		if err = o.record(c, remote); err != nil {
			return result, err
		}
	}
	progress("", "issuance", "running")
	var chain [][]byte
	switch o.CAStatus {
	case acme.StatusValid:
		if o.CertificateURL == "" {
			return result, errUnknown
		}
		chain, err = c.FetchCert(ctx, o.CertificateURL, true)
	case acme.StatusReady:
		if o.Submitted {
			return result, errUnknown
		}
		o.Submitted = true
		if err = e.saveOrder(ctx, &o, "submitting"); err != nil {
			return result, errUnknown
		}
		var certURL string
		chain, certURL, err = c.CreateCertFromOrder(ctx, remote, o.CSR, true)
		if err != nil {
			// CreateCertFromOrder can fail while fetching the chain *after*
			// the CSR was accepted. A refusal here applies to the read only.
			if certURL != "" {
				if !trusted(c, certURL) {
					return result, errUnknown
				}
				o.CertificateURL, o.CAStatus = certURL, acme.StatusValid
				if dbErr := e.saveOrder(ctx, &o, "active"); dbErr != nil {
					return result, errUnknown
				}
				var problem *acme.Error
				if errors.As(err, &problem) {
					return result, err
				}
				return result, errUnknown
			}
			if refused(err) {
				// An explicit refusal may be retried only after the caller's
				// backoff and a fresh GetOrder confirming that it is still ready.
				o.Submitted = false
				if dbErr := e.saveOrder(ctx, &o, "active"); dbErr != nil {
					return result, errUnknown
				}
				return result, err
			}
			return result, errUnknown
		}
		if !trusted(c, certURL) {
			return result, errUnknown
		}
		o.CertificateURL = certURL
	default:
		return result, errUnknown
	}
	if err != nil {
		return result, err
	}
	if len(chain) < 2 {
		return result, errInvalid
	}
	leaf, err := x509.ParseCertificate(chain[0])
	if err != nil || !sameKey(key, leaf.PublicKey) || !sameNames(plan.Domains, leaf.DNSNames) {
		return result, errInvalid
	}
	raw, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		return result, keyError()
	}
	o.CAStatus = acme.StatusValid
	if err = e.saveOrder(ctx, &o, "completed"); err != nil {
		return result, errUnknown
	}
	for _, cert := range chain {
		result.FullchainPEM += string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: cert}))
	}
	result.PrivateKeyPEM = string(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: raw}))
	progress("", "issuance", "succeeded")
	return result, nil
}
