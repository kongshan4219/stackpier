package cloudflare

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/kongshan4219/stackpier/internal/apperr"
	"github.com/kongshan4219/stackpier/internal/clock"
)

type Secrets interface {
	Seal(purpose, id string, plaintext []byte) ([]byte, error)
	Open(purpose, id string, ciphertext []byte) ([]byte, error)
}

type Input struct {
	Name     *string `json:"name,omitempty"`
	APIToken *string `json:"api_token,omitempty"`
	Enabled  *bool   `json:"enabled,omitempty"`
	Note     *string `json:"note,omitempty"`
	Revision int64   `json:"revision,omitempty"`
}

type Reference struct {
	ID   string `json:"id"`
	Name string `json:"name"`
}

type Verification struct {
	VerifiedAt *time.Time `json:"verified_at"`
	Valid      bool       `json:"valid"`
	Visible    bool       `json:"visible"`
	Writable   bool       `json:"writable"`
}
type Credential struct {
	ID       string `json:"id"`
	Name     string `json:"name"`
	Enabled  bool   `json:"enabled"`
	Note     string `json:"note"`
	Revision int64  `json:"revision"`
	Verification
	ReferenceCount int         `json:"reference_count"`
	References     []Reference `json:"references"`
}

type Credentials struct {
	limits    sync.Map
	db        *sql.DB
	vault     Secrets
	transport http.RoundTripper
	now       func() time.Time
}

func NewCredentials(db *sql.DB, vault Secrets, t http.RoundTripper, now func() time.Time) *Credentials {
	return &Credentials{db: db, vault: vault, transport: t, now: now}
}

func invalid() error {
	return apperr.New(400, apperr.CodeValidationError, "Cloudflare 凭据参数无效", nil)
}
func conflict() error {
	return apperr.New(409, apperr.CodeConflict, "凭据修订变化或仍被引用", map[string]any{"reason": "credential_conflict"})
}
func unavailable() error {
	return apperr.New(503, apperr.CodeCertificateUnavailable, "无法读取凭据", map[string]any{"reason": "key_unavailable"})
}

func ProviderError(err error) error {
	reason := "provider_unavailable"
	var e *Error
	if errors.As(err, &e) && e.Denied() {
		reason = "credential_denied"
	}
	return apperr.New(502, apperr.CodeCertificateProviderFailed, "未能核实 Cloudflare 权限", map[string]any{"provider": "cloudflare", "reason": reason})
}

