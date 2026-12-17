package certificate

import (
	"context"
	"crypto/hmac"
	"database/sql"
	"errors"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/kongshan4219/stackpier/internal/apperr"
	"github.com/kongshan4219/stackpier/internal/certificate/issuance"
	"github.com/kongshan4219/stackpier/internal/certificate/material"
)

type proposal struct {
	Preview
	original record
	identity string
	plan     issuance.Plan
}

func (s *Service) proof(p proposal, action string, in Input, expires string) (string, error) {
	in.ConfirmToken, in.ConfirmDirectoryName = "", ""
	raw := encode([]any{"confirmation", action, in, p.Scope, p.Warnings, p.identity, p.plan, expires})
	digest, err := s.files.Digest([]byte(raw))
	if err != nil {
		return "", materialError(err)
	}
	return expires + "." + digest, nil
}

func (s *Service) Preview(ctx context.Context, action, id string, in Input) (Preview, error) {
	p, err := s.propose(ctx, action, id, in)
	if err != nil {
		return Preview{}, err
	}
	p.ExpiresAt = s.now().Add(10 * time.Minute)
	if len(p.Blockers) == 0 {
		p.ConfirmToken, err = s.proof(p, action, in, strconv.FormatInt(p.ExpiresAt.UnixNano(), 10))
	}
	return p.Preview, err
}

func (s *Service) Submit(ctx context.Context, key, action, id string, in Input) (Reply, error) {
	return s.mutate(ctx, key, action, id, in, func() (change, error) {
		if action == "retry" || action == "reconcile" {
			return s.retry(ctx, id, action, in)
		}
		if id != "" {
			if e := idle(ctx, s.db, "certificate", id); e != nil {
				return change{}, e
			}
		}
		if action == "check" {
			r, err := s.checkRun(ctx, id, "manual")
			if err != nil {
				return change{}, err
			}
			if r.Definition.Revision != in.Revision {
				return change{}, conflict("revision")
			}
			return r.accepted(id, func(tx *sql.Tx) error { return s.admitCheck(ctx, tx, r, "") }), nil
		}
		p, e := s.propose(ctx, action, id, in)
		if e != nil {
			return change{}, e
		}
		if len(p.Blockers) > 0 {
			if slices.Contains(p.Blockers, "public_roots_unavailable") {
				return change{}, unavailable("public_roots_unavailable")
			}
			if slices.Contains(p.Blockers, "publish_unsupported") {
				return change{}, unavailable("publish_unsupported")
			}
			if slices.Contains(p.Blockers, "sync_targets_exist") {
				return change{}, apperr.New(409, apperr.CodeConflict, "存在服务器证书同步关系，请先解除后再删除证书", map[string]any{"reason": "sync_targets_exist", "target_ids": p.Scope.SyncTargetIDs})
			}
			return change{}, conflict(p.Blockers[0])
		}
		if action == "delete" && in.ConfirmDirectoryName != p.Scope.DirectoryName {
			return change{}, conflict("directory_name")
		}
		expires, _, _ := strings.Cut(in.ConfirmToken, ".")
		n, e := strconv.ParseInt(expires, 10, 64)
		if e != nil || !s.now().Before(time.Unix(0, n)) {
			return change{}, conflict("preview_expired")
		}
		expected, e := s.proof(p, action, in, expires)
		if e != nil {
			return change{}, e
		}
		if !hmac.Equal([]byte(expected), []byte(in.ConfirmToken)) {
			return change{}, conflict("preview_changed")
		}
		return s.accept(ctx, p, action, in)
	})
}

func pending(ctx context.Context, q queryer, id string) (bool, error) {
	var yes bool
	err := q.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM certificate_file_operations WHERE certificate_id=? AND stage<>'done')
 OR EXISTS(SELECT 1 FROM certificate_orders o JOIN certificate_runs r ON o.run_id=r.id WHERE r.certificate_id=? AND o.status NOT IN ('completed','failed'))
 OR EXISTS(SELECT 1 FROM certificate_runs r WHERE r.certificate_id=? AND (r.status='needs_review' OR (r.status='failed' AND r.stage='publish')) AND NOT EXISTS(SELECT 1 FROM certificate_runs child WHERE child.parent_run_id=r.id AND child.stage<>'notification'))`, id, id, id).Scan(&yes)
	return yes, err
}

func waitingForProvider(ctx context.Context, q queryer, id string) (bool, error) {
	var waiting bool
	err := q.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM certificate_runs WHERE certificate_id=? AND json_extract(data_json,'$.next_retry_at') IS NOT NULL AND stage NOT IN ('cleanup','notification'))`, id).Scan(&waiting)
	return waiting, err
}

