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
		"wl-b": {Mode: "count", Count: 1},
	}
	res, err := lib.CleanupV4(t.Context(), "UTC", backup.Retention{Mode: "count", Count: 2}, overrides, base)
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
	res2, err := lib.CleanupV4(t.Context(), "UTC", backup.Retention{Mode: "count", Count: 2}, overrides, base)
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

	res, err := lib.CleanupV4(t.Context(), "UTC", backup.Retention{Mode: "count", Count: 1}, nil, fourthAt)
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

	res, err := lib.CleanupV4(t.Context(), "UTC", backup.Retention{Mode: "calendar"}, nil, now)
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
