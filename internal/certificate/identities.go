package certificate

import (
	"context"
	"database/sql"

	"github.com/kongshan4219/stackpier/internal/certificate/issuance"
	"github.com/kongshan4219/stackpier/internal/cloudflare"
)

func (s *Service) Credential(ctx context.Context, key, action, id string, in cloudflare.Input) (Reply, error) {
	return s.mutate(ctx, key, action, id, in, func() (change, error) {
		if id != "" && in.Revision < 1 || id == "" && in.Revision != 0 {
			return change{}, invalid("revision")
		}
		c := s.issuer.Credentials
		var v cloudflare.Credential
		var apply func(*sql.Tx) error
		var err error
		switch action {
		case "credential_delete":
			return change{status: 200, resource: id, result: map[string]bool{"deleted": true}, apply: func(tx *sql.Tx) error {
				if e := idle(ctx, tx, "credential", id); e != nil {
					return e
				}
				return c.Delete(tx, id, in.Revision)
			}}, nil
		case "verify":
			v, apply, err = c.PrepareVerify(ctx, id, in.Revision)
		default:
			v, apply, err = c.Prepare(ctx, id, in)
		}
		if err != nil {
			return change{}, err
		}
		status := 200
		if id == "" {
			status = 201
		}
		return change{status: status, resource: v.ID, result: v, apply: func(tx *sql.Tx) error {
			if e := idle(ctx, tx, "credential", v.ID); e != nil {
				return e
			}
			return apply(tx)
		}}, nil
	})
}

func (s *Service) Account(ctx context.Context, key, action, id string, in issuance.AccountInput) (Reply, error) {
	return s.mutate(ctx, key, action, id, in, func() (change, error) {
		if id != "" && in.Revision < 1 || id == "" && in.Revision != 0 {
			return change{}, invalid("revision")
		}
		if action == "account_delete" {
			return change{status: 200, resource: id, result: map[string]bool{"deleted": true}, apply: func(tx *sql.Tx) error {
				if e := idle(ctx, tx, "account", id); e != nil {
					return e
				}
				return s.issuer.DeleteAccount(tx, id, in.Revision)
			}, after: func(ok bool) {
				if ok {
					_ = s.issuer.RemoveAccountKey(id)
				}
			}}, nil
		}
		a, apply, async, err := s.issuer.PrepareAccount(ctx, id, in)
		if err != nil {
			return change{}, err
		}
		r := newRun(action, "manual")
		r.AccountID = &a.ID
		r.Stage = "account"
		write := func(tx *sql.Tx) error {
			if e := idle(ctx, tx, "account", a.ID); e != nil {
				return e
			}
			if e := apply(tx); e != nil {
				return e
			}
			if async {
				return s.insert(ctx, tx, r, "", nil)
			}
			return nil
		}
		if !async {
			return change{status: 200, resource: a.ID, result: a, apply: write}, nil
		}
		ch := r.accepted(a.ID, write)
		if id == "" {
			ch.after = func(committed bool) {
				if !committed {
					_ = s.issuer.RemoveAccountKey(a.ID)
				}
			}
		}
		return ch, nil
	})
}
