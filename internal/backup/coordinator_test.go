package backup

import (
	"runtime"
	"testing"
	"time"
)

func planFixture(t *testing.T) (*Controller, *testRunner, Plan, *time.Time) {
	return planFixtureWithStorage(t, false)
}

func planFixtureWithStorage(t *testing.T, dual bool) (*Controller, *testRunner, Plan, *time.Time) {
	t.Helper()
	db, cfg := libraryFixture(t)
	if dual {
		cfg.BackupIndependentDir = cfg.BackupDestinations[0].Path
		cfg.BackupDestinations = nil
		cfg.BackupIndependentMinFreeBytes = 1
	}
	lib, err := OpenLibrary(t.Context(), db, cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { lib.Close() })
	r := &testRunner{sources: map[string]Source{"w1": {WorkloadID: "w1", ServerID: "s", ApprovalDigest: "a", MaxBytes: 100}, "w2": {WorkloadID: "w2", ServerID: "s2", ApprovalDigest: "b", MaxBytes: 100}, "w3": {WorkloadID: "w3", ServerID: "s", ApprovalDigest: "c", MaxBytes: 100}}}
	c := NewController(db, lib, cfg, r)
	now := time.Date(2026, 1, 1, 17, 0, 0, 0, time.UTC)
	c.now = func() time.Time { return now }
	p := samplePlan()
	p.Rules = []Rule{}
	p.Groups[1].Members = append(p.Groups[1].Members, Member{ID: "other", WorkloadID: "w3"})
	p, err = c.SavePlan(t.Context(), "", p)
	if err != nil {
		t.Fatal(err)
	}
	if p.Enabled {
		t.Fatal("enabled without authorization")
	}
	p = approvePlan(t, c, p)
	return c, r, p, &now
}

func approvePlan(t *testing.T, c *Controller, p Plan) Plan {
	t.Helper()
	ctx := t.Context()
	view, err := c.PlanAction(ctx, p.ID, "preview", Action{Action: "enable"})
	if err != nil {
		t.Fatal(err)
	}
	token := view.(map[string]any)["confirm_token"].(string)
	value, err := c.PlanAction(ctx, p.ID, "enable", Action{Revision: p.Revision, Token: token})
	if err != nil {
		t.Fatal(err)
	}
	return value.(Plan)
}

func TestCatchUpOnlyLatestAndDisable(t *testing.T) {
	c, _, p, clock := planFixture(t)
	ctx := t.Context()
	*clock = clock.Add(74 * time.Hour)
	for range 2 {
		if err := c.due(ctx); err != nil {
			t.Fatal(err)
		}
	}
	var when, trigger string
	if err := c.db.QueryRow("SELECT scheduled_at,trigger FROM backup_batches").Scan(&when, &trigger); err != nil || when != "2026-01-04T18:00:00Z" || trigger != "catch_up" {
		t.Fatal(err, when, trigger)
	}
	got, err := c.Plan(ctx, p.ID)
	if err != nil || len(got.LastTriggers) != 2 || got.LastTriggers[0].BatchID != got.LastBatch || got.LastTriggers[0].Kind != "catch_up" || got.LastTriggers[1].Status != "missed" {
		t.Fatalf("missing trigger evidence: %+v, %v", got.LastTriggers, err)
	}
	after, err := c.Batch(ctx, got.LastBatch)
	if err != nil || after.MissedFrom != "2026-01-01T18:00:00Z" || after.Scheduled != when {
		t.Fatalf("wrong catch-up range: %+v, %v", after, err)
	}
	*clock = clock.Add(23 * time.Hour)
	if err := c.due(ctx); err != nil {
		t.Fatal(err)
	}
	var n int
	if err := c.db.QueryRow("SELECT count(*) FROM backup_triggers WHERE status='skipped_overlap'").Scan(&n); err != nil || n != 1 {
		t.Fatal(err, n)
	}
	got, err = c.Plan(ctx, p.ID)
	if err != nil || got.LastTriggers[0].Status != "skipped_overlap" {
		t.Fatalf("overlap missing: %+v %v", got.LastTriggers, err)
	}
	value, err := c.PlanAction(ctx, p.ID, "disable", Action{Revision: p.Revision})
	if err != nil {
		t.Fatal(err)
	}
	*clock = clock.Add(6 * 24 * time.Hour)
	approvePlan(t, c, value.(Plan))
	if err = c.due(ctx); err != nil {
		t.Fatal(err)
	}
	if err = c.db.QueryRow("SELECT count(*) FROM backup_batches").Scan(&n); err != nil || n != 1 {
		t.Fatal(n, err)
	}
}

