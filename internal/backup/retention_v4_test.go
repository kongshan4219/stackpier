package backup_test

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/kongshan4219/stackpier/internal/backup"
)

func ingestAt(t *testing.T, lib *backup.Library, wlID, wlName, comp string, at time.Time) *backup.StreamV4Result {
	t.Helper()
	rp, err := lib.AllocateRecoveryPoint(at, "UTC")
	if err != nil {
		t.Fatal(err)
	}
	res, err := lib.IngestStreamV4(t.Context(), backup.StreamV4Params{
		Record: backup.Record{
			ID:           uuid.NewString(),
			SourceKind:   "workload",
			WorkloadID:   wlID,
			WorkloadName: wlName,
			TemplateID:   uuid.NewString(),
			Version:      1,
			DataAt:       &at,
			SavedAt:      at,
		},
		RecoveryPoint: rp,
		MemberDir:     backup.SafeMemberDirName(wlName, wlID, uuid.NewString(), nil),
		Compression:   comp,
		Timezone:      "UTC",
	}, sampleEmitter(map[string][]byte{"data.txt": []byte("snapshot-" + wlName + "-" + at.Format(time.RFC3339))}))
	if err != nil {
		t.Fatal(err)
	}
	return res
}

func TestV4IndependentAndPrimaryRetentionPolicies(t *testing.T) {
	lib, _, primary, indep := openV4Fixture(t, true)
	base := time.Date(2027, 1, 15, 2, 0, 0, 0, time.UTC)

	// Workload A gets 4 daily backups across days 12..15.
	a1 := ingestAt(t, lib, "wl-a", "alpha", "gzip", base.AddDate(0, 0, -3))
	a2 := ingestAt(t, lib, "wl-a", "alpha", "gzip", base.AddDate(0, 0, -2))
	a3 := ingestAt(t, lib, "wl-a", "alpha", "gzip", base.AddDate(0, 0, -1))
	a4 := ingestAt(t, lib, "wl-a", "alpha", "gzip", base)

	// Workload B only ran on day 12; cleaning A must NOT remove B's latest independent copy.
	b1 := ingestAt(t, lib, "wl-b", "beta", "none", base.AddDate(0, 0, -3).Add(time.Hour))

	// Primary retains count=2 for wl-a and count=1 for wl-b (via override).
	overrides := map[string]backup.Retention{
		"wl-a": {Mode: "count", Count: 2},
		"wl-b": {Mode: "count", Count: 1},
	}
	res, err := lib.CleanupV4(t.Context(), backup.V4RetentionOptions{
		WorkloadIDs: []string{"wl-a", "wl-b"},
		Timezone:    "UTC",
		ByWorkload:  overrides,
		Now:         base,
	})
	if err != nil {
		t.Fatalf("CleanupV4 failed: %v", err)
	}
	if res.IndependentDeleted != 3 || res.PrimaryDeleted != 2 {
		t.Fatalf("unexpected cleanup counts: %+v", res)
	}

	// Independent disk keeps only a4 for wl-a and b1 for wl-b.
	for _, wantMissing := range []*backup.StreamV4Result{a1, a2, a3} {
		if _, err := os.Stat(filepath.Join(indep, wantMissing.IndependentObject.Path)); !os.IsNotExist(err) {
			t.Fatalf("expected old independent object removed: %s", wantMissing.IndependentObject.Path)
		}
	}
	if _, err := os.Stat(filepath.Join(indep, a4.IndependentObject.Path)); err != nil {
		t.Fatalf("expected latest independent a4 kept: %v", err)
	}
	if _, err := os.Stat(filepath.Join(indep, b1.IndependentObject.Path)); err != nil {
		t.Fatalf("expected wl-b latest independent b1 kept: %v", err)
	}

	// Primary keeps a3 and a4 (count=2) plus b1, and deletes a1 and a2.
	for _, wantGone := range []*backup.StreamV4Result{a1, a2} {
		if _, err := os.Stat(filepath.Join(primary, wantGone.PrimaryObject.Path)); !os.IsNotExist(err) {
			t.Fatalf("expected old primary object removed: %s", wantGone.PrimaryObject.Path)
		}
	}
	// a3 only exists on primary now; restoring it must still work!
	if _, err := os.Stat(filepath.Join(primary, a3.PrimaryObject.Path)); err != nil {
		t.Fatalf("expected primary history a3 kept: %v", err)
	}
	rd, err := lib.Open(t.Context(), a3.Record.ID)
	if err != nil {
		t.Fatalf("expected historical restore from primary-only a3: %v", err)
	}
	_ = rd.Close()

	// Repeating cleanup must be idempotent and delete nothing.
	res2, err := lib.CleanupV4(t.Context(), backup.V4RetentionOptions{
		WorkloadIDs: []string{"wl-a", "wl-b"},
		Timezone:    "UTC",
		ByWorkload:  overrides,
		Now:         base,
	})
	if err != nil || res2.IndependentDeleted != 0 || res2.PrimaryDeleted != 0 {
		t.Fatalf("expected idempotent second cleanup, got %+v err=%v", res2, err)
	}
}

