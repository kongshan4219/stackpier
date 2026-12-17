package certificate

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"time"

	"github.com/kongshan4219/stackpier/internal/certificate/material"
)

type record struct {
	Definition
	Current, Pending *string
	CreatedAt        time.Time
}

func (d Definition) domains() []string {
	return append([]string{d.PrimaryDomain}, d.AdditionalDomains...)
}

func readRecord(ctx context.Context, q queryer, id string) (record, error) {
	var raw, created string
	var c record
	var revision int
	var auto bool
	err := q.QueryRowContext(ctx, `SELECT config_json,revision,auto_renew,current_version_id,pending_version_id,created_at FROM certificates WHERE id=?`, id).Scan(&raw, &revision, &auto, &c.Current, &c.Pending, &created)
	if errors.Is(err, sql.ErrNoRows) {
		return c, missing("certificate", id)
	}
	if err != nil {
		return c, err
	}
	if err = json.Unmarshal([]byte(raw), &c.Definition); err != nil {
		return c, err
	}
	c.Revision, c.AutoRenew = revision, auto
	c.CreatedAt, err = time.Parse(time.RFC3339Nano, created)
	return c, err
}

func (s *Service) Versions(ctx context.Context, id string) ([]material.Version, error) {
	c, err := readRecord(ctx, s.db, id)
	if err != nil {
		return nil, err
	}
	versions, err := s.files.Versions(ctx, id, c.domains())
	return versions, materialError(err)
}
func version(versions []material.Version, id string) (material.Version, error) {
	for _, v := range versions {
		if v.ID == id {
			return v, nil
		}
	}
	return material.Version{}, missing("certificate_version", id)
}
func (s *Service) Version(ctx context.Context, id, vid string) (material.Version, error) {
	versions, err := s.Versions(ctx, id)
	if err != nil {
		return material.Version{}, err
	}
	return version(versions, vid)
}
func (s *Service) Fullchain(ctx context.Context, id, vid string) ([]byte, error) {
	b, err := s.files.Fullchain(ctx, id, vid)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, missing("certificate_version", vid)
	}
	return b, materialError(err)
}

const challengeJoin = ` FROM certificate_challenges c JOIN certificate_orders o ON o.id=c.order_id JOIN certificate_runs r ON r.id=o.run_id WHERE r.certificate_id=?`

func cleanupState(ctx context.Context, q queryer, id string) (string, error) {
	var state string
	err := q.QueryRowContext(ctx, `SELECT CASE WHEN sum(c.status='needs_review')>0 THEN 'needs_review' WHEN sum(c.status NOT IN ('completed','failed'))>0 THEN 'pending' WHEN count(*)>0 THEN 'completed' ELSE 'not_required' END`+challengeJoin, id).Scan(&state)
	return state, err
}

func syncTargetIDs(ctx context.Context, q interface {
	QueryContext(context.Context, string, ...any) (*sql.Rows, error)
}, certID string) ([]string, error) {
	rows, err := q.QueryContext(ctx, `SELECT id FROM certificate_sync_targets WHERE certificate_id=? ORDER BY id`, certID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		out = append(out, id)
	}
	return out, rows.Err()
}

