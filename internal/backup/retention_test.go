package backup

import (
	"context"
	"testing"
	"time"

	"github.com/google/uuid"
)

// Synthetic tests use records without live plans. Production always supplies
// the current plan revision and, for automatic cleanup, the running batch.
func (l *Library) Cleanup(ctx context.Context, plan, zone string, byWorkload map[string]Retention, rules []Rule) error {
	scope, err := l.retentionScope(ctx, plan, zone, byWorkload, rules)
	if err != nil {
		return err
	}
	return l.executeCleanup(ctx, scope, byWorkload, rules)
}

func TestRetentionCalendarAndDefaultSeven(t *testing.T) {
	zone := time.FixedZone("east", 8*3600)
	now := time.Date(2024, 3, 18, 0, 12, 0, 0, zone)
	var rows []*Record
	for i := 0; i < 190; i++ {
		captured := now.AddDate(0, 0, -i)
		id := captured.Format("2006-01-02")
		rows = append(rows, &Record{ID: id, DataAt: &captured})
	}
	if n := len(retainedRecords(rows, Retention{}, now)); n != 7 {
		t.Fatalf("default count=%d", n)
	}
	keep := retainedRecords(rows, Retention{Mode: "calendar"}, now)
	for _, id := range []string{"2024-03-18", "2024-03-12", "2024-03-08", "2024-03-01", "2024-02-29", "2024-02-22", "2024-02-15", "2023-10-15"} {
		if keep[id] == "" {
			t.Errorf("lost %s", id)
		}
	}
	for _, id := range []string{"2024-03-11", "2024-02-08", "2024-02-01", "2023-09-15"} {
		if keep[id] != "" {
			t.Errorf("retained expired %s", id)
		}
	}
}

func TestRetentionRejectsChangedBatchOrPlanAtDeletion(t *testing.T) {
	db, cfg := libraryFixture(t)
	ctx := t.Context()
	l, err := OpenLibrary(ctx, db, cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	plan, work, batch := uuid.NewString(), uuid.NewString(), uuid.NewString()
	if _, err = db.Exec(`INSERT INTO backup_plans(id,revision,name,enabled,plan_json,cursor,created_at) VALUES(?,1,'plan',1,'{}','','now')`, plan); err != nil {
		t.Fatal(err)
	}
	if _, err = db.Exec(`INSERT INTO backup_batches(id,plan_id,plan_revision,trigger,status,snapshot_json,created_at,cancelled) VALUES(?,?,1,'scheduled','running','{}','now',1)`, batch, plan); err != nil {
		t.Fatal(err)
	}
	old := sampleSource(plan, uuid.NewString(), work)
	stamp := time.Now().Add(-time.Hour)
	old.DataAt = &stamp
	saved, err := sampleSave(ctx, l, old, "old")
	if err != nil {
		t.Fatal(err)
	}
	if _, err = sampleSave(ctx, l, sampleSource(plan, batch, work), "latest"); err != nil {
		t.Fatal(err)
	}
	policy := map[string]Retention{work: {Mode: "count", Count: 1}}
	run := func() error {
		return l.CleanupBatch(ctx, Batch{ID: batch, PlanID: plan, Revision: 1}, "UTC", policy, nil)
	}
	if err = run(); err == nil {
		t.Fatal("cleanup continued after batch cancellation")
	}
	readSample(t, l, saved.ID, "old")
	if _, err = db.Exec("UPDATE backup_batches SET cancelled=0;UPDATE backup_plans SET revision=2"); err != nil {
		t.Fatal(err)
	}
	if err = run(); err == nil {
		t.Fatal("cleanup continued after plan revision changed")
	}
	readSample(t, l, saved.ID, "old")
	if _, err = db.Exec("UPDATE backup_plans SET revision=1"); err != nil {
		t.Fatal(err)
	}
	if err = run(); err != nil {
		t.Fatal(err)
	}
	if old, e := l.Record(ctx, saved.ID); e != nil || old.Status != "deleted" {
		t.Fatalf("unchanged batch did not rotate old backup %+v %v", old, e)
	}
}

func TestRetentionProtectsReadRefsAndLatest(t *testing.T) {
	db, cfg := libraryFixture(t)
	ctx := t.Context()
	l, err := OpenLibrary(ctx, db, cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	plan, work := uuid.NewString(), uuid.NewString()
	policies := map[string]Retention{work: {Mode: "count", Count: 1}}
	var records []*Record
	for i := 0; i < 3; i++ {
		source := sampleSource(plan, uuid.NewString(), work)
		stamp := time.Now().AddDate(0, 0, i-3)
		source.DataAt = &stamp
		r, err := sampleSave(ctx, l, source, "content")
		if err != nil {
			t.Fatal(err)
		}
		records = append(records, r)
	}
	rd, err := l.Open(ctx, records[0].ID)
	if err != nil {
		t.Fatal(err)
	}
	defer rd.Close()
	if _, err = l.Protect(ctx, records[1].ID, 1, true, false); err != nil {
		t.Fatal(err)
	}
	if err = l.Cleanup(ctx, plan, "UTC", policies, nil); err != nil {
		t.Fatal(err)
	}
	for _, r := range records {
		readSample(t, l, r.ID, "content")
	}
	if err = rd.Close(); err != nil {
		t.Fatal(err)
	}
	if err = l.Cleanup(ctx, plan, "UTC", policies, nil); err != nil {
		t.Fatal(err)
	}
	if r, e := l.Record(ctx, records[0].ID); e != nil || r.Status != "deleted" {
		t.Fatalf("not rotated %+v %v", r, e)
	}
	for _, r := range records[1:] {
		readSample(t, l, r.ID, "content")
	}
}