func (s *Credentials) List(ctx context.Context) ([]Credential, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT id,name,enabled,note,revision,data_json,
 (SELECT COUNT(*) FROM certificates x WHERE json_extract(x.config_json,'$.default_credential_id')=c.id OR EXISTS(SELECT 1 FROM certificate_dns_bindings b WHERE b.credential_id=c.id AND b.certificate_id=x.id))
 FROM cloudflare_credentials c ORDER BY created_at DESC,id DESC`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	result := []Credential{}
	for rows.Next() {
		var c Credential
		var raw []byte
		if err := rows.Scan(&c.ID, &c.Name, &c.Enabled, &c.Note, &c.Revision, &raw, &c.ReferenceCount); err != nil {
			return nil, err
		}
		if err := json.Unmarshal(raw, &c.Verification); err != nil {
			return nil, err
		}
		result = append(result, c)
	}
	return result, rows.Err()
}

func (s *Credentials) load(ctx context.Context, id string) (c Credential, cipher []byte, err error) {
	var data []byte
	err = s.db.QueryRowContext(ctx, `SELECT id,name,enabled,note,revision,data_json,token FROM cloudflare_credentials WHERE id=?`, id).Scan(&c.ID, &c.Name, &c.Enabled, &c.Note, &c.Revision, &data, &cipher)
	if errors.Is(err, sql.ErrNoRows) {
		err = apperr.New(404, apperr.CodeNotFound, "Cloudflare 凭据不存在", nil)
	}
	if err == nil {
		err = json.Unmarshal(data, &c.Verification)
	}
	return
}

func (s *Credentials) Get(ctx context.Context, id string) (Credential, error) {
	c, _, err := s.load(ctx, id)
	if err != nil {
		return c, err
	}
	rows, err := s.db.QueryContext(ctx, `SELECT c.id,c.name FROM certificates c WHERE json_extract(c.config_json,'$.default_credential_id')=? OR EXISTS(SELECT 1 FROM certificate_dns_bindings b WHERE b.certificate_id=c.id AND b.credential_id=?) ORDER BY c.id`, id, id)
	if err != nil {
		return c, err
	}
	defer rows.Close()
	c.References = []Reference{}
	for rows.Next() {
		var r Reference
		if err := rows.Scan(&r.ID, &r.Name); err != nil {
			return c, err
		}
		c.References = append(c.References, r)
	}
	c.ReferenceCount = len(c.References)
	return c, rows.Err()
}

func (s *Credentials) OpenClient(ctx context.Context, id string) (*Client, int64, error) {
	c, cipher, err := s.load(ctx, id)
	if err != nil {
		return nil, 0, err
	}
	if !c.Enabled {
		return nil, 0, &Error{Status: 403}
	}
	raw, err := s.vault.Open("cloudflare", id, cipher)
	if err != nil {
		return nil, 0, unavailable()
	}
	client, err := NewClient(string(raw), s.limited(id))
	if err != nil {
		return nil, 0, unavailable()
	}
	return client, c.Revision, nil
}

func (s *Credentials) Client(ctx context.Context, id string) (*Client, int64, error) {
	client, rev, err := s.OpenClient(ctx, id)
	if err != nil {
		var problem *Error
		if errors.As(err, &problem) {
			return nil, 0, ProviderError(problem)
		}
		return nil, 0, err
	}
	return client, rev, nil
}

func (s *Credentials) Zones(ctx context.Context, id string) ([]Zone, error) {
	client, _, err := s.Client(ctx, id)
	if err != nil {
		return nil, err
	}
	zones, err := client.Zones(ctx)
	if err != nil {
		return nil, ProviderError(err)
	}
	return zones, nil
}

func (s *Credentials) verify(ctx context.Context, c *Credential, client *Client) ([]Zone, error) {
	now := s.now().In(clock.Location())
	c.Verification = Verification{VerifiedAt: &now}
	valid, err := client.Verify(ctx)
	var problem *Error
	if err != nil && (!errors.As(err, &problem) || !problem.Denied()) {
		return nil, ProviderError(err)
	}
	c.Valid = valid
	if !valid {
		return nil, nil
	}
	zones, err := client.Zones(ctx)
	if err != nil {
		if errors.As(err, &problem) && problem.Denied() {
			return nil, nil
		}
		return nil, ProviderError(err)
	}
	c.Visible = len(zones) > 0
	return zones, nil
}

func (s *Credentials) Prepare(ctx context.Context, id string, in Input) (Credential, func(*sql.Tx) error, error) {
	c := Credential{ID: uuid.NewString(), Enabled: true, References: []Reference{}}
	var err error
	var cipher []byte
	if id != "" {
		c, cipher, err = s.load(ctx, id)
		if err != nil {
			return c, nil, err
		}
	} else if in.APIToken == nil {
		return c, nil, invalid()
	}
	if c.Revision != in.Revision {
		return c, nil, conflict()
	}
	if in.Name != nil {
		c.Name = strings.TrimSpace(*in.Name)
	}
	if in.Note != nil {
		c.Note = strings.TrimSpace(*in.Note)
	}
	if in.Enabled != nil {
		c.Enabled = *in.Enabled
	}
	if c.Name == "" {
		return c, nil, invalid()
	}
	var checked []Zone
	if in.APIToken != nil {
		client, err := NewClient(*in.APIToken, s.limited(c.ID))
		if err != nil {
			return c, nil, invalid()
		}
		if id != "" {
			checked, err = s.verify(ctx, &c, client)
			if err != nil {
				return c, nil, err
			}
			if !c.Valid {
				return c, nil, ProviderError(&Error{Status: 403})
			}
			if err = checkBindings(ctx, s.db, id, checked); err != nil {
				return c, nil, err
			}
		}
		cipher, err = s.vault.Seal("cloudflare", c.ID, []byte(*in.APIToken))
		if err != nil {
			return c, nil, unavailable()
		}
	}
	c.Revision++
	data, _ := json.Marshal(c.Verification)
	now := s.now().UTC().Format(time.RFC3339Nano)
	return c, func(tx *sql.Tx) error {
		if id == "" {
			_, err := tx.Exec(`INSERT INTO cloudflare_credentials(id,name,note,enabled,token,data_json,created_at,updated_at) VALUES(?,?,?,?,?,?,?,?)`, c.ID, c.Name, c.Note, c.Enabled, cipher, string(data), now, now)
			return err
		}
		if in.APIToken != nil {
			if err := checkBindings(ctx, tx, id, checked); err != nil {
				return err
			}
		}
		return changed(tx.Exec(`UPDATE cloudflare_credentials SET name=?,note=?,enabled=?,token=?,data_json=?,revision=revision+1,updated_at=? WHERE id=? AND revision=?`, c.Name, c.Note, c.Enabled, cipher, string(data), now, id, in.Revision))
	}, nil
}

type queryer interface {
	QueryContext(context.Context, string, ...any) (*sql.Rows, error)
}

func checkBindings(ctx context.Context, q queryer, id string, zones []Zone) error {
	rows, err := q.QueryContext(ctx, `SELECT zone_id,zone_name FROM certificate_dns_bindings WHERE credential_id=?
 UNION SELECT zone_id,json_extract(data_json,'$.zone_name') FROM certificate_challenges WHERE credential_id=? AND status NOT IN ('completed','failed')`, id, id)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var zid, name string
		if err := rows.Scan(&zid, &name); err != nil {
			return err
		}
		if !slices.ContainsFunc(zones, func(z Zone) bool { return z.ID == zid && z.Name == name && z.Status == "active" }) {
			return ProviderError(&Error{Status: 403})
		}
	}
	return rows.Err()
}

func changed(res sql.Result, err error) error {
	if err != nil {
		return err
	}
	n, err := res.RowsAffected()
	if err == nil && n != 1 {
		return conflict()
	}
	return err
}

func (s *Credentials) PrepareVerify(ctx context.Context, id string, revision int64) (Credential, func(*sql.Tx) error, error) {
	c, err := s.Get(ctx, id)
	if err != nil {
		return c, nil, err
	}
	if c.Revision != revision {
		return c, nil, conflict()
	}
	client, current, err := s.Client(ctx, id)
	if err != nil {
		return c, nil, err
	}
	if current != revision {
		return c, nil, conflict()
	}
	if _, err = s.verify(ctx, &c, client); err != nil {
		return c, nil, err
	}
	data, _ := json.Marshal(c.Verification)
	return c, func(tx *sql.Tx) error {
		return changed(tx.Exec(`UPDATE cloudflare_credentials SET data_json=?,updated_at=? WHERE id=? AND revision=?`, string(data), s.now().UTC().Format(time.RFC3339Nano), id, revision))
	}, nil
}

func (s *Credentials) ConfirmWrite(ctx context.Context, id string, revision int64) error {
	return changed(s.db.ExecContext(ctx, `UPDATE cloudflare_credentials SET data_json=json_set(data_json,'$.writable',json('true'),'$.valid',json('true'),'$.visible',json('true')),updated_at=? WHERE id=? AND revision=?`, s.now().UTC().Format(time.RFC3339Nano), id, revision))
}

func (s *Credentials) Delete(tx *sql.Tx, id string, revision int64) error {
	var current int64
	err := tx.QueryRow("SELECT revision FROM cloudflare_credentials WHERE id=?", id).Scan(&current)
	if errors.Is(err, sql.ErrNoRows) {
		return apperr.New(404, apperr.CodeNotFound, "Cloudflare 凭据不存在", nil)
	}
	if err != nil {
		return err
	}
	if current != revision {
		return conflict()
	}
	return changed(tx.Exec(`DELETE FROM cloudflare_credentials WHERE id=? AND revision=?
 AND NOT EXISTS(SELECT 1 FROM certificates WHERE json_extract(config_json,'$.default_credential_id')=?)
 AND NOT EXISTS(SELECT 1 FROM certificate_dns_bindings WHERE credential_id=?)
 AND NOT EXISTS(SELECT 1 FROM certificate_challenges WHERE credential_id=? AND status NOT IN ('completed','failed'))`, id, revision, id, id, id))
}

// Share the in-flight limit across all clients for a given credential.
type limitedTransport struct {
	sem       chan struct{}
	transport http.RoundTripper
}

func (s *Credentials) limited(id string) http.RoundTripper {
	sem, _ := s.limits.LoadOrStore(id, make(chan struct{}, 2))
	return limitedTransport{sem.(chan struct{}), s.transport}
}
func (l limitedTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	select {
	case <-r.Context().Done():
		return nil, r.Context().Err()
	case l.sem <- struct{}{}:
	}
	defer func() { <-l.sem }()
	if l.transport == nil {
		l.transport = http.DefaultTransport
	}
	return l.transport.RoundTrip(r)
}