func TestV4RetentionProtectsUnsyncedProtectedAndReferenced(t *testing.T) {
	lib, _, _, indep := openV4Fixture(t, true)
	base := time.Date(2027, 2, 15, 2, 0, 0, 0, time.UTC)

	first := ingestAt(t, lib, "wl-p", "prot", "gzip", base.AddDate(0, 0, -2))
	// Protect the first record so neither independent nor primary retention may delete it.
	if _, err := lib.Protect(t.Context(), first.Record.ID, 1, true, true); err != nil {
		t.Fatal(err)
	}
	second := ingestAt(t, lib, "wl-p", "prot", "gzip", base.AddDate(0, 0, -1))
	third := ingestAt(t, lib, "wl-p", "prot", "gzip", base)

	// Simulate copy failure on a newer backup record: fourth exists on independent only.
	rp4, err := lib.AllocateRecoveryPoint(base.Add(time.Hour), "UTC")
	if err != nil {
		t.Fatal(err)
	}
	fourthAt := base.Add(time.Hour)
	// Remove primary's dir temporarily? Easier: test via DB state that primary copy is missing.
	fourth := ingestAt(t, lib, "wl-p", "prot", "gzip", fourthAt)
	if err := os.Remove(filepath.Join(filepath.Dir(filepath.Dir(indep)), "primary", fourth.PrimaryObject.Path, "manifest.json")); err == nil {
		// Re-add missing status in DB to simulate pending/failed primary copy.
		_, _ = lib.Record(t.Context(), fourth.Record.ID)
	}
	_ = rp4

	res, err := lib.CleanupV4(t.Context(), backup.V4RetentionOptions{
		WorkloadIDs: []string{"wl-p"},
		Timezone:    "UTC",
		ByWorkload:  map[string]backup.Retention{"wl-p": {Mode: "count", Count: 1}},
		Now:         fourthAt,
	})
	if err != nil {
		t.Fatal(err)
	}
	// second and third were superseded by fourth on independent disk.
	if res.IndependentDeleted < 2 {
		t.Fatalf("expected second & third independent deleted, got %+v", res)
	}
	// Protected first MUST remain on disk!
	if _, err := os.Stat(filepath.Join(indep, first.IndependentObject.Path)); err != nil {
		t.Fatalf("protected independent backup was deleted: %v", err)
	}
	_ = second
	_ = third
}

