package backup

import (
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/kongshan4219/stackpier/internal/apperr"
)

func TestCompetingTriggersAndClockRollback(t *testing.T) {
	c, _, p, now := planFixture(t)
	ctx := t.Context()
	*now = now.Add(time.Hour)
	var wg sync.WaitGroup
	for range 8 {
		wg.Go(func() {
			if err := c.due(ctx); err != nil {
				t.Error(err)
			}
		})
	}
	wg.Wait()
	*now = now.Add(-time.Hour)
	if err := c.due(ctx); err != nil {
		t.Fatal(err)
	}
	*now = now.Add(time.Hour)
	if err := c.due(ctx); err != nil {
		t.Fatal(err)
	}
	var batches, accepted int
	if err := c.db.QueryRow(`SELECT (SELECT count(*) FROM backup_batches WHERE plan_id=?),(SELECT count(*) FROM backup_triggers WHERE plan_id=? AND status='accepted')`, p.ID, p.ID).Scan(&batches, &accepted); err != nil || batches != 1 || accepted != 1 {
		t.Fatal(batches, accepted, err)
	}
}

func TestUnknownExportBlocksRedispatchAfterRestart(t *testing.T) {
	c, runner, _, now := planFixture(t)
	ctx := t.Context()
	*now = now.Add(time.Hour)
	if err := c.due(ctx); err != nil {
		t.Fatal(err)
	}
	var id string
	if err := c.db.QueryRow("SELECT id FROM backup_batches").Scan(&id); err != nil {
		t.Fatal(err)
	}
	if _, err := c.advance(ctx, id); err != nil {
		t.Fatal(err)
	}
	if len(runner.queued) != 1 {
		t.Fatal("expected one execution")
	}
	original := runner.queued[0]
	if _, err := c.db.Exec("UPDATE backup_attempts SET stage='dispatched' WHERE id=?", original.AttemptID); err != nil {
		t.Fatal(err)
	}
	// Reconstruct just the coordinator. All decisions must come from SQLite.
	restarted := NewController(c.db, c.lib, c.cfg, runner)
	restarted.now = c.now
	for range 3 {
		if ready, err := restarted.advance(ctx, id); err != nil || ready {
			t.Fatal(ready, err)
		}
	}
	b, err := restarted.Batch(ctx, id)
	if err != nil || b.Status != "needs_review" || len(runner.queued) != 1 || len(b.Items[0].Attempts) != 1 || b.Items[0].Attempts[0].ID != original.AttemptID {
		t.Fatalf("%+v %+v %v", b, runner.queued, err)
	}
	if err = restarted.Cancel(ctx, id); err != nil {
		t.Fatal(err)
	}
	if ready, e := restarted.advance(ctx, id); e != nil || ready {
		t.Fatal("cancel must not release pending external evidence", ready, e)
	}
}

func TestPlanRevisionContract(t *testing.T) {
	c, _, p, _ := planFixture(t)
	current := p.Revision
	p.Revision--
	_, err := c.SavePlan(t.Context(), p.ID, p)
	var app *apperr.AppError
	if !errors.As(err, &app) || app.Status != 409 {
		t.Fatal(err)
	}
	details, _ := app.Details.(map[string]any)
	if details["reason"] != "revision_changed" || details["revision"] != current {
		t.Fatalf("expected revision_changed and current revision, got %+v", app.Details)
	}
}

func TestCommittedAbandonmentReachesIndependentJournal(t *testing.T) {
	c, _, _, _ := planFixture(t)
	op, wid, sid := uuid.NewString(), uuid.NewString(), uuid.NewString()
	if _, err := c.db.Exec("INSERT INTO backup_abandonments VALUES(?,?,?)", op, wid, sid); err != nil {
		t.Fatal(err)
	}
	seq := c.lib.sequence
	for range 2 {
		if err := c.tick(t.Context()); err != nil {
			t.Fatal(err)
		}
	}
	var pending int
	if err := c.db.QueryRow("SELECT count(*) FROM backup_abandonments").Scan(&pending); err != nil || pending != 0 || c.lib.sequence != seq+1 {
		t.Fatal("abandonment not journaled exactly once", pending, c.lib.sequence, seq, err)
	}
}

