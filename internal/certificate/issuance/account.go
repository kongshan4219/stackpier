package issuance

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"net/mail"
	"net/url"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/kongshan4219/stackpier/internal/apperr"
	"github.com/kongshan4219/stackpier/internal/clock"
	"golang.org/x/crypto/acme"

	"github.com/kongshan4219/stackpier/internal/cloudflare"
)

type AccountInput struct {
	Name        *string `json:"name,omitempty"`
	Email       *string `json:"email,omitempty"`
	Environment string  `json:"environment,omitempty"`
	TermsURL    string  `json:"terms_url,omitempty"`
	Enabled     *bool   `json:"enabled,omitempty"`
	Revision    int64   `json:"revision,omitempty"`
}
type Account struct {
	ID              string                 `json:"id"`
	Name            string                 `json:"name"`
	Email           string                 `json:"email"`
	Environment     string                 `json:"environment"`
	Status          string                 `json:"status"`
	Revision        int64                  `json:"revision"`
	TermsURL        string                 `json:"terms_url"`
	TermsAcceptedAt time.Time              `json:"terms_accepted_at"`
	ReferenceCount  int                    `json:"reference_count"`
	References      []cloudflare.Reference `json:"references"`
}

type metadata struct {
	TermsURL        string    `json:"terms_url"`
	TermsAcceptedAt time.Time `json:"terms_accepted_at"`
	Sent            bool      `json:"sent,omitempty"`
	Disable         bool      `json:"disable,omitempty"`
}
type identity struct {
	Account
	url  string
	data metadata
}

func invalid() error {
	return apperr.New(400, apperr.CodeValidationError, "证书申请参数无效", nil)
}
func conflict(reason string) error {
	return apperr.New(409, apperr.CodeConflict, "账户、凭据或授权范围已变化", map[string]any{"reason": reason})
}
func missing() error { return apperr.New(404, apperr.CodeNotFound, "ACME 账户不存在", nil) }
func keyError() error {
	return apperr.New(503, apperr.CodeCertificateUnavailable, "证书密钥不可用", map[string]any{"reason": "key_unavailable"})
}
func caError() error {
	return apperr.New(502, apperr.CodeCertificateProviderFailed, "无法核实 CA 结果", map[string]any{"provider": "acme", "reason": "ca_rejected"})
}

func stamp(t time.Time) string { return t.UTC().Format(time.RFC3339Nano) }
func jsonText(v any) string    { b, _ := json.Marshal(v); return string(b) }
func changed(res sql.Result, err error) error {
	if err != nil {
		return err
	}
	n, err := res.RowsAffected()
	if err == nil && n != 1 {
		return conflict("revision_changed")
	}
	return err
}

const accountColumns = `SELECT id,name,environment,email,COALESCE(account_url,''),status,revision,data_json,
 (SELECT COUNT(*) FROM certificates WHERE account_id=a.id) FROM certificate_accounts a`

func readIdentity(row interface{ Scan(...any) error }) (a identity, err error) {
	var raw []byte
	err = row.Scan(&a.ID, &a.Name, &a.Environment, &a.Email, &a.url, &a.Status, &a.Revision, &raw, &a.ReferenceCount)
	if errors.Is(err, sql.ErrNoRows) {
		return a, missing()
	}
	if err != nil {
		return a, err
	}
	if err = json.Unmarshal(raw, &a.data); err != nil {
		return a, err
	}
	a.TermsURL, a.TermsAcceptedAt = a.data.TermsURL, a.data.TermsAcceptedAt
	return
}
func (e *Engine) load(ctx context.Context, id string) (identity, error) {
	return readIdentity(e.db.QueryRowContext(ctx, accountColumns+" WHERE id=?", id))
}
func (e *Engine) ListAccounts(ctx context.Context) ([]Account, error) {
	rows, err := e.db.QueryContext(ctx, accountColumns+" ORDER BY created_at DESC,id DESC")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []Account{}
	for rows.Next() {
		a, err := readIdentity(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, a.Account)
	}
	return out, rows.Err()
}
func (e *Engine) GetAccount(ctx context.Context, id string) (Account, error) {
	a, err := e.load(ctx, id)
	if err != nil {
		return Account{}, err
	}
	rows, err := e.db.QueryContext(ctx, "SELECT id,name FROM certificates WHERE account_id=? ORDER BY id", id)
	if err != nil {
		return Account{}, err
	}
	defer rows.Close()
	a.References = []cloudflare.Reference{}
	for rows.Next() {
		var r cloudflare.Reference
		if err := rows.Scan(&r.ID, &r.Name); err != nil {
			return Account{}, err
		}
		a.References = append(a.References, r)
	}
	a.ReferenceCount = len(a.References)
	return a.Account, rows.Err()
}

func (e *Engine) Terms(ctx context.Context, environment string) (string, error) {
	c, err := e.acmeClient(identity{Account: Account{Environment: environment}})
	if err != nil {
		return "", err
	}
	d, err := c.Discover(ctx)
	if err != nil {
		return "", caError()
	}
	u, err := url.Parse(d.Terms)
	if err != nil || u.Scheme != "https" || u.Host == "" || u.User != nil {
		return "", caError()
	}
	return d.Terms, nil
}