func TestDependenciesAndStop(t *testing.T) {
	for _, stop := range []bool{false, true} {
		c, r, p, now := planFixture(t)
		ctx := t.Context()
		if stop {
			p.Groups[0].Members[0].OnFailure = "stop"
			var err error
			p, err = c.SavePlan(ctx, p.ID, p)
			if err != nil {
				t.Fatal(err)
			}
		}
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
		if len(r.queued) != 1 || r.queued[0].Source.WorkloadID != "w1" {
			t.Fatal(r.queued)
		}
		if _, err := c.db.Exec("UPDATE backup_attempts SET stage='failed',reason='empty_backup'"); err != nil {
			t.Fatal(err)
		}
		for range 3 {
			if _, err := c.advance(ctx, id); err != nil {
				t.Fatal(err)
			}
		}
		b, err := c.Batch(ctx, id)
		if err != nil {
			t.Fatal(err)
		}
		if b.Items[0].Reason != "empty_backup" || b.Items[0].Attempts[0].Reason != "empty_backup" {
			t.Fatal(b.Items[0])
		}
		if b.Items[1].Status != "skipped" || stop && len(r.queued) != 1 || !stop && (len(r.queued) != 2 || r.queued[1].Source.WorkloadID != "w3") {
			t.Fatal(b, r.queued)
		}
	}
}

func TestLaterChangedMemberScopeDoesNotStopEarlierGroup(t *testing.T) {
	c, r, p, now := planFixture(t)
	ctx := t.Context()
	p.Groups[1].Members[1].OnFailure = "stop"
	if _, err := c.SavePlan(ctx, p.ID, p); err != nil {
		t.Fatal(err)
	}
	changed := r.sources["w3"]
	changed.ServerID = "replacement"
	r.sources["w3"] = changed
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
	if len(r.queued) != 1 || r.queued[0].Source.WorkloadID != "w1" {
		t.Fatalf("earlier member was not dispatched: %v", r.queued)
	}
	if _, err := c.db.Exec("UPDATE backup_attempts SET stage='failed',reason='empty_backup'"); err != nil {
		t.Fatal(err)
	}
	if _, err := c.advance(ctx, id); err != nil {
		t.Fatal(err)
	}
	b, err := c.Batch(ctx, id)
	if err != nil || b.Items[2].Reason != "plan_scope_changed" || len(r.queued) != 1 {
		t.Fatal(err, b, r.queued)
	}
}

// A scheduled tick (not a Run Now preview) uses the version published after
// the original plan enablement, without rewriting its revision or approval.
func TestScheduledPlanPicksUpdatedVersionWithoutApproval(t *testing.T) {
	c, r, p, now := planFixture(t)
	ctx := t.Context()
	before := p.Groups[0].Members[0].Approved
	updated := r.sources["w1"]
	updated.Version = 2
	updated.Revision = 2
	updated.ApprovalDigest = "v2-execution-binding"
	r.sources["w1"] = updated
	*now = now.Add(time.Hour)
	if err := c.due(ctx); err != nil {
		t.Fatal(err)
	}
	var id, trigger string
	if err := c.db.QueryRow("SELECT id,trigger FROM backup_batches").Scan(&id, &trigger); err != nil || trigger != "scheduled" {
		t.Fatal(err, trigger)
	}
	if _, err := c.advance(ctx, id); err != nil {
		t.Fatal(err)
	}
	if len(r.queued) != 1 || r.queued[0].Source.Version != 2 || r.queued[0].Source.ApprovalDigest != updated.ApprovalDigest {
		t.Fatalf("new version not dispatched: %+v", r.queued)
	}
	after, err := loadPlan(ctx, c.db, p.ID)
	if err != nil || !after.Enabled || after.Revision != p.Revision || after.Groups[0].Members[0].Approved != before {
		t.Fatal(after, err)
	}
}

func TestBatchStorageModeAtQueueAndStart(t *testing.T) {
	for _, dual := range []bool{false, true} {
		want := "single"
		if dual {
			want = "dual"
		}
		for _, scheduled := range []bool{false, true} {
			name := want + "/manual"
			if scheduled {
				name = want + "/schedule"
			}
			t.Run(name, func(t *testing.T) {
				c, _, p, now := planFixtureWithStorage(t, dual)
				ctx := t.Context()
				if scheduled {
					*now = now.Add(time.Hour)
					if err := c.due(ctx); err != nil {
						t.Fatal(err)
					}
				} else {
					if _, err := c.manual(ctx, frozenPlan{Plan: p}, ""); err != nil {
						t.Fatal(err)
					}
				}
				var id, mode string
				if err := c.db.QueryRow("SELECT id,storage_mode FROM backup_batches").Scan(&id, &mode); err != nil || mode != want {
					t.Fatal(id, mode, err)
				}
				// Simulate a queue persisted by an older build.
				if _, err := c.db.Exec("UPDATE backup_batches SET storage_mode='single' WHERE id=?", id); err != nil {
					t.Fatal(err)
				}
				b, err := c.Batch(ctx, id)
				if err != nil || b.Status != "queued" || b.StorageMode != want {
					t.Fatal(b.Status, b.StorageMode, err)
				}
				if _, err = c.advance(ctx, id); err != nil {
					t.Fatal(err)
				}
				b, err = c.Batch(ctx, id)
				if err != nil || b.Status != "running" || b.StorageMode != want {
					t.Fatal(b.Status, b.StorageMode, err)
				}
			})
		}
	}
}

func TestInspectLinuxFilesystemType(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("Linux mountinfo")
	}
	info := InspectBackupPaths(t.TempDir(), "").Primary
	if info.Error != "" || info.Filesystem == "" || info.FilesystemType == "" || info.FilesystemType == info.Filesystem {
		t.Fatalf("filesystem identity and format must be distinct: %+v", info)
	}
}