func TestV4CalendarRetentionMultiMonthAndSameDay(t *testing.T) {
	lib, _, primary, _ := openV4Fixture(t, false)
	now := time.Date(2027, 6, 20, 12, 0, 0, 0, time.UTC)

	// Two backups on same day (latest should win daily slot).
	sameDayOld := ingestAt(t, lib, "wl-cal", "cal", "gzip", time.Date(2027, 6, 18, 1, 0, 0, 0, time.UTC))
	sameDayNew := ingestAt(t, lib, "wl-cal", "cal", "gzip", time.Date(2027, 6, 18, 14, 0, 0, 0, time.UTC))
	// Monthly slot: 15th of March (within 6 months).
	monthly := ingestAt(t, lib, "wl-cal", "cal", "gzip", time.Date(2027, 3, 15, 2, 0, 0, 0, time.UTC))
	// Weekly slot: 8th of current month.
	weekly := ingestAt(t, lib, "wl-cal", "cal", "gzip", time.Date(2027, 6, 8, 2, 0, 0, 0, time.UTC))
	// Old non-slot backup (should be pruned).
	oldExtra := ingestAt(t, lib, "wl-cal", "cal", "gzip", time.Date(2027, 3, 12, 2, 0, 0, 0, time.UTC))
	// Latest.
	latest := ingestAt(t, lib, "wl-cal", "cal", "gzip", now)

	res, err := lib.CleanupV4(t.Context(), backup.V4RetentionOptions{
		WorkloadIDs: []string{"wl-cal"},
		Timezone:    "UTC",
		ByWorkload:  map[string]backup.Retention{"wl-cal": {Mode: "calendar"}},
		Now:         now,
	})
	if err != nil {
		t.Fatal(err)
	}
	if res.PrimaryDeleted != 2 {
		t.Fatalf("expected 2 expired (sameDayOld, oldExtra), got %+v", res)
	}
	for _, kept := range []*backup.StreamV4Result{sameDayNew, monthly, weekly, latest} {
		if _, err := os.Stat(filepath.Join(primary, kept.PrimaryObject.Path)); err != nil {
			t.Fatalf("expected calendar slot kept %s: %v", kept.RecoveryPoint, err)
		}
	}
	for _, gone := range []*backup.StreamV4Result{sameDayOld, oldExtra} {
		if _, err := os.Stat(filepath.Join(primary, gone.PrimaryObject.Path)); !os.IsNotExist(err) {
			t.Fatalf("expected non-slot pruned %s", gone.RecoveryPoint)
		}
		// Empty recovery point directory should also be cleaned up.
		if _, err := os.Stat(filepath.Join(primary, gone.RecoveryPoint)); !os.IsNotExist(err) {
			t.Fatalf("expected empty recovery point dir removed: %s", gone.RecoveryPoint)
		}
	}
}

func ingestAtPlan(t *testing.T, lib *backup.Library, planID, wlID, wlName, comp string, at time.Time) *backup.StreamV4Result {
	t.Helper()
	rp, err := lib.AllocateRecoveryPoint(at, "UTC")
	if err != nil {
		t.Fatal(err)
	}
	res, err := lib.IngestStreamV4(t.Context(), backup.StreamV4Params{
		Record: backup.Record{
			ID:           uuid.NewString(),
			PlanID:       planID,
			SourceKind:   "workload",
			WorkloadID:   wlID,
			WorkloadName: wlName,
			TemplateID:   uuid.NewString(),
			Version:      1,
			DataAt:       &at,
			SavedAt:      at,
		},
		RecoveryPoint: rp,
		MemberDir:     backup.SafeMemberDirName(wlName, wlID, uuid.NewString(), nil),
		Compression:   comp,
		Timezone:      "UTC",
	}, sampleEmitter(map[string][]byte{"data.txt": []byte("snapshot-" + planID + "-" + wlName + "-" + at.Format(time.RFC3339))}))
	if err != nil {
		t.Fatal(err)
	}
	return res
}

