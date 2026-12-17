package certificate

import (
	"context"
	"crypto/hmac"
	"crypto/x509"
	"database/sql"
	"encoding/json"
	"errors"
	"slices"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/kongshan4219/stackpier/internal/apperr"
	"github.com/kongshan4219/stackpier/internal/certificate/issuance"
	"github.com/kongshan4219/stackpier/internal/certificate/material"
	"github.com/kongshan4219/stackpier/internal/clock"
)

type Options struct {
	Roots       *x509.CertPool
	Material    *material.Store
	Issuance    issuance.Options
	Now         func() time.Time
	WebhookIDs  []string
	Send        func(context.Context, string, string) string
	Enter       func() (func(), bool)
	Concurrency int
}

type Service struct {
	db      *sql.DB
	files   *material.Store
	issuer  *issuance.Engine
	opts    Options
	wake    chan struct{}
	gate    sync.RWMutex
	stopped bool
}

func New(db *sql.DB, dir string, opts Options) *Service {
	if opts.Now == nil {
		opts.Now = clock.Now
	}
	if opts.Issuance.Now == nil {
		opts.Issuance.Now = opts.Now
	}
	if opts.Concurrency < 1 {
		opts.Concurrency = 4
	}
	m := opts.Material
	if m == nil {
		m = material.New(db, dir)
	}
	if m.Roots == nil {
		m.Roots = opts.Roots
	}
	if m.Now == nil {
		m.Now = opts.Now
	}
	return &Service{db: db, files: m, issuer: issuance.New(db, m, opts.Issuance), opts: opts, wake: make(chan struct{}, 1)}
}

func (s *Service) Initialize() error        { return s.files.Initialize() }
func (s *Service) StopAdmission()           { s.gate.Lock(); s.stopped = true; s.gate.Unlock() }
func (s *Service) Issuer() *issuance.Engine { return s.issuer }
func (s *Service) Material() *material.Store { return s.files }
func (s *Service) SyncOptions() Options     { return s.opts }
func (s *Service) now() time.Time           { return s.opts.Now().In(clock.Location()) }
func stamp(t time.Time) string              { return t.UTC().Format("2006-01-02T15:04:05.000000000Z") }
func optional(v string) *string {
	if v == "" {
		return nil
	}
	return &v
}
func value(p *string) string {
	if p == nil {
		return ""
	}
	return *p
}
func encode(v any) string {
	b, err := json.Marshal(v)
	if err != nil {
		panic(err)
	}
	return string(b)
}

func invalid(field string) error {
	return apperr.New(400, apperr.CodeValidationError, "请检查输入字段", map[string]string{"field": field})
}
func conflict(reason string) error {
	return apperr.New(409, apperr.CodeConflict, "操作范围或状态已变化，请重新核对", map[string]string{"reason": reason})
}
func busy(id string) error {
	return apperr.New(409, apperr.CodeConflict, "已有执行正在进行", map[string]string{"reason": "busy", "active_run_id": id})
}
func missing(kind, id string) error {
	return apperr.New(404, apperr.CodeNotFound, "资源不存在", map[string]string{"resource": kind, "id": id})
}
func unavailable(reason string) error {
	return apperr.New(503, apperr.CodeCertificateUnavailable, "证书存储或发布能力不可用", map[string]string{"reason": reason})
}
func materialError(err error) error {
	switch {
	case err == nil:
		return nil
	case errors.Is(err, material.ErrInvalid):
		return apperr.New(422, apperr.CodeCertificateInvalid, "证书或私钥校验失败", map[string]string{"reason": "invalid_material"})
	case errors.Is(err, material.ErrConflict):
		return conflict("path_conflict")
	case errors.Is(err, material.ErrProtected):
		return conflict("protected")
	case errors.Is(err, material.ErrUnknown):
		return conflict("outcome_unknown")
	case errors.Is(err, material.ErrKey):
		return unavailable("key_unavailable")
	case errors.Is(err, material.ErrUnsupported):
		return unavailable("publish_unsupported")
	case errors.Is(err, material.ErrTrust):
		return unavailable("public_roots_unavailable")
	default:
		return unavailable("storage_unavailable")
	}
}

type Reply struct {
	Status int
	Data   json.RawMessage
}

type change struct {
	status        int
	resource, run string
	result        any
	apply         func(*sql.Tx) error
	after         func(committed bool)
}

func (s *Service) Request(ctx context.Context, key string) (Request, error) {
	var r Request
	id, e := uuid.Parse(key)
	if e != nil || id == uuid.Nil || id.String() != key {
		return r, invalid("key")
	}
	err := s.db.QueryRowContext(ctx, "SELECT status,resource_id,run_id FROM certificate_requests WHERE key=?", key).Scan(&r.Status, &r.ResourceID, &r.RunID)
	if errors.Is(err, sql.ErrNoRows) {
		err = nil
	}
	return r, err
}

