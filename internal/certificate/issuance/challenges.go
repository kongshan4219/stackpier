package issuance

import (
	"context"
	"encoding/json"
	"errors"
	"net"
	"slices"
	"sort"
	"sync"
	"time"

	"github.com/google/uuid"
	"golang.org/x/crypto/acme"

	"github.com/kongshan4219/stackpier/internal/cloudflare"
)

// Values and challenge bodies stay in memory. Only the digest and the
// independent, randomly generated record comment are needed for recovery.
type challengeData struct {
	Authorization string `json:"authorization"`
	ZoneName      string `json:"zone_name"`
	Digest        string `json:"digest"`
	Operation     string `json:"operation"`
	Borrowed      bool   `json:"borrowed"`
	Accepted      bool   `json:"accepted"`
}
type challenge struct {
	id, orderID, credential, zone, name, recordID, status string
	revision                                              int64
	challengeData
}
type pending struct {
	domain, value string
	remote        *acme.Challenge
	challenge
}

func (e *Engine) challenges(ctx context.Context, id string) ([]challenge, error) {
	rows, err := e.db.QueryContext(ctx, `SELECT id,credential_id,credential_revision,zone_id,txt_name,COALESCE(record_id,''),status,data_json FROM certificate_challenges WHERE order_id=? AND status NOT IN ('completed','failed') ORDER BY zone_id,txt_name,id`, id)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var all []challenge
	for rows.Next() {
		var ch challenge
		var data []byte
		ch.orderID = id
		if err := rows.Scan(&ch.id, &ch.credential, &ch.revision, &ch.zone, &ch.name, &ch.recordID, &ch.status, &data); err != nil {
			return nil, err
		}
		if err := json.Unmarshal(data, &ch.challengeData); err != nil {
			return nil, err
		}
		all = append(all, ch)
	}
	return all, rows.Err()
}

func (e *Engine) saveChallenge(ctx context.Context, ch *challenge, status string) error {
	now := stamp(e.opts.Now())
	ch.status = status
	if ch.id == "" {
		ch.id = uuid.NewString()
		_, err := e.db.ExecContext(ctx, `INSERT INTO certificate_challenges(id,order_id,credential_id,credential_revision,zone_id,txt_name,record_id,status,data_json,created_at,updated_at)
  VALUES(?,?,?,?,?,?,NULLIF(?,''),?,?,?,?)`, ch.id, ch.orderID, ch.credential, ch.revision, ch.zone, ch.name, ch.recordID, status, jsonText(ch.challengeData), now, now)
		return err
	}
	return changed(e.db.ExecContext(ctx, `UPDATE certificate_challenges SET record_id=NULLIF(?,''),status=?,data_json=?,updated_at=? WHERE id=?`, ch.recordID, status, jsonText(ch.challengeData), now, ch.id))
}

func (ch challenge) matches(r cloudflare.Record) bool {
	return r.Type == "TXT" && r.Name == ch.name && digest([]byte(r.Content)) == ch.Digest
}
func (ch challenge) owns(r cloudflare.Record) bool {
	return ch.matches(r) && ch.Operation != "" && ch.Operation == r.Comment && !ch.Borrowed
}

func (e *Engine) recoverID(ctx context.Context, client *cloudflare.Client, ch *challenge) error {
	records, err := client.Records(ctx, ch.zone, ch.name)
	if err != nil {
		if delayed(err) {
			return err
		}
		return errUnknown
	}
	var id string
	for _, r := range records {
		if ch.owns(r) {
			if id != "" {
				return errUnknown
			}
			id = r.ID
		}
	}
	if id == "" {
		return errUnknown
	}
	ch.recordID = id
	if err = e.saveChallenge(ctx, ch, "pending"); err != nil {
		return errUnknown
	}
	return nil
}

