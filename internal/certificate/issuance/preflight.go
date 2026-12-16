package issuance

import (
	"context"
	"database/sql"
	"errors"
	"net"
	"slices"
	"strings"
	"time"

	"github.com/kongshan4219/stackpier/internal/apperr"
	"github.com/kongshan4219/stackpier/internal/certificate/material"
	"github.com/kongshan4219/stackpier/internal/cloudflare"
)

func wait(ctx context.Context, d time.Duration) error {
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-time.After(d):
		return nil
	}
}

type authority struct{ resolver *net.Resolver }

func host(s string) string { return strings.TrimSuffix(strings.ToLower(s), ".") }
func noData(err error) bool {
	var dnsErr *net.DNSError
	return errors.As(err, &dnsErr) && dnsErr.IsNotFound
}

// Walk every possible cut, including a delegation of _acme-challenge itself.
// A temporary resolver failure is never evidence that the parent is authoritative.
func (a authority) Check(ctx context.Context, name string, zone cloudflare.Zone) error {
	alias, err := a.resolver.LookupCNAME(ctx, name+".")
	if err != nil && !noData(err) {
		return err
	}
	if alias != "" && host(alias) != name {
		return conflict("delegation")
	}
	for n := name; n != ""; {
		ns, err := a.resolver.LookupNS(ctx, n+".")
		if err != nil && !noData(err) {
			return err
		}
		if len(ns) > 0 {
			if n != zone.Name || len(zone.NameServers) == 0 {
				return conflict("delegation")
			}
			for _, s := range ns {
				if !slices.ContainsFunc(zone.NameServers, func(z string) bool { return host(z) == host(s.Host) }) {
					return conflict("delegation")
				}
			}
			return nil
		}
		if n == zone.Name {
			break
		}
		_, n, _ = strings.Cut(n, ".")
	}
	return conflict("delegation")
}
func (a authority) TXT(ctx context.Context, name string, zone cloudflare.Zone) ([]string, error) {
	var last error
	for _, server := range zone.NameServers {
		d := net.Dialer{Timeout: 3 * time.Second}
		r := net.Resolver{PreferGo: true, Dial: func(ctx context.Context, network, _ string) (net.Conn, error) {
			return d.DialContext(ctx, network, net.JoinHostPort(host(server)+".", "53"))
		}}
		values, err := r.LookupTXT(ctx, name+".")
		if err == nil {
			return values, nil
		}
		last = err
	}
	return nil, last
}

func txtName(domain string) string { return "_acme-challenge." + strings.TrimPrefix(domain, "*.") }

type route struct {
	zone    cloudflare.Zone
	client  *cloudflare.Client
	binding Binding
}

func (e *Engine) Check(tx *sql.Tx, plan Plan) error {
	var ok bool
	if err := tx.QueryRow(`SELECT EXISTS(SELECT 1 FROM certificate_accounts WHERE id=? AND revision=? AND environment=? AND status='active')`, plan.AccountID, plan.AccountRevision, plan.Environment).Scan(&ok); err != nil {
		return err
	}
	if !ok {
		return conflict("account_changed")
	}
	for _, b := range plan.Bindings {
		if err := tx.QueryRow(`SELECT EXISTS(SELECT 1 FROM cloudflare_credentials WHERE id=? AND revision=? AND enabled=1)`, b.CredentialID, b.CredentialRevision).Scan(&ok); err != nil {
			return err
		}
		if !ok {
			return conflict("credential_changed")
		}
	}
	return nil
}

func (e *Engine) Preflight(ctx context.Context, accountID, defaultCredentialID string, domains []string, algorithm string, overrides []Binding) (Plan, error) {
	plan, _, err := e.routes(ctx, accountID, defaultCredentialID, domains, algorithm, overrides)
	var provider *cloudflare.Error
	if errors.As(err, &provider) {
		err = cloudflare.ProviderError(err)
	}
	return plan, err
}

func (e *Engine) routes(ctx context.Context, accountID, defaultID string, domains []string, algorithm string, overrides []Binding) (Plan, map[string]route, error) {
	var plan Plan
	domains, err := material.Domains(domains)
	if err != nil || algorithm != "ec_p256" && algorithm != "rsa_2048" {
		return plan, nil, invalid()
	}
	a, err := e.load(ctx, accountID)
	if err != nil {
		return plan, nil, err
	}
	if a.Status != "active" || a.url == "" {
		return plan, nil, conflict("account_disabled")
	}
	if _, err = e.acmeClient(a); err != nil {
		return plan, nil, err
	}
	plan = Plan{AccountID: accountID, AccountRevision: a.Revision, Environment: a.Environment, Domains: domains, KeyAlgorithm: algorithm}
	assigned := map[string]string{}
	var ids []string
	if defaultID != "" {
		ids = append(ids, defaultID)
	}
	for _, b := range overrides {
		if b.CredentialID == "" || b.ZoneID == "" || assigned[b.ZoneID] != "" {
			return plan, nil, invalid()
		}
		assigned[b.ZoneID] = b.CredentialID
		if !slices.Contains(ids, b.CredentialID) {
			ids = append(ids, b.CredentialID)
		}
	}
	var choices []route
	for _, id := range ids {
		client, rev, err := e.Credentials.Client(ctx, id)
		if err != nil {
			return plan, nil, err
		}
		zones, err := client.Zones(ctx)
		if err != nil {
			return plan, nil, err
		}
		for _, z := range zones {
			expected := assigned[z.ID]
			if expected == "" {
				expected = defaultID
			}
			if expected == id {
				choices = append(choices, route{z, client, Binding{ZoneID: z.ID, ZoneName: z.Name, CredentialID: id, CredentialRevision: rev}})
			}
		}
	}
	selected := map[string]route{}
	byZone := map[string]int{}
	for _, domain := range domains {
		name := txtName(domain)
		if len(name) > 253 {
			return plan, nil, invalid()
		}
		pick, ok := selected[name]
		if !ok {
			ambiguous := false
			for _, candidate := range choices {
				z := candidate.zone
				if !strings.HasSuffix(name, "."+z.Name) {
					continue
				}
				if len(z.Name) > len(pick.zone.Name) {
					pick = candidate
					ambiguous = false
				} else if len(z.Name) == len(pick.zone.Name) {
					ambiguous = true
				}
			}
			if ambiguous || pick.zone.Status != "active" || e.opts.DNS.Check(ctx, name, pick.zone) != nil {
				return plan, nil, apperr.New(502, apperr.CodeCertificateProviderFailed, "无法核实域名的权威 Zone", map[string]any{"reason": "zone_mismatch", "provider": "cloudflare", "domain": domain})
			}
			records, err := pick.client.Records(ctx, pick.zone.ID, name)
			if err != nil {
				return plan, nil, err
			}
			if slices.ContainsFunc(records, func(r cloudflare.Record) bool { return r.Type == "CNAME" || r.Type == "NS" }) {
				return plan, nil, conflict("delegation")
			}
			selected[name] = pick
		}
		index, ok := byZone[pick.zone.ID]
		if !ok {
			index = len(plan.Bindings)
			byZone[pick.zone.ID] = index
			plan.Bindings = append(plan.Bindings, pick.binding)
		}
		plan.Bindings[index].Domains = append(plan.Bindings[index].Domains, domain)
	}
	for zone := range assigned {
		if _, ok := byZone[zone]; !ok {
			return plan, nil, conflict("zone_mismatch")
		}
	}
	return plan, selected, nil
}