func (e *Engine) PrepareAccount(ctx context.Context, id string, in AccountInput) (Account, func(*sql.Tx) error, bool, error) {
	a := identity{Account: Account{ID: uuid.NewString(), Environment: in.Environment, Status: "pending"}}
	var err error
	if id != "" {
		if in.Environment != "" || in.TermsURL != "" {
			return Account{}, nil, false, invalid()
		}
		a, err = e.load(ctx, id)
		if err != nil {
			return Account{}, nil, false, err
		}
		if a.Status != "active" && a.Status != "disabled" {
			return Account{}, nil, false, conflict("account_pending")
		}
	}
	if a.Revision != in.Revision {
		return Account{}, nil, false, conflict("revision_changed")
	}
	if in.Name != nil {
		a.Name = strings.TrimSpace(*in.Name)
	}
	if in.Enabled != nil {
		if id == "" {
			return Account{}, nil, false, invalid()
		}
		a.data.Disable = !*in.Enabled
		a.Status = "active"
		if a.data.Disable {
			a.Status = "disabled"
		}
	}
	if in.Email != nil && *in.Email != a.Email {
		a.Email = *in.Email
		if id != "" {
			a.Status = "updating"
		}
	}
	addr, err := mail.ParseAddress(a.Email)
	if a.Name == "" || err != nil || addr.Address != a.Email || strings.ContainsAny(a.Email, "?#") {
		return Account{}, nil, false, invalid()
	}
	now := e.opts.Now().In(clock.Location())
	if id == "" {
		terms, err := e.Terms(ctx, a.Environment)
		if err != nil {
			return Account{}, nil, false, err
		}
		if terms != in.TermsURL {
			return Account{}, nil, false, conflict("terms_changed")
		}
		a.TermsURL, a.TermsAcceptedAt = terms, now
		a.data = metadata{TermsURL: terms, TermsAcceptedAt: now}
		if _, err := e.generateKey("account", a.ID, "ec_p256"); err != nil {
			return Account{}, nil, false, err
		}
	}
	a.Revision++
	return a.Account, func(tx *sql.Tx) error {
		if id == "" {
			_, err := tx.Exec(`INSERT INTO certificate_accounts(id,name,environment,email,status,data_json,created_at,updated_at) VALUES(?,?,?,?,?,?,?,?)`, a.ID, a.Name, a.Environment, a.Email, a.Status, jsonText(a.data), stamp(now), stamp(now))
			return err
		}
		return changed(tx.Exec(`UPDATE certificate_accounts SET name=?,email=?,status=?,revision=revision+1,data_json=?,updated_at=? WHERE id=? AND revision=?`, a.Name, a.Email, a.Status, jsonText(a.data), stamp(now), id, in.Revision))
	}, id == "" || a.Status == "updating", nil
}

func (e *Engine) ContinueAccount(ctx context.Context, id string) error {
	a, err := e.load(ctx, id)
	if err != nil {
		return err
	}
	if a.Status == "active" || a.Status == "disabled" {
		return nil
	}
	c, err := e.acmeClient(a)
	if err != nil {
		return err
	}
	d, err := c.Discover(ctx)
	if err != nil {
		return caError()
	}
	contact := &acme.Account{Contact: []string{"mailto:" + a.Email}}
	var result *acme.Account
	if a.Status == "updating" {
		result, err = c.UpdateReg(ctx, contact)
		if err == nil && result.URI == "" {
			result.URI = a.url
		}
	} else {
		if a.data.Sent {
			result, err = c.GetReg(ctx, "")
			if err != nil && !errors.Is(err, acme.ErrNoAccount) {
				return caError()
			}
		}
		if result == nil {
			if d.Terms != a.TermsURL {
				return conflict("terms_changed")
			}
			a.data.Sent = true
			if err = changed(e.db.ExecContext(ctx, `UPDATE certificate_accounts SET data_json=? WHERE id=? AND revision=?`, jsonText(a.data), id, a.Revision)); err != nil {
				return err
			}
			result, err = c.Register(ctx, contact, func(terms string) bool { return terms == a.TermsURL })
			if errors.Is(err, acme.ErrAccountAlreadyExists) {
				result, err = c.GetReg(ctx, "")
			}
		}
	}
	if err != nil || result.Status != "valid" || !trusted(c, result.URI) || a.url != "" && a.url != result.URI {
		return caError()
	}
	status := "active"
	if a.data.Disable {
		status = "disabled"
	}
	return changed(e.db.ExecContext(ctx, `UPDATE certificate_accounts SET status=?,account_url=?,revision=revision+1,updated_at=? WHERE id=? AND revision=?`, status, result.URI, stamp(e.opts.Now()), id, a.Revision))
}
func (e *Engine) DeleteAccount(tx *sql.Tx, id string, revision int64) error {
	if _, err := readIdentity(tx.QueryRow(accountColumns+" WHERE id=?", id)); err != nil {
		return err
	}
	return changed(tx.Exec(`DELETE FROM certificate_accounts WHERE id=? AND revision=?
 AND NOT EXISTS(SELECT 1 FROM certificates WHERE account_id=?)
 AND NOT EXISTS(SELECT 1 FROM certificate_orders WHERE account_id=? AND status NOT IN ('completed','failed'))`, id, revision, id, id))
}
func (e *Engine) RemoveAccountKey(id string) error { return e.vault.DeleteKey("account", id) }
