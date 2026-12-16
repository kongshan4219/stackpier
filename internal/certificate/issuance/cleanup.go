package issuance

import (
	"context"
	"errors"
	"slices"
	"time"

	"github.com/kongshan4219/stackpier/internal/cloudflare"
)

// Cleanup is safe to call independently. It never opens a CA order. Submitted
// authorizations remain protected while the original order is still active.
func (e *Engine) Cleanup(ctx context.Context, runID string) (string, error) {
	state, _, err := e.CleanupWithRetry(ctx, runID)
	return state, err
}

// CleanupWithRetry reports the earliest retry allowed by the provider.
func (e *Engine) CleanupWithRetry(ctx context.Context, runID string) (string, time.Time, error) {
	var retryAt time.Time
	o, err := e.loadOrder(ctx, runID)
	if err != nil {
		return "needs_review", retryAt, errUnknown
	}
	all, err := e.challenges(ctx, o.id)
	if err != nil {
		return "needs_review", retryAt, errUnknown
	}
	if len(all) == 0 {
		var exists bool
		if err := e.db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM certificate_challenges WHERE order_id=?)`, o.id).Scan(&exists); err != nil {
			return "needs_review", retryAt, errUnknown
		}
		if !exists {
			return "not_required", retryAt, nil
		}
	}
	state := "completed"
	var problem error
	for _, ch := range all {
		if ch.Accepted && o.status != "completed" && o.status != "failed" {
			if state == "completed" {
				state = "pending"
			}
			continue
		}
		err := e.locked(ctx, ch, func() error { return e.cleanOne(ctx, &ch) })
		if err != nil {
			if errors.Is(err, errUnknown) {
				_ = e.saveChallenge(ctx, &ch, "needs_review")
				state = "needs_review"
			} else if state == "completed" {
				state = "pending"
			}
			problem = errors.New("cleanup_failed")
			var cf *cloudflare.Error
			if errors.As(err, &cf) && (cf.Status == 429 || !cf.RetryAfter.IsZero()) {
				retryAt = cf.RetryAfter
				break
			}
		}
	}
	return state, retryAt, problem
}

func (e *Engine) cleanOne(ctx context.Context, ch *challenge) error {
	done := func() error { return e.saveChallenge(ctx, ch, "completed") }
	if ch.Borrowed {
		return done()
	}
	client, _, err := e.Credentials.Client(ctx, ch.credential)
	if err != nil {
		return err
	}
	zones, err := client.Zones(ctx)
	if err != nil {
		return err
	}
	if !slices.ContainsFunc(zones, func(z cloudflare.Zone) bool { return z.ID == ch.zone && z.Name == ch.ZoneName && z.Status == "active" }) {
		return errUnknown
	}
	if ch.recordID == "" {
		if err = e.recoverID(ctx, client, ch); err != nil {
			return err
		}
	}
	var shared bool
	err = e.db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM certificate_challenges ch JOIN certificate_orders o ON o.id=ch.order_id
 WHERE ch.zone_id=? AND ch.txt_name=? AND ch.record_id=? AND ch.order_id<>? AND ch.status NOT IN ('completed','failed') AND o.status NOT IN ('completed','failed'))`,
		ch.zone, ch.name, ch.recordID, ch.orderID).Scan(&shared)
	if err != nil {
		return err
	}
	if shared {
		return errors.New("shared record")
	}
	r, err := client.Get(ctx, ch.zone, ch.recordID)
	if err != nil {
		var problem *cloudflare.Error
		if !errors.As(err, &problem) || problem.Status != 404 {
			return err
		}
		return e.confirmMissing(ctx, client, ch)
	}
	if r.ID != ch.recordID || !ch.owns(r) {
		return errUnknown
	}
	if err = e.saveChallenge(ctx, ch, "deleting"); err != nil {
		return err
	}
	if err = client.Delete(ctx, ch.zone, ch.recordID); err != nil {
		if delayed(err) {
			return err
		}
		// A query by the old name alone would miss an external rename.
		current, getErr := client.Get(ctx, ch.zone, ch.recordID)
		if getErr == nil {
			if current.ID != ch.recordID || !ch.owns(current) {
				return errUnknown
			}
			return err
		}
		var problem *cloudflare.Error
		if delayed(getErr) {
			return getErr
		}
		if !errors.As(getErr, &problem) || problem.Status != 404 {
			return errUnknown
		}
		return e.confirmMissing(ctx, client, ch)
	}
	return done()
}

func (e *Engine) confirmMissing(ctx context.Context, client *cloudflare.Client, ch *challenge) error {
	records, err := client.Records(ctx, ch.zone, ch.name)
	if err != nil {
		if delayed(err) {
			return err
		}
		return errUnknown
	}
	for _, r := range records {
		if r.ID == ch.recordID {
			if !ch.owns(r) {
				return errUnknown
			}
			return errors.New("record still present")
		}
		if ch.owns(r) {
			return errUnknown
		}
	}
	return e.saveChallenge(ctx, ch, "completed")
}

func delayed(err error) bool {
	var cf *cloudflare.Error
	return errors.As(err, &cf) && (cf.Status == 429 || !cf.RetryAfter.IsZero())
}
