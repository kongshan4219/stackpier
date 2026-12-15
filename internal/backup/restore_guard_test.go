package backup

import (
	"testing"
	"time"
)

func TestRollbackFreezesPlan(t *testing.T) {
	c, r, p, clock := planFixture(t)
	ctx := t.Context()
	result, err := c.manual(ctx, frozenPlan{Plan: p}, "")
	if err != nil {
		t.Fatal(err)
	}
	if err = PauseRestoredPlans(ctx, c.db); err != nil {
		t.Fatal(err)
	}
	*clock = clock.Add(72 * time.Hour)
	if err = c.due(ctx); err != nil {
		t.Fatal(err)
	}
	id := result.(map[string]string)["batch_id"]
	if _, err = c.advance(ctx, id); err != nil {
		t.Fatal(err)
	}
	state, err := c.Plan(ctx, p.ID)
	if err != nil || state.Enabled || state.Revision <= p.Revision || len(r.queued) != 0 || state.Groups[0].Members[0].Approved != "" {
		t.Fatal(err, state, r.queued)
	}
}