func (e *Engine) present(ctx context.Context, client *cloudflare.Client, p *pending) error {
	ch := &p.challenge
	if ch.id != "" {
		if ch.recordID == "" {
			return e.recoverID(ctx, client, ch)
		}
		r, err := client.Get(ctx, ch.zone, ch.recordID)
		if delayed(err) {
			return err
		}
		if err != nil || r.ID != ch.recordID || !ch.matches(r) || !ch.Borrowed && !ch.owns(r) {
			return errUnknown
		}
		return nil
	}
	records, err := client.Records(ctx, ch.zone, ch.name)
	if err != nil {
		return err
	}
	for _, r := range records {
		if r.Type == "CNAME" || r.Type == "NS" {
			return errIdentity
		}
		if ch.matches(r) {
			ch.Borrowed = true
			ch.recordID = r.ID
			return e.saveChallenge(ctx, ch, "pending")
		}
	}
	ch.Operation = "stackpier-" + uuid.NewString()
	if err = e.saveChallenge(ctx, ch, "creating"); err != nil {
		return err
	}
	r, err := client.CreateTXT(ctx, ch.zone, ch.name, p.value, ch.Operation)
	if err != nil {
		var api *cloudflare.Error
		if errors.As(err, &api) && api.Status >= 400 && api.Status < 500 && api.Status != 408 {
			if updateErr := e.saveChallenge(ctx, ch, "failed"); updateErr != nil {
				return errUnknown
			}
			return err
		}
		if err = e.recoverID(ctx, client, ch); err != nil {
			return err
		}
	} else {
		if !ch.owns(r) {
			return errUnknown
		}
		ch.recordID = r.ID
		if err = e.saveChallenge(ctx, ch, "pending"); err != nil {
			return errUnknown
		}
	}
	return e.Credentials.ConfirmWrite(ctx, ch.credential, ch.revision)
}

// Never hold two names at once. Different credentials for a zone still
// serialize on the same (zone, name) pair, including during cleanup.
func (e *Engine) locked(ctx context.Context, ch challenge, fn func() error) error {
	lock, _ := e.groups.LoadOrStore(ch.zone+"/"+ch.name, make(chan struct{}, 1))
	sem := lock.(chan struct{})
	select {
	case <-ctx.Done():
		return ctx.Err()
	case sem <- struct{}{}:
	}
	defer func() { <-sem }()
	return fn()
}

func (e *Engine) propagate(parent context.Context, g []*pending, r route) error {
	ctx, cancel := context.WithTimeout(parent, 5*time.Minute)
	defer cancel()
	left := 5 * time.Minute
	// Keep only the last observation category, never raw DNS errors or TXT values.
	reason := errTimeout
	for delay := 3 * time.Second; left > 0; delay = min(15*time.Second, delay*2) {
		d := min(delay, left)
		if err := e.opts.Wait(ctx, d); err != nil {
			return reason
		}
		left -= d
		if e.doh != nil && e.visibleOverHTTPS(ctx, g) {
			return nil
		}
		if ctx.Err() != nil {
			return reason
		}
		values, err := e.opts.DNS.TXT(ctx, g[0].name, r.zone)
		reason = errTimeout
		if err != nil {
			var networkErr net.Error
			switch {
			case noData(err):
				// A negative response is expected before propagation.
			case errors.As(err, &networkErr) && networkErr.Timeout():
				reason = errDNSQueryTimeout
			default:
				reason = errDNSQueryFailed
			}
			continue
		}
		if containsGroup(values, g) {
			return nil
		}
	}
	return reason
}