func (s *Service) Detail(ctx context.Context, id string) (Certificate, error) {
	c, err := readRecord(ctx, s.db, id)
	if err != nil {
		return Certificate{}, err
	}
	v := Certificate{Definition: c.Definition, CurrentVersionID: c.Current, Validity: "unpublished", Paths: s.files.Paths(c.DirectoryName), RenewalState: "not_applicable"}
	cfg, err := s.Settings(ctx)
	if err != nil {
		return v, err
	}
	now := s.now()
	daily, err := dailyCron(cfg.CheckTime)
	if err != nil {
		return v, err
	}
	next := daily.Next(now)
	v.NextCheckAt = &next
	v.DirectoryState, _, err = s.files.Inspect(ctx, id, c.DirectoryName)
	if err != nil && v.DirectoryState == "" {
		v.DirectoryState = "needs_review"
	}
	if v.DirectoryState != "unpublished" && v.DirectoryState != "consistent" {
		v.NeedsAttention = true
		v.Reason = "path_conflict"
	}
	if c.Current != nil {
		actual, e := s.Version(ctx, id, *c.Current)
		if e != nil {
			v.Validity = "invalid"
			v.NeedsAttention = true
			v.Reason = "invalid_material"
		} else {
			v.CurrentVersion = &actual
			v.NotAfter = &actual.NotAfter
			window := renewAt(actual.NotBefore, actual.NotAfter, c.RenewBeforeDays)
			if c.Source == "acme" {
				v.RenewAt = &window
			}
			switch {
			case now.Before(actual.NotBefore):
				v.Validity = "not_yet_valid"
				v.NeedsAttention = true
			case !now.Before(actual.NotAfter):
				v.Validity = "expired"
				v.NeedsAttention = true
			case threshold(actual.NotAfter.Sub(now)) >= 0 || !now.Before(window):
				v.Validity = "expiring"
			default:
				v.Validity = "valid"
			}
		}
	}
	if c.Source == "acme" {
		v.RenewalState = "paused"
		if c.AutoRenew {
			v.RenewalState = "enabled"
			var valid bool
			if err = s.db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM certificate_accounts WHERE id=? AND status='active') AND NOT EXISTS(SELECT 1 FROM certificate_dns_bindings b JOIN cloudflare_credentials c ON c.id=b.credential_id WHERE b.certificate_id=? AND c.enabled=0)`, c.AccountID, id).Scan(&valid); err != nil {
				return v, err
			}
			if !valid {
				v.RenewalState = "needs_review"
				v.Reason = "credential_denied"
				v.NeedsAttention = true
			}
		}
	}
	v.CleanupState, err = cleanupState(ctx, s.db, id)
	if err != nil {
		return v, err
	}
	if v.CleanupState == "needs_review" {
		v.NeedsAttention = true
	}
	if v.CleanupState == "pending" {
		// An active retry may own challenges from the original order.
		var unattended bool
		err = s.db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1`+challengeJoin+`
 AND c.status NOT IN ('completed','failed')
 AND NOT EXISTS (SELECT 1 FROM certificate_runs active
 WHERE active.certificate_id=r.certificate_id AND active.status='running'
 AND json_extract(active.data_json,'$.OriginalID')=o.run_id))`, id).Scan(&unattended)
		if err != nil {
			return v, err
		}
		v.NeedsAttention = v.NeedsAttention || unattended
	}
	var last string
	err = s.db.QueryRowContext(ctx, `SELECT id FROM certificate_runs WHERE certificate_id=? ORDER BY created_at DESC,id DESC LIMIT 1`, id).Scan(&last)
	if err == nil {
		run, e := s.RunDetail(ctx, last)
		if e != nil {
			return v, e
		}
		v.LastRun = &run
		v.LastRunID = &last
		if run.Status == "failed" || run.Status == "needs_review" || run.NotificationState == "failed" {
			v.NeedsAttention = true
			v.Reason = run.Reason
			if c.AutoRenew && run.NextRetryAt == nil {
				v.RenewalState = "needs_review"
			}
		}
	} else if !errors.Is(err, sql.ErrNoRows) {
		return v, err
	}
	// A later daily check (including a skipped one) cannot prove the
	// outcome of an earlier order, directory exchange or delivery.
	var outstanding string
	err = s.db.QueryRowContext(ctx, `SELECT coalesce((
 SELECT CASE WHEN json_extract(r.data_json,'$.notification_state')='failed' THEN 'notification_failed'
 ELSE json_extract(r.data_json,'$.reason') END
 FROM certificate_runs r WHERE certificate_id=? AND (
 json_extract(r.data_json,'$.notification_state')='failed'
 OR json_extract(r.data_json,'$.next_retry_at') IS NOT NULL
 OR (r.status='needs_review' AND NOT EXISTS(
 SELECT 1 FROM certificate_runs c WHERE c.parent_run_id=r.id AND c.stage<>'notification')))
 ORDER BY r.rowid DESC LIMIT 1),'')`, id).Scan(&outstanding)
	if err != nil {
		return v, err
	}
	if outstanding != "" {
		v.NeedsAttention = true
		if v.Reason == "" {
			v.Reason = outstanding
		}
		if c.AutoRenew && outstanding != "notification_failed" && outstanding != "cleanup_failed" {
			v.RenewalState = "needs_review"
		}
	}
	return v, nil
}

func ids(ctx context.Context, db *sql.DB, query string, args ...any) ([]string, error) {
	rows, e := db.QueryContext(ctx, query, args...)
	if e != nil {
		return nil, e
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var id string
		if e = rows.Scan(&id); e != nil {
			return nil, e
		}
		out = append(out, id)
	}
	return out, rows.Err()
}

func (s *Service) List(ctx context.Context, f Filter) ([]Certificate, Summary, error) {
	result := []Certificate{}
	var summary Summary
	if f.Source != "" && f.Source != "import" && f.Source != "acme" {
		return nil, summary, invalid("source")
	}
	if f.Validity != "" && !slices.Contains([]string{"unpublished", "valid", "invalid", "not_yet_valid", "expiring", "expired"}, f.Validity) {
		return nil, summary, invalid("validity")
	}
	all, err := ids(ctx, s.db, "SELECT id FROM certificates ORDER BY created_at DESC,id DESC")
	if err != nil {
		return nil, summary, err
	}
	for _, id := range all {
		v, err := s.Detail(ctx, id)
		if err != nil {
			return nil, summary, err
		}
		text := append(v.domains(), v.Name)
		if v.CurrentVersion != nil {
			text = append(text, v.CurrentVersion.Domains...)
		}
		if f.Q != "" && !strings.Contains(strings.ToLower(strings.Join(text, " ")), strings.ToLower(f.Q)) || f.Validity != "" && f.Validity != v.Validity || f.Source != "" && f.Source != v.Source || f.Attention != nil && *f.Attention != v.NeedsAttention {
			continue
		}
		if summary.Total >= f.Offset && len(result) < f.Limit {
			result = append(result, v)
		}
		summary.Total++
		if v.Validity == "expired" {
			summary.Expired++
		}
		if v.Validity == "expiring" {
			summary.Expiring++
		}
		if v.NeedsAttention {
			summary.NeedsAttention++
		}
	}
	return result, summary, nil
}
