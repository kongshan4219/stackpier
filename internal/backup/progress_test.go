package backup

import (
	"context"
	"testing"
	"time"
)

func TestProgressThrottlesAndResets(t *testing.T) {
	now := time.Unix(100, 0)
	var got []ProgressObservation
	r := newProgressReporter(func(p ProgressObservation) { got = append(got, p) })
	r.now = func() time.Time { return now }
	total := int64(100)
	r.observe(ProgressObservation{Phase: "fetching", BytesDone: ptr64(0), BytesTotal: &total}, false)
	r.observe(ProgressObservation{Phase: "fetching", BytesDone: ptr64(10), BytesTotal: &total}, false)
	if len(got) != 1 {
		t.Fatalf("not throttled: %+v", got)
	}
	now = now.Add(time.Second)
	r.observe(ProgressObservation{Phase: "fetching", BytesDone: ptr64(60), BytesTotal: &total}, false)
	if len(got) != 2 || got[1].Rate == nil || *got[1].Rate != 60 {
		t.Fatalf("wrong sample: %+v", got)
	}
	r.observe(ProgressObservation{Phase: "extracting", BytesDone: ptr64(0), BytesTotal: &total}, false)
	if len(got) != 3 || got[2].Rate != nil || *got[2].BytesDone != 0 {
		t.Fatalf("phase didn't reset: %+v", got)
	}
	r.observe(ProgressObservation{Phase: "extracting", BytesDone: ptr64(100), BytesTotal: &total}, true)
	if *got[len(got)-1].BytesDone != 100 {
		t.Fatal("final sample lost")
	}
	ReportProgress(context.Background(), ProgressObservation{Phase: "fetching"})
}

func TestAttemptProgressRejectsOldTaskAndTerminalUpdate(t *testing.T) {
	c, _, _, _ := planFixture(t)
	ctx := t.Context()
	if _, err := c.db.ExecContext(ctx, `INSERT INTO backup_attempts(id,item_id,seq,task_id,stage,bytes_total,created_at,updated_at,run_json) VALUES('a','i',1,'old','fetching',100,'t','t','{}')`); err != nil {
		t.Fatal(err)
	}
	old := ObserveAttempt(ctx, c.db, "a", "old")
	ReportProgress(old, ProgressObservation{Phase: "fetching", BytesDone: ptr64(80), BytesTotal: ptr64(100)})
	if _, err := c.db.ExecContext(ctx, "UPDATE backup_attempts SET task_id='new',bytes_done=0 WHERE id='a'"); err != nil {
		t.Fatal(err)
	}
	fresh := ObserveAttempt(ctx, c.db, "a", "new")
	ReportProgress(fresh, ProgressObservation{Phase: "fetching", BytesDone: ptr64(10), BytesTotal: ptr64(100)})
	reportProgress(old, ProgressObservation{Phase: "fetching", BytesDone: ptr64(100), BytesTotal: ptr64(100)}, true)
	var done int64
	if err := c.db.QueryRowContext(ctx, "SELECT bytes_done FROM backup_attempts WHERE id='a'").Scan(&done); err != nil || done != 10 {
		t.Fatalf("%d %v", done, err)
	}
	if _, err := c.db.ExecContext(ctx, "UPDATE backup_attempts SET stage='acknowledged' WHERE id='a'"); err != nil {
		t.Fatal(err)
	}
	reportProgress(fresh, ProgressObservation{Phase: "fetching", BytesDone: ptr64(90)}, true)
	if err := c.db.QueryRowContext(ctx, "SELECT bytes_done FROM backup_attempts WHERE id='a'").Scan(&done); err != nil || done != 10 {
		t.Fatalf("late terminal write %d %v", done, err)
	}
}

func TestBatchProgressIndependentScopes(t *testing.T) {
	c, _, _, _ := planFixture(t)
	ctx := t.Context()
	if _, err := c.db.ExecContext(ctx, `INSERT INTO backup_batches(id,plan_revision,trigger,status,snapshot_json,created_at) VALUES('b',1,'manual','running','{}','t')`); err != nil {
		t.Fatal(err)
	}
	obs := observeBatch(ctx, c.db, "b")
	ReportProgress(scopeProgress(obs, "r1", ""), ProgressObservation{Phase: "archiving", MemberID: "member", BytesDone: ptr64(10)})
	ReportProgress(scopeProgress(obs, "r2", "disk1"), ProgressObservation{Phase: "copying", BytesDone: ptr64(20)})
	ReportProgress(scopeProgress(obs, "r2", "disk2"), ProgressObservation{Phase: "copying", BytesDone: ptr64(30)})
	ReportProgress(scopeProgress(obs, "r2", "disk1"), ProgressObservation{Phase: "copy_done", Status: "failed", Reason: "insufficient_space"})
	got, err := c.Batch(ctx, "b")
	if err != nil || len(got.PostprocessProgress) != 3 || got.Status != "running" || len(got.Archives) != 0 {
		t.Fatalf("%+v %v", got, err)
	}
	if p := got.PostprocessProgress[1]; p.Status != "failed" || p.Phase != "copying" || p.BytesDone == nil || *p.BytesDone != 20 {
		t.Fatalf("failure lost last observation: %+v", p)
	}
	if p := got.PostprocessProgress[2]; p.DestinationID != "disk2" || *p.BytesDone != 30 {
		t.Fatalf("crossed copy identities: %+v", p)
	}
}