// Provider deadlines outlive a superseded configuration or retry. Use
// SQLite only to shortlist instants with differing RFC3339 offsets, then
// compare the original timestamp at Go precision.
func providerLimit(ctx context.Context, q queryer, id string, now time.Time) (time.Time, error) {
	var raw string
	err := q.QueryRowContext(ctx, `SELECT json_extract(data_json,'$.ProviderNotBefore')
 FROM certificate_runs WHERE certificate_id=?
 AND julianday(json_extract(data_json,'$.ProviderNotBefore'))>=julianday(?)
 ORDER BY julianday(json_extract(data_json,'$.ProviderNotBefore')) DESC LIMIT 1`, id, stamp(now)).Scan(&raw)
	if errors.Is(err, sql.ErrNoRows) {
		return time.Time{}, nil
	}
	if err != nil {
		return time.Time{}, err
	}
	until, err := time.Parse(time.RFC3339Nano, raw)
	if err != nil || !now.Before(until) {
		return time.Time{}, err
	}
	return until, nil
}

func (s *Service) propose(ctx context.Context, action, id string, in Input) (proposal, error) {
	p := proposal{Preview: Preview{Warnings: []string{}, Blockers: []string{}}}
	scope := &p.Scope
	d := &scope.Definition
	if id == "" {
		*d = Definition{Source: "acme", KeyAlgorithm: "ec_p256", RenewBeforeDays: 15, AutoRenew: true, DNSBindings: []issuance.Binding{}, AdditionalDomains: []string{}}
	} else {
		c, err := readRecord(ctx, s.db, id)
		if err != nil {
			return p, err
		}
		if c.Revision != in.Revision {
			return p, conflict("revision")
		}
		*d = c.Definition
		p.original = c
		if err = idle(ctx, s.db, "certificate", id); err != nil {
			var ae *apperr.AppError
			if !errors.As(err, &ae) {
				return p, err
			}
			p.Blockers = append(p.Blockers, "busy")
		}
		unresolved, err := pending(ctx, s.db, id)
		if err != nil {
			return p, err
		}
		if unresolved || c.Pending != nil {
			p.Blockers = append(p.Blockers, "operation_pending")
			scope.PendingMaterials = true
		}
		if action == "renew" {
			waiting, e := waitingForProvider(ctx, s.db, id)
			if e != nil {
				return p, e
			}
			if waiting {
				p.Blockers = append(p.Blockers, "retry_pending")
			}
		}
		all, err := s.Versions(ctx, id)
		if err != nil {
			return p, err
		}
		if c.Current != nil {
			actual, e := version(all, *c.Current)
			if e != nil {
				return p, e
			}
			scope.CurrentVersion = &actual
		}
		switch action {
		case "delete":
			scope.Versions = all
			state, e := cleanupState(ctx, s.db, id)
			if e != nil {
				return p, e
			}
			if state == "pending" || state == "needs_review" {
				p.Blockers = append(p.Blockers, "cleanup_pending")
			}
			targetIDs, e := syncTargetIDs(ctx, s.db, id)
			if e != nil {
				return p, e
			}
			if len(targetIDs) > 0 {
				scope.SyncTargetIDs = targetIDs
				p.Blockers = append(p.Blockers, "sync_targets_exist")
			}
			p.Warnings = append(p.Warnings, "无法枚举外部使用者。彻底删除后它们将无法再从该路径获取证书，已有外部副本不会删除。")
		case "restore", "delete_version":
			if in.VersionID == "" {
				return p, invalid("version_id")
			}
			v, e := version(all, in.VersionID)
			if e != nil {
				return p, e
			}
			scope.Candidate = &v
			if action == "restore" {
				if !v.CanRestore {
					p.Blockers = append(p.Blockers, "not_restorable")
				}
				p.Warnings = append(p.Warnings, "恢复后自动续签将暂停，需手动重新开启。")
			} else if len(v.ProtectedReasons) > 0 {
				p.Blockers = append(p.Blockers, "protected")
			}
		}
	}
	if in.Name != nil {
		d.Name = strings.TrimSpace(*in.Name)
	}
	if d.Name == "" {
		return p, invalid("name")
	}
	if action == "import" {
		v, e := s.files.Validate(in.Input, nil)
		if e != nil {
			return p, materialError(e)
		}
		v.Source = "import"
		scope.Candidate = &v
		if id == "" {
			d.Source = "import"
			d.AutoRenew = false
			d.KeyAlgorithm = v.KeyAlgorithm
			d.PrimaryDomain, d.AdditionalDomains = v.Domains[0], v.Domains[1:]
		} else if scope.CurrentVersion != nil {
			for _, domain := range scope.CurrentVersion.Domains {
				if !slices.Contains(v.Domains, domain) {
					p.Warnings = append(p.Warnings, "新版本未覆盖原有域名，请核对域名差异。")
					break
				}
			}
		}
	}
	if action == "configure" || action == "issue" {
		if in.PrimaryDomain != nil {
			d.PrimaryDomain = *in.PrimaryDomain
		}
		if in.AdditionalDomains != nil {
			d.AdditionalDomains = *in.AdditionalDomains
		}
		names, e := material.Domains(d.domains())
		if e != nil {
			return p, invalid("primary_domain")
		}
		d.PrimaryDomain, d.AdditionalDomains = names[0], names[1:]
		if in.KeyAlgorithm != nil {
			d.KeyAlgorithm = *in.KeyAlgorithm
		}
		if d.KeyAlgorithm != "ec_p256" && d.KeyAlgorithm != "rsa_2048" {
			return p, invalid("key_algorithm")
		}
		if in.RenewBeforeDays != nil {
			d.RenewBeforeDays = *in.RenewBeforeDays
		}
		if d.RenewBeforeDays < 1 {
			return p, invalid("renew_before_days")
		}
		if in.AutoRenew != nil {
			d.AutoRenew = *in.AutoRenew
		}
		if in.AccountID != nil {
			d.AccountID = in.AccountID
			d.Source = "acme"
		}
		if e := applyBindings(d, in); e != nil {
			return p, e
		}
		if d.Source == "import" && (d.AutoRenew || in.DNSBindings != nil || in.DefaultCredentialID != nil) {
			return p, invalid("account_id")
		}
	}
	if id == "" {
		dir, e := material.Directory(value(in.DirectoryName), d.PrimaryDomain)
		if e != nil {
			return p, invalid("directory_name")
		}
		d.DirectoryName = dir
		var occupied bool
		if e = s.db.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM certificates WHERE directory_name=?)", dir).Scan(&occupied); e != nil {
			return p, e
		}
		if occupied {
			p.Blockers = append(p.Blockers, "path_conflict")
		}
	}
	scope.Paths = s.files.Paths(d.DirectoryName)
	state, identity, e := s.files.Inspect(ctx, id, d.DirectoryName)
	scope.DirectoryState, p.identity = state, identity
	if e != nil || state != "consistent" && state != "unpublished" {
		p.Blockers = append(p.Blockers, "path_conflict")
	}
	if support := s.files.Supported(); action != "configure" && support != nil {
		if errors.Is(support, material.ErrTrust) {
			p.Blockers = append(p.Blockers, "public_roots_unavailable")
		} else {
			p.Blockers = append(p.Blockers, "publish_unsupported")
		}
	}
	if action == "renew" && d.Source != "acme" {
		return p, conflict("not_applicable")
	}
	if action == "issue" || action == "renew" || action == "configure" && d.Source == "acme" && (d.AutoRenew || in.AccountID != nil || in.DefaultCredentialID != nil || in.DNSBindings != nil || in.PrimaryDomain != nil || in.AdditionalDomains != nil) {
		if id != "" {
			until, err := providerLimit(ctx, s.db, id, s.now())
			if err != nil {
				return p, err
			}
			if !until.IsZero() {
				p.Blockers = append(p.Blockers, "rate_limited")
				return p, nil
			}
		}
		if value(d.AccountID) == "" {
			return p, invalid("account_id")
		}
		if value(d.DefaultCredentialID) == "" && len(d.DNSBindings) == 0 {
			return p, invalid("default_credential_id")
		}
		plan, e := s.issuer.Preflight(ctx, *d.AccountID, value(d.DefaultCredentialID), d.domains(), d.KeyAlgorithm, d.DNSBindings)
		if e != nil {
			return p, e
		}
		scope.Environment, d.DNSBindings, p.plan = plan.Environment, plan.Bindings, plan
	}
	return p, nil
}