func TestParallelMembersSerializeByServer(t *testing.T) {
	c, r, p, now := planFixture(t)
	ctx := t.Context()
	all := p.members()
	all[1].Requires = []string{}
	p.Groups = []Group{{Mode: "parallel", Members: []Member{*all[0], *all[2], *all[1]}}}
	if _, err := c.SavePlan(ctx, p.ID, p); err != nil {
		t.Fatal(err)
	}
	*now = now.Add(time.Hour)
	if err := c.tick(ctx); err != nil {
		t.Fatal(err)
	}
	if len(r.queued) != 2 || r.queued[0].Source.WorkloadID != "w1" || r.queued[1].Source.WorkloadID != "w2" {
		t.Fatal("expected one per server", r.queued)
	}
	if _, err := c.db.Exec("UPDATE backup_attempts SET stage='dispatched'"); err != nil {
		t.Fatal(err)
	}
	if err := c.tick(ctx); err != nil || len(r.queued) != 2 {
		t.Fatal("pending review did not fence the same server", err, r.queued)
	}
	if _, err := c.db.Exec("UPDATE backup_attempts SET stage='failed',reason='resolved_failure' WHERE id=?", r.queued[0].AttemptID); err != nil {
		t.Fatal(err)
	}
	if err := c.tick(ctx); err != nil || len(r.queued) != 3 || r.queued[2].Source.WorkloadID != "w3" {
		t.Fatal("server not released", err, r.queued)
	}
}

func TestRetryPinsPriorDependencyUntilTerminal(t *testing.T) {
	ctx := t.Context()
	c, runner, p, _ := planFixture(t)
	first := uuid.NewString()
	runner.sources[first] = Source{WorkloadID: first, ServerID: uuid.NewString(), ApprovalDigest: "first", MaxBytes: 100}
	p.Groups[0].Members[0].WorkloadID = first
	p, err := c.SavePlan(ctx, p.ID, p)
	if err != nil {
		t.Fatal(err)
	}
	p = approvePlan(t, c, p)
	value, err := c.manual(ctx, frozenPlan{Plan: p}, "")
	if err != nil {
		t.Fatal(err)
	}
	id := value.(map[string]string)["batch_id"]
	b, err := c.Batch(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	source := sampleSource(p.ID, id, first)
	source.ServerID = runner.sources[first].ServerID
	saved, err := sampleSave(ctx, c.lib, source, "evidence")
	if err != nil {
		t.Fatal(err)
	}
	if _, err = c.db.Exec("UPDATE backup_items SET status='failed' WHERE batch_id=?", id); err != nil {
		t.Fatal(err)
	}
	if _, err = c.db.Exec("UPDATE backup_items SET status='succeeded',backup_id=? WHERE id=?", saved.ID, b.Items[0].ID); err != nil {
		t.Fatal(err)
	}
	if _, err = c.db.Exec("UPDATE backup_batches SET status='partial' WHERE id=?", id); err != nil {
		t.Fatal(err)
	}
	in := Action{Scope: "items", ItemIDs: []string{b.Items[1].ID}}
	preview, err := c.RetryBatch(ctx, id, true, in)
	if err != nil {
		t.Fatal(err)
	}
	in.Token, _ = preview.(map[string]any)["confirm_token"].(string)
	result, err := c.RetryBatch(ctx, id, false, in)
	if err != nil {
		t.Fatal(preview, err)
	}
	retryID := result.(map[string]string)["batch_id"]
	if _, err = c.lib.deleteScope(ctx, saved.ID); libraryReason(err) != "backup_in_use" {
		t.Fatalf("historical dependency not held during retry %s: %v", retryID, err)
	}
	if err = c.Cancel(ctx, retryID); err != nil {
		t.Fatal(err)
	}
	if ready, e := c.advance(ctx, retryID); e != nil || !ready {
		t.Fatal("cancel did not settle", ready, e)
	}
	if err = c.finish(ctx, retryID); err != nil {
		t.Fatal(err)
	}
	if _, err = c.lib.deleteScope(ctx, saved.ID); err != nil {
		t.Fatal("evidence leaked after terminal retry", err)
	}
}