func (e *Engine) prepareGroups(ctx context.Context, routes map[string]route, pendingList []*pending) error {
	grouped := map[string][]*pending{}
	var names []string
	for _, p := range pendingList {
		if grouped[p.name] == nil {
			names = append(names, p.name)
		}
		grouped[p.name] = append(grouped[p.name], p)
	}
	sort.Strings(names)
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	var tasks sync.WaitGroup
	var once sync.Once
	var problem error
	sem := make(chan struct{}, 4)
	for _, name := range names {
		if ctx.Err() != nil {
			break
		}
		sem <- struct{}{}
		tasks.Go(func() {
			defer func() { <-sem }()
			group := grouped[name]
			r := routes[name]
			err := e.locked(ctx, group[0].challenge, func() error {
				for _, p := range group {
					if err := e.present(ctx, r.client, p); err != nil {
						return err
					}
				}
				return nil
			})
			if err == nil {
				err = e.propagate(ctx, group, r)
			}
			if err != nil {
				once.Do(func() { problem = err; cancel() })
			}
		})
	}
	tasks.Wait()
	if problem != nil {
		return problem
	}
	return ctx.Err()
}

func (e *Engine) authorize(ctx context.Context, c *acme.Client, o *order, routes map[string]route, progress func(string, string, string)) error {
	prior, err := e.challenges(ctx, o.id)
	if err != nil {
		return err
	}
	var list []*pending
	var names []string
	for _, url := range o.Authorizations {
		auth, err := c.GetAuthorization(ctx, url)
		if err != nil {
			return err
		}
		domain := auth.Identifier.Value
		if auth.Wildcard {
			domain = "*." + domain
		}
		if auth.Identifier.Type != "dns" || !slices.Contains(o.Plan.Domains, domain) {
			return errIdentity
		}
		names = append(names, domain)
		if auth.Status == acme.StatusValid {
			progress(domain, "validation", "succeeded")
			continue
		}
		if auth.Status == acme.StatusInvalid || auth.Status == acme.StatusExpired || auth.Status == acme.StatusRevoked || auth.Status == acme.StatusDeactivated {
			return errRejected
		}
		if auth.Status != acme.StatusPending {
			return errUnknown
		}
		var remote *acme.Challenge
		for _, ch := range auth.Challenges {
			if ch.Type == "dns-01" {
				remote = ch
				break
			}
		}
		if remote == nil || remote.Token == "" || !trusted(c, remote.URI) {
			return errUnknown
		}
		value, err := c.DNS01ChallengeRecord(remote.Token)
		if err != nil {
			return err
		}
		name := txtName(domain)
		b := routes[name].binding
		ch := challenge{orderID: o.id, credential: b.CredentialID, revision: b.CredentialRevision, zone: b.ZoneID, name: name,
			challengeData: challengeData{Authorization: url, ZoneName: b.ZoneName, Digest: digest([]byte(value))}}
		for _, previous := range prior {
			if previous.Authorization != url {
				continue
			}
			if previous.Digest != ch.Digest || previous.zone != ch.zone || previous.ZoneName != ch.ZoneName || previous.name != name || previous.credential != ch.credential {
				return errIdentity
			}
			ch = previous
		}
		list = append(list, &pending{domain, value, remote, ch})
		progress(domain, "dns", "running")
	}
	if !sameNames(names, o.Plan.Domains) {
		return errIdentity
	}
	if err = e.prepareGroups(ctx, routes, list); err != nil {
		return err
	}
	for _, p := range list {
		progress(p.domain, "dns", "succeeded")
		progress(p.domain, "validation", "running")
		if !p.Accepted && p.remote.Status == acme.StatusPending {
			p.Accepted = true
			if err = e.saveChallenge(ctx, &p.challenge, "pending"); err != nil {
				return err
			}
			if _, err = c.Accept(ctx, p.remote); err != nil {
				if refused(err) {
					// The CA explicitly refused this request before starting
					// validation. Recheck the authorization before resubmitting.
					p.Accepted = false
					if dbErr := e.saveChallenge(ctx, &p.challenge, "pending"); dbErr == nil {
						return err
					}
				}
				return errUnknown
			}
		}
		if _, err = c.WaitAuthorization(ctx, p.Authorization); err != nil {
			var invalid *acme.AuthorizationError
			if errors.As(err, &invalid) {
				return errRejected
			}
			return err
		}
		progress(p.domain, "validation", "succeeded")
	}
	return nil
}