func applyBindings(d *Definition, in Input) error {
	if in.DefaultCredentialID != nil {
		if *in.DefaultCredentialID == "" {
			return invalid("default_credential_id")
		}
		// Only implicit assignments follow a changed default. A caller can
		// deliberately replace all overrides by supplying an explicit array.
		old := value(d.DefaultCredentialID)
		if old != *in.DefaultCredentialID && in.DNSBindings == nil {
			d.DNSBindings = slices.DeleteFunc(slices.Clone(d.DNSBindings), func(b issuance.Binding) bool { return b.CredentialID == old })
		}
		d.DefaultCredentialID = in.DefaultCredentialID
	}
	if in.DNSBindings != nil {
		d.DNSBindings = []issuance.Binding{}
		for _, b := range *in.DNSBindings {
			if b.CredentialID == "" || b.ZoneID == "" {
				return invalid("dns_bindings")
			}
			d.DNSBindings = append(d.DNSBindings, issuance.Binding{ZoneID: b.ZoneID, CredentialID: b.CredentialID})
		}
	}
	return nil
}

func (s *Service) accept(ctx context.Context, p proposal, action string, in Input) (change, error) {
	d := p.Scope.Definition
	create := d.ID == ""
	if create {
		d.ID = uuid.NewString()
		d.Revision = 1
	}
	if action == "configure" {
		d.Revision++
	}
	r := newRun(action, "manual")
	r.Definition, r.Plan, r.Identity = d, p.plan, p.identity
	r.CertificateID, r.AccountID, r.BeforeVersionID, r.VersionID = &d.ID, d.AccountID, p.original.Current, in.VersionID
	var sealed []byte
	if action == "import" {
		var err error
		sealed, err = s.files.Seal("import", r.ID, []byte(encode(in.Input)))
		if err != nil {
			return change{}, materialError(err)
		}
	}
	apply := func(tx *sql.Tx) error {
		if create {
			var occupied bool
			if err := tx.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM certificates WHERE directory_name=?)", d.DirectoryName).Scan(&occupied); err != nil {
				return err
			}
			if occupied {
				return conflict("path_conflict")
			}
		} else {
			if err := idle(ctx, tx, "certificate", d.ID); err != nil {
				return err
			}
			latest, err := readRecord(ctx, tx, d.ID)
			if err != nil {
				return err
			}
			if latest.Revision != p.original.Revision || value(latest.Current) != value(p.original.Current) || latest.Pending != nil {
				return conflict("revision")
			}
			unresolved, err := pending(ctx, tx, d.ID)
			if err != nil {
				return err
			}
			if unresolved {
				return conflict("operation_pending")
			}
			if action == "renew" {
				waiting, e := waitingForProvider(ctx, tx, d.ID)
				if e != nil {
					return e
				}
				if waiting {
					return conflict("retry_pending")
				}
			}
			if action == "delete" {
				state, e := cleanupState(ctx, tx, d.ID)
				if e != nil {
					return e
				}
				if state == "pending" || state == "needs_review" {
					return conflict("cleanup_pending")
				}
				targetIDs, e := syncTargetIDs(ctx, tx, d.ID)
				if e != nil {
					return e
				}
				if len(targetIDs) > 0 {
					return apperr.New(409, apperr.CodeConflict, "存在服务器证书同步关系，请先解除后再删除证书", map[string]any{"reason": "sync_targets_exist", "target_ids": targetIDs})
				}
			}
		}
		if p.plan.AccountID != "" {
			if !create {
				until, e := providerLimit(ctx, tx, d.ID, s.now())
				if e != nil {
					return e
				}
				if !until.IsZero() {
					return conflict("rate_limited")
				}
			}
			if e := idle(ctx, tx, "account_write", p.plan.AccountID); e != nil {
				return e
			}
			if e := s.issuer.Check(tx, p.plan); e != nil {
				return e
			}
		}
		if create || action == "configure" {
			now := stamp(s.now())
			var err error
			if create {
				_, err = tx.ExecContext(ctx, `INSERT INTO certificates(id,name,directory_name,source,account_id,auto_renew,config_json,created_at,updated_at) VALUES(?,?,?,?,?,?,?,?,?)`, d.ID, d.Name, d.DirectoryName, d.Source, d.AccountID, d.AutoRenew, encode(d), now, now)
			} else {
				_, err = tx.ExecContext(ctx, `UPDATE certificates SET name=?,revision=?,source=?,account_id=?,auto_renew=?,config_json=?,updated_at=? WHERE id=?`, d.Name, d.Revision, d.Source, d.AccountID, d.AutoRenew, encode(d), now, d.ID)
			}
			if err != nil {
				return err
			}
			if _, err = tx.ExecContext(ctx, "DELETE FROM certificate_dns_bindings WHERE certificate_id=?", d.ID); err != nil {
				return err
			}
			for _, b := range d.DNSBindings {
				if _, err = tx.ExecContext(ctx, "INSERT INTO certificate_dns_bindings(certificate_id,zone_id,zone_name,credential_id) VALUES(?,?,?,?)", d.ID, b.ZoneID, b.ZoneName, b.CredentialID); err != nil {
					return err
				}
			}
			if !create {
				return nil
			}
		}
		return s.insert(ctx, tx, r, "", sealed)
	}
	if action == "configure" {
		return change{status: 200, resource: d.ID, result: d, apply: apply}, nil
	}
	return r.accepted(d.ID, apply), nil
}