// Read-only preparation may involve an upstream query. Only the bounded local
// apply step, its revision checks and the receipt share a write transaction.
func (s *Service) mutate(ctx context.Context, key, action, id string, input any, prepare func() (change, error)) (Reply, error) {
	uid, err := uuid.Parse(key)
	if err != nil || uid == uuid.Nil || uid.String() != key {
		return Reply{}, invalid("Idempotency-Key")
	}
	digest, err := s.files.Digest([]byte(encode([]any{"request", key, action, id, input})))
	if err != nil {
		return Reply{}, materialError(err)
	}
	replay := func(q queryer) (Reply, bool, error) {
		var reply Reply
		var saved, raw string
		err := q.QueryRowContext(ctx, "SELECT digest,status,data_json FROM certificate_requests WHERE key=?", key).Scan(&saved, &reply.Status, &raw)
		if errors.Is(err, sql.ErrNoRows) {
			return reply, false, nil
		}
		if err != nil {
			return reply, false, err
		}
		if !hmac.Equal([]byte(saved), []byte(digest)) {
			return Reply{}, false, conflict("idempotency_key")
		}
		reply.Data = json.RawMessage(raw)
		return reply, true, nil
	}
	if result, ok, e := replay(s.db); ok || e != nil {
		return result, e
	}
	ch, err := prepare()
	if err != nil {
		if result, ok, e := replay(s.db); ok || e != nil {
			return result, e
		}
		return Reply{}, err
	}
	committed := false
	if ch.after != nil {
		defer func() { ch.after(committed) }()
	}
	s.gate.RLock()
	defer s.gate.RUnlock()
	if s.stopped {
		return Reply{}, unavailable("stopping")
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return Reply{}, err
	}
	defer tx.Rollback()
	if result, ok, e := replay(tx); ok || e != nil {
		return result, e
	}
	if err = ch.apply(tx); err != nil {
		return Reply{}, err
	}
	raw, err := json.Marshal(ch.result)
	if err != nil {
		return Reply{}, err
	}
	_, err = tx.ExecContext(ctx, "INSERT INTO certificate_requests(key,action,resource_id,digest,status,run_id,data_json,created_at) VALUES(?,?,?,?,?,?,?,?)", key, action, ch.resource, digest, ch.status, optional(ch.run), string(raw), stamp(s.now()))
	if err != nil {
		return Reply{}, err
	}
	if err = tx.Commit(); err != nil {
		return Reply{}, err
	}
	committed = true
	select {
	case s.wake <- struct{}{}:
	default:
	}
	return Reply{ch.status, raw}, nil
}

type queryer interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
}

func (s *Service) Settings(ctx context.Context) (Settings, error) {
	var v Settings
	var raw string
	err := s.db.QueryRowContext(ctx, "SELECT revision,check_time,webhook_ids FROM certificate_settings WHERE id=1").Scan(&v.Revision, &v.CheckTime, &raw)
	if err != nil {
		return v, err
	}
	if err = json.Unmarshal([]byte(raw), &v.WebhookIDs); err != nil {
		return v, err
	}
	v.AvailableWebhookIDs = append([]string{}, s.opts.WebhookIDs...)
	support := s.files.Supported()
	v.PublishSupported = support == nil
	if !v.PublishSupported {
		v.Reason = "publish_unsupported"
		if errors.Is(support, material.ErrKey) {
			v.Reason = "key_unavailable"
		} else if errors.Is(support, material.ErrTrust) {
			v.Reason = "public_roots_unavailable"
		}
	}
	return v, nil
}

type SettingsInput struct {
	Revision   int      `json:"revision"`
	CheckTime  string   `json:"check_time"`
	WebhookIDs []string `json:"webhook_ids"`
}

func (s *Service) UpdateSettings(ctx context.Context, key string, in SettingsInput) (Reply, error) {
	return s.mutate(ctx, key, "settings", "1", in, func() (change, error) {
		v, err := s.Settings(ctx)
		if err != nil {
			return change{}, err
		}
		if in.Revision < 1 {
			return change{}, invalid("revision")
		}
		if in.Revision != v.Revision {
			return change{}, conflict("revision")
		}
		if _, e := dailyCron(in.CheckTime); e != nil {
			return change{}, invalid("check_time")
		}
		if in.WebhookIDs == nil {
			return change{}, invalid("webhook_ids")
		}
		for i, id := range in.WebhookIDs {
			if !slices.Contains(v.AvailableWebhookIDs, id) || slices.Contains(in.WebhookIDs[:i], id) {
				return change{}, invalid("webhook_ids")
			}
		}
		v.Revision++
		v.CheckTime = in.CheckTime
		v.WebhookIDs = in.WebhookIDs
		return change{status: 200, resource: "1", result: v, apply: func(tx *sql.Tx) error {
			now := s.now()
			res, err := tx.ExecContext(ctx, `UPDATE certificate_settings SET revision=?,cursor=CASE WHEN check_time<>? THEN ? ELSE cursor END,check_time=?,webhook_ids=?,updated_at=? WHERE id=1 AND revision=?`, v.Revision, v.CheckTime, stamp(now), v.CheckTime, encode(v.WebhookIDs), stamp(now), in.Revision)
			if err != nil {
				return err
			}
			if n, _ := res.RowsAffected(); n != 1 {
				return conflict("revision")
			}
			return nil
		}}, nil
	})
}