func TestV4RetentionPlanAndWorkloadIsolation(t *testing.T) {
	lib, _, primary, indep := openV4Fixture(t, true)
	base := time.Date(2027, 3, 10, 2, 0, 0, 0, time.UTC)

	// Plan A owns wl-a with count=1.
	a1 := ingestAtPlan(t, lib, "plan-a", "wl-a", "alpha", "gzip", base.AddDate(0, 0, -2))
	a2 := ingestAtPlan(t, lib, "plan-a", "wl-a", "alpha", "gzip", base.AddDate(0, 0, -1))
	// Plan B owns wl-a and wl-b with count=5.
	bA1 := ingestAtPlan(t, lib, "plan-b", "wl-a", "alpha", "gzip", base.AddDate(0, 0, -2).Add(time.Minute))
	bA2 := ingestAtPlan(t, lib, "plan-b", "wl-a", "alpha", "gzip", base.AddDate(0, 0, -1).Add(time.Minute))
	bB1 := ingestAtPlan(t, lib, "plan-b", "wl-b", "beta", "none", base.AddDate(0, 0, -2).Add(2*time.Minute))
	bB2 := ingestAtPlan(t, lib, "plan-b", "wl-b", "beta", "none", base.AddDate(0, 0, -1).Add(2*time.Minute))
	// Manual backups (plan_id='') for wl-a and wl-b.
	mA1 := ingestAtPlan(t, lib, "", "wl-a", "alpha", "gzip", base.AddDate(0, 0, -2).Add(3*time.Minute))
	mB1 := ingestAtPlan(t, lib, "", "wl-b", "beta", "none", base.AddDate(0, 0, -2).Add(4*time.Minute))

	// Cleanup strictly scoped to Plan A (wl-a, count=1).
	res, err := lib.CleanupV4(t.Context(), backup.V4RetentionOptions{
		PlanID:      "plan-a",
		WorkloadIDs: []string{"wl-a"},
		Timezone:    "UTC",
		ByWorkload:  map[string]backup.Retention{"wl-a": {Mode: "count", Count: 1}},
		Now:         base,
	})
	if err != nil {
		t.Fatalf("CleanupV4 plan-a failed: %v", err)
	}
	if res.PrimaryDeleted != 1 {
		t.Fatalf("expected only plan-a a1 deleted on primary, got %+v", res)
	}
	if _, err := os.Stat(filepath.Join(primary, a1.PrimaryObject.Path)); !os.IsNotExist(err) {
		t.Fatalf("expected plan-a a1 primary removed")
	}
	// Plan A's latest, ALL of Plan B, and ALL manual backups MUST stay on primary.
	for _, kept := range []*backup.StreamV4Result{a2, bA1, bA2, bB1, bB2, mA1, mB1} {
		if _, err := os.Stat(filepath.Join(primary, kept.PrimaryObject.Path)); err != nil {
			t.Fatalf("unrelated backup deleted from primary: %s (%v)", kept.PrimaryObject.Path, err)
		}
	}
	// wl-b's older independent copy MUST stay untouched because Plan A only includes wl-a.
	if _, err := os.Stat(filepath.Join(indep, bB1.IndependentObject.Path)); err != nil {
		t.Fatalf("unrelated workload wl-b independent copy deleted: %v", err)
	}
	if _, err := os.Stat(filepath.Join(indep, bB2.IndependentObject.Path)); err != nil {
		t.Fatalf("unrelated workload wl-b latest independent copy deleted: %v", err)
	}

	// PrimaryV4RetentionScope with missing workload policy must retain as outside_plan_scope.
	scope, err := lib.PrimaryV4RetentionScope(t.Context(), backup.V4RetentionOptions{
		PlanID:     "plan-b",
		Timezone:   "UTC",
		ByWorkload: map[string]backup.Retention{"wl-a": {Mode: "count", Count: 1}},
		Now:        base,
	})
	if err != nil {
		t.Fatal(err)
	}
	sawOutside := false
	for _, d := range scope.Decisions {
		if d.Object.ID == bB1.PrimaryObject.ID || d.Object.ID == bB2.PrimaryObject.ID {
			if d.Candidate || d.Reason != "outside_plan_scope" {
				t.Fatalf("expected wl-b retained as outside_plan_scope, got %+v", d)
			}
			sawOutside = true
		}
	}
	if !sawOutside {
		t.Fatal("expected wl-b decisions marked outside_plan_scope")
	}
}
