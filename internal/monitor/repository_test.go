package monitor_test

import (
	"context"
	"database/sql"
	"errors"
	"net/http"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/kongshan4219/stackpier/internal/apperr"
	"github.com/kongshan4219/stackpier/internal/clock"
	"github.com/kongshan4219/stackpier/internal/monitor"
	"github.com/kongshan4219/stackpier/internal/remote"
	"github.com/kongshan4219/stackpier/internal/server"
	"github.com/kongshan4219/stackpier/internal/store"
)

func openMonitorTestDB(t *testing.T) (*sql.DB, *server.Repository, *monitor.Repository) {
	t.Helper()

	ctx := context.Background()
	dbPath := filepath.Join(t.TempDir(), "monitor.db")
	db, err := store.Open(ctx, dbPath)
	if err != nil {
		t.Fatalf("store.Open(%q) failed: %v", dbPath, err)
	}
	t.Cleanup(func() {
		_ = db.Close()
	})
	return db, server.NewRepository(db), monitor.NewRepository(db)
}

func seedTestServer(t *testing.T, ctx context.Context, srvRepo *server.Repository, id string) {
	t.Helper()

	now := clock.FormatRFC3339(clock.Now())
	srv := server.Server{
		ID:                 id,
		Name:               "node-" + id,
		Host:               "192.0.2.10",
		Port:               22,
		Username:           "ops",
		AuthType:           remote.AuthTypePassword,
		SSHSecret:          "secret-pass",
		ManagedRoot:        "/opt/stackpier",
		MonitorEnabled:     true,
		MonitorIntervalSec: 30,
		Status:             server.StatusOnline,
		CreatedAt:          now,
		UpdatedAt:          now,
	}
	if err := srvRepo.Create(ctx, srv); err != nil {
		t.Fatalf("seed server %s failed: %v", id, err)
	}
}

func TestRepository_InsertGetLatestAndCascadeDelete(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	db, srvRepo, repo := openMonitorTestDB(t)

	seedTestServer(t, ctx, srvRepo, "srv-1")
	seedTestServer(t, ctx, srvRepo, "srv-2")

	// No samples yet: GetLatest must return (nil, nil).
	latest, err := repo.GetLatest(ctx, "srv-1")
	if err != nil {
		t.Fatalf("GetLatest on empty server failed: %v", err)
	}
	if latest != nil {
		t.Fatalf("GetLatest on empty server = %+v, want nil", latest)
	}

	// Insert first sample with Disks == nil and verify disks_json is persisted as '[]'
	// and GetLatest deserializes Disks as a non-nil empty slice.
	s1 := monitor.MetricSample{
		ServerID:         "srv-1",
		CollectedAt:      "2026-12-01T10:00:00+08:00",
		CPUPercent:       12.34,
		Load1:            0.11,
		Load5:            0.22,
		Load15:           0.33,
		MemUsedBytes:     1024,
		MemTotalBytes:    4096,
		DiskUsedBytes:    8192,
		DiskTotalBytes:   16384,
		Disks:            nil,
		NetRxBytesPerSec: 100.5,
		NetTxBytesPerSec: 50.25,
		UptimeSec:        3600,
	}
	id1, err := repo.InsertSample(ctx, s1)
	if err != nil {
		t.Fatalf("InsertSample(s1) failed: %v", err)
	}
	if id1 <= 0 {
		t.Fatalf("InsertSample(s1) id = %d, want > 0", id1)
	}

	var rawDisksJSON string
	if err := db.QueryRowContext(ctx, `SELECT disks_json FROM metric_samples WHERE id = ?`, id1).Scan(&rawDisksJSON); err != nil {
		t.Fatalf("query raw disks_json failed: %v", err)
	}
	if rawDisksJSON != "[]" {
		t.Fatalf("stored disks_json for nil Disks = %q, want %q", rawDisksJSON, "[]")
	}

	got1, err := repo.GetLatest(ctx, "srv-1")
	if err != nil {
		t.Fatalf("GetLatest after s1 failed: %v", err)
	}
	if got1 == nil {
		t.Fatal("GetLatest after s1 = nil, want non-nil sample")
	}
	if got1.Disks == nil || len(got1.Disks) != 0 {
		t.Fatalf("GetLatest after s1 Disks = %#v, want non-nil empty slice", got1.Disks)
	}

	// Insert two more samples; third is latest and carries full Disks slice.
	s2 := monitor.MetricSample{
		ServerID:         "srv-1",
		CollectedAt:      "2026-12-01T10:00:30+08:00",
		CPUPercent:       25.5,
		Load1:            0.5,
		Load5:            0.4,
		Load15:           0.3,
		MemUsedBytes:     2048,
		MemTotalBytes:    4096,
		DiskUsedBytes:    9000,
		DiskTotalBytes:   16384,
		Disks:            []monitor.DiskMount{},
		NetRxBytesPerSec: 200.0,
		NetTxBytesPerSec: 150.0,
		UptimeSec:        3630,
	}
	id2, err := repo.InsertSample(ctx, s2)
	if err != nil {
		t.Fatalf("InsertSample(s2) failed: %v", err)
	}
	if id2 <= id1 {
		t.Fatalf("InsertSample(s2) id = %d, want > %d", id2, id1)
	}

	wantDisks := []monitor.DiskMount{
		{
			Device:      "/dev/vda1",
			MountPoint:  "/",
			FSType:      "ext4",
			UsedBytes:   10_000_000_000,
			TotalBytes:  40_000_000_000,
			AvailBytes:  30_000_000_000,
			UsedPercent: 25.0,
		},
		{
			Device:      "/dev/vdb1",
			MountPoint:  "/data",
			FSType:      "xfs",
			UsedBytes:   50_000_000_000,
			TotalBytes:  100_000_000_000,
			AvailBytes:  50_000_000_000,
			UsedPercent: 50.0,
		},
	}
	s3 := monitor.MetricSample{
		ServerID:         "srv-1",
		CollectedAt:      "2026-12-01T10:01:00+08:00",
		CPUPercent:       47.89,
		Load1:            1.25,
		Load5:            0.95,
		Load15:           0.80,
		MemUsedBytes:     3072,
		MemTotalBytes:    4096,
		DiskUsedBytes:    10_000_000_000,
		DiskTotalBytes:   40_000_000_000,
		Disks:            wantDisks,
		NetRxBytesPerSec: 1024.75,
		NetTxBytesPerSec: 512.25,
		UptimeSec:        3660,
	}
	id3, err := repo.InsertSample(ctx, s3)
	if err != nil {
		t.Fatalf("InsertSample(s3) failed: %v", err)
	}
	if id3 <= id2 {
		t.Fatalf("InsertSample(s3) id = %d, want > %d", id3, id2)
	}

	gotLatest, err := repo.GetLatest(ctx, "srv-1")
	if err != nil {
		t.Fatalf("GetLatest after 3 inserts failed: %v", err)
	}
	if gotLatest == nil {
		t.Fatal("GetLatest after 3 inserts = nil, want s3")
	}

	wantLatest := s3
	wantLatest.ID = id3
	if !reflect.DeepEqual(*gotLatest, wantLatest) {
		t.Fatalf("GetLatest = %+v,\nwant     = %+v", *gotLatest, wantLatest)
	}

	// Verify tie-breaking when another sample shares the exact same collected_at: higher id wins.
	s4SameSec := s3
	s4SameSec.CPUPercent = 51.25
	id4, err := repo.InsertSample(ctx, s4SameSec)
	if err != nil {
		t.Fatalf("InsertSample(s4SameSec) failed: %v", err)
	}
	gotTie, err := repo.GetLatest(ctx, "srv-1")
	if err != nil {
		t.Fatalf("GetLatest after same-second insert failed: %v", err)
	}
	if gotTie == nil || gotTie.ID != id4 || gotTie.CPUPercent != 51.25 {
		t.Fatalf("GetLatest same-second tie-break = %+v, want id=%d cpu=51.25", gotTie, id4)
	}

	// Verify server isolation: srv-2 still has no samples.
	gotSrv2, err := repo.GetLatest(ctx, "srv-2")
	if err != nil {
		t.Fatalf("GetLatest(srv-2) failed: %v", err)
	}
	if gotSrv2 != nil {
		t.Fatalf("GetLatest(srv-2) = %+v, want nil", gotSrv2)
	}

	// Deleting srv-1 must cascade-delete all associated metric_samples rows.
	if err := srvRepo.Delete(ctx, "srv-1"); err != nil {
		t.Fatalf("srvRepo.Delete(srv-1) failed: %v", err)
	}

	afterDeleteLatest, err := repo.GetLatest(ctx, "srv-1")
	if err != nil {
		t.Fatalf("GetLatest after server delete failed: %v", err)
	}
	if afterDeleteLatest != nil {
		t.Fatalf("GetLatest after server delete = %+v, want nil", afterDeleteLatest)
	}

	afterDeleteList, err := repo.ListRange(ctx, "srv-1", "2026-12-01T00:00:00+08:00", "2026-12-01T23:59:59+08:00")
	if err != nil {
		t.Fatalf("ListRange after server delete failed: %v", err)
	}
	if afterDeleteList == nil || len(afterDeleteList) != 0 {
		t.Fatalf("ListRange after server delete = %#v, want non-nil empty slice", afterDeleteList)
	}
}

func TestRepository_ListRangeAndDeleteBefore(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	_, srvRepo, repo := openMonitorTestDB(t)

	seedTestServer(t, ctx, srvRepo, "srv-history")
	seedTestServer(t, ctx, srvRepo, "srv-subsec")

	loc := clock.Location()
	now := time.Date(2026, 12, 1, 12, 0, 0, 0, loc)

	// Insert 5 samples spanning 10 days (-9d, -8d, -6d, -1d, today) in intentionally scrambled order
	// to confirm ListRange sorts by collected_at ASC, id ASC.
	dayOffsets := []int{-6, -9, 0, -8, -1}
	for _, offset := range dayOffsets {
		ts := now.AddDate(0, 0, offset)
		sample := monitor.MetricSample{
			ServerID:       "srv-history",
			CollectedAt:    clock.FormatRFC3339(ts),
			CPUPercent:     float64(50 + offset),
			Load1:          1.0,
			Load5:          0.8,
			Load15:         0.5,
			MemUsedBytes:   2048,
			MemTotalBytes:  4096,
			DiskUsedBytes:  4096,
			DiskTotalBytes: 8192,
			UptimeSec:      int64(10000 + offset*100),
		}
		if _, err := repo.InsertSample(ctx, sample); err != nil {
			t.Fatalf("InsertSample(offset=%d) failed: %v", offset, err)
		}
	}

	// Verify closed interval [now-8d, now-1d] inclusively returns -8d, -6d, -1d in ascending order.
	fromStr := clock.FormatRFC3339(now.AddDate(0, 0, -8))
	toStr := clock.FormatRFC3339(now.AddDate(0, 0, -1))
	gotRange, err := repo.ListRange(ctx, "srv-history", fromStr, toStr)
	if err != nil {
		t.Fatalf("ListRange(%s, %s) failed: %v", fromStr, toStr, err)
	}

	wantTimestamps := []string{
		clock.FormatRFC3339(now.AddDate(0, 0, -8)),
		clock.FormatRFC3339(now.AddDate(0, 0, -6)),
		clock.FormatRFC3339(now.AddDate(0, 0, -1)),
	}
	if len(gotRange) != len(wantTimestamps) {
		t.Fatalf("ListRange count = %d, want %d (got=%+v)", len(gotRange), len(wantTimestamps), gotRange)
	}
	for i, wantTS := range wantTimestamps {
		if gotRange[i].CollectedAt != wantTS {
			t.Errorf("gotRange[%d].CollectedAt = %q, want %q", i, gotRange[i].CollectedAt, wantTS)
		}
		if gotRange[i].Disks == nil {
			t.Errorf("gotRange[%d].Disks = nil, want non-nil empty slice", i)
		}
	}

	// Verify same-timestamp tie-breaking (collected_at ASC, id ASC) and sub-second closed interval bounds.
	baseSub := time.Date(2026, 12, 1, 10, 0, 0, 0, loc)
	subSamples := []struct {
		ts  time.Time
		cpu float64
	}{
		{baseSub, 10},
		{baseSub.Add(time.Second), 20},
		{baseSub.Add(time.Second), 25}, // same collected_at, higher id
		{baseSub.Add(2 * time.Second), 30},
	}
	var subIDs []int64
	for _, item := range subSamples {
		id, err := repo.InsertSample(ctx, monitor.MetricSample{
			ServerID:       "srv-subsec",
			CollectedAt:    clock.FormatRFC3339(item.ts),
			CPUPercent:     item.cpu,
			MemUsedBytes:   1,
			MemTotalBytes:  2,
			DiskUsedBytes:  1,
			DiskTotalBytes: 2,
			UptimeSec:      100,
		})
		if err != nil {
			t.Fatalf("InsertSample(srv-subsec) failed: %v", err)
		}
		subIDs = append(subIDs, id)
	}

	// [10:00:00.500+08:00, 10:00:01.500+08:00] must exclude 10:00:00 and 10:00:02,
	// returning only the two 10:00:01 samples ordered by id ASC.
	subGot, err := repo.ListRange(
		ctx,
		"srv-subsec",
		"2026-12-01T10:00:00.500+08:00",
		"2026-12-01T10:00:01.500+08:00",
	)
	if err != nil {
		t.Fatalf("ListRange(sub-second window) failed: %v", err)
	}
	if len(subGot) != 2 {
		t.Fatalf("ListRange(sub-second window) count = %d, want 2 (got=%+v)", len(subGot), subGot)
	}
	if subGot[0].ID != subIDs[1] || subGot[1].ID != subIDs[2] {
		t.Fatalf("ListRange same-timestamp order ids = [%d, %d], want [%d, %d]", subGot[0].ID, subGot[1].ID, subIDs[1], subIDs[2])
	}

	// [10:00:00.200+08:00, 10:00:00.800+08:00] contains no whole-second timestamps: must return empty list without error.
	emptySubGot, err := repo.ListRange(
		ctx,
		"srv-subsec",
		"2026-12-01T10:00:00.200+08:00",
		"2026-12-01T10:00:00.800+08:00",
	)
	if err != nil {
		t.Fatalf("ListRange(empty sub-second window) failed: %v", err)
	}
	if emptySubGot == nil || len(emptySubGot) != 0 {
		t.Fatalf("ListRange(empty sub-second window) = %#v, want non-nil empty slice", emptySubGot)
	}

	// DeleteBefore with 7-day cutoff: must remove only -9d and -8d (2 rows) and keep -6d, -1d, today (3 rows) intact.
	cutoff7d := clock.FormatRFC3339(now.AddDate(0, 0, -7))
	deleted, err := repo.DeleteBefore(ctx, cutoff7d)
	if err != nil {
		t.Fatalf("DeleteBefore(%s) failed: %v", cutoff7d, err)
	}
	if deleted != 2 {
		t.Fatalf("DeleteBefore(%s) deleted = %d, want 2", cutoff7d, deleted)
	}

	remaining, err := repo.ListRange(
		ctx,
		"srv-history",
		clock.FormatRFC3339(now.AddDate(0, 0, -10)),
		clock.FormatRFC3339(now.AddDate(0, 0, 1)),
	)
	if err != nil {
		t.Fatalf("ListRange after DeleteBefore failed: %v", err)
	}
	wantRemaining := []string{
		clock.FormatRFC3339(now.AddDate(0, 0, -6)),
		clock.FormatRFC3339(now.AddDate(0, 0, -1)),
		clock.FormatRFC3339(now),
	}
	if len(remaining) != len(wantRemaining) {
		t.Fatalf("remaining count after DeleteBefore = %d, want %d (got=%+v)", len(remaining), len(wantRemaining), remaining)
	}
	for i, wantTS := range wantRemaining {
		if remaining[i].CollectedAt != wantTS {
			t.Errorf("remaining[%d].CollectedAt = %q, want %q", i, remaining[i].CollectedAt, wantTS)
		}
	}

	// Verify exact-boundary retention (collected_at == cutoff is kept) and sub-second cutoff deletion.
	exactCutoff := clock.FormatRFC3339(now.AddDate(0, 0, -6))
	deletedAtExact, err := repo.DeleteBefore(ctx, exactCutoff)
	if err != nil {
		t.Fatalf("DeleteBefore(exact=%s) failed: %v", exactCutoff, err)
	}
	if deletedAtExact != 0 {
		t.Fatalf("DeleteBefore(exact=%s) deleted = %d, want 0 (boundary sample must be retained)", exactCutoff, deletedAtExact)
	}

	subsecCutoff := now.AddDate(0, 0, -6).Add(500 * time.Millisecond).Format(time.RFC3339Nano)
	deletedAtSubsec, err := repo.DeleteBefore(ctx, subsecCutoff)
	if err != nil {
		t.Fatalf("DeleteBefore(subsec=%s) failed: %v", subsecCutoff, err)
	}
	if deletedAtSubsec != 1 {
		t.Fatalf("DeleteBefore(subsec=%s) deleted = %d, want 1 (sample at whole second before .500 cutoff)", subsecCutoff, deletedAtSubsec)
	}
}

func TestParseHistoryParamsAndDownsample(t *testing.T) {
	t.Parallel()

	loc := clock.Location()
	now := time.Date(2026, 12, 1, 14, 30, 0, 0, loc)

	t.Run("default empty from and to uses [now-1h, now] in Asia/Shanghai", func(t *testing.T) {
		t.Parallel()

		q, err := monitor.ParseHistoryParams("", "", "", now.UTC())
		if err != nil {
			t.Fatalf("ParseHistoryParams default failed: %v", err)
		}
		if !q.From.Equal(now.Add(-time.Hour)) {
			t.Errorf("q.From = %v, want %v", q.From, now.Add(-time.Hour))
		}
		if !q.To.Equal(now) {
			t.Errorf("q.To = %v, want %v", q.To, now)
		}
		if q.From.Location() != loc || q.To.Location() != loc {
			t.Errorf("locations = (%v, %v), want %v", q.From.Location(), q.To.Location(), loc)
		}
		if q.Step != 0 {
			t.Errorf("q.Step = %v, want 0", q.Step)
		}

		// Empty from with explicit historical to defaults to [to-1h, to].
		qToOnly, err := monitor.ParseHistoryParams("", "2026-11-30T08:00:00+08:00", "", now)
		if err != nil {
			t.Fatalf("ParseHistoryParams(to-only) failed: %v", err)
		}
		wantToOnly := time.Date(2026, 11, 30, 8, 0, 0, 0, loc)
		if !qToOnly.From.Equal(wantToOnly.Add(-time.Hour)) || !qToOnly.To.Equal(wantToOnly) {
			t.Errorf("to-only range = [%v, %v], want [%v, %v]", qToOnly.From, qToOnly.To, wantToOnly.Add(-time.Hour), wantToOnly)
		}

		// Explicit from with empty to defaults to [from, now].
		qFromOnly, err := monitor.ParseHistoryParams("2026-12-01T14:00:00+08:00", "", "", now)
		if err != nil {
			t.Fatalf("ParseHistoryParams(from-only) failed: %v", err)
		}
		wantFromOnly := time.Date(2026, 12, 1, 14, 0, 0, 0, loc)
		if !qFromOnly.From.Equal(wantFromOnly) || !qFromOnly.To.Equal(now) {
			t.Errorf("from-only range = [%v, %v], want [%v, %v]", qFromOnly.From, qFromOnly.To, wantFromOnly, now)
		}
	})

	t.Run("normalizes Z, +00:00, +08:00 and RFC3339Nano to Asia/Shanghai", func(t *testing.T) {
		t.Parallel()

		cases := []struct {
			name         string
			fromRaw      string
			toRaw        string
			stepRaw      string
			wantFromStr  string
			wantToStr    string
			wantBoundsOK bool
			wantStep     time.Duration
		}{
			{
				name:         "UTC Z and +00:00",
				fromRaw:      "2026-12-01T02:00:00Z",
				toRaw:        "2026-12-01T03:00:00+00:00",
				stepRaw:      "60s",
				wantFromStr:  "2026-12-01T10:00:00+08:00",
				wantToStr:    "2026-12-01T11:00:00+08:00",
				wantBoundsOK: true,
				wantStep:     60 * time.Second,
			},
			{
				name:         "Shanghai +08:00 with 5m step",
				fromRaw:      "2026-12-01T10:00:00+08:00",
				toRaw:        "2026-12-01T12:00:00+08:00",
				stepRaw:      "5m",
				wantFromStr:  "2026-12-01T10:00:00+08:00",
				wantToStr:    "2026-12-01T12:00:00+08:00",
				wantBoundsOK: true,
				wantStep:     5 * time.Minute,
			},
			{
				name:         "sub-second bounds ceil from and floor to",
				fromRaw:      "2026-12-01T02:00:00.250Z",
				toRaw:        "2026-12-01T02:00:01.750+00:00",
				stepRaw:      "",
				wantFromStr:  "2026-12-01T10:00:01+08:00",
				wantToStr:    "2026-12-01T10:00:01+08:00",
				wantBoundsOK: true,
				wantStep:     0,
			},
			{
				name:         "sub-second valid window with empty integer-second span",
				fromRaw:      "2026-12-01T10:00:00.200+08:00",
				toRaw:        "2026-12-01T10:00:00.800+08:00",
				stepRaw:      "",
				wantBoundsOK: false,
				wantStep:     0,
			},
		}

		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				t.Parallel()

				q, err := monitor.ParseHistoryParams(tc.fromRaw, tc.toRaw, tc.stepRaw, now)
				if err != nil {
					t.Fatalf("ParseHistoryParams(%q, %q, %q) failed: %v", tc.fromRaw, tc.toRaw, tc.stepRaw, err)
				}
				if !strings.HasSuffix(q.From.Format(time.RFC3339), "+08:00") {
					t.Errorf("q.From = %q, want +08:00 offset", q.From.Format(time.RFC3339))
				}
				if !strings.HasSuffix(q.To.Format(time.RFC3339), "+08:00") {
					t.Errorf("q.To = %q, want +08:00 offset", q.To.Format(time.RFC3339))
				}
				if q.Step != tc.wantStep {
					t.Errorf("q.Step = %v, want %v", q.Step, tc.wantStep)
				}

				gotFrom, gotTo, ok := q.SQLiteBounds()
				if ok != tc.wantBoundsOK {
					t.Fatalf("SQLiteBounds() ok = %v, want %v (from=%q, to=%q)", ok, tc.wantBoundsOK, gotFrom, gotTo)
				}
				if ok {
					if gotFrom != tc.wantFromStr || gotTo != tc.wantToStr {
						t.Errorf("SQLiteBounds() = (%q, %q), want (%q, %q)", gotFrom, gotTo, tc.wantFromStr, tc.wantToStr)
					}
				}
			})
		}
	})

	t.Run("rejects invalid from, to, range and step with 400 VALIDATION_ERROR", func(t *testing.T) {
		t.Parallel()

		invalidCases := []struct {
			name    string
			fromRaw string
			toRaw   string
			stepRaw string
		}{
			{"invalid from", "not-a-timestamp", "2026-12-01T12:00:00+08:00", ""},
			{"from missing timezone", "2026-12-01T10:00:00", "2026-12-01T12:00:00+08:00", ""},
			{"invalid to", "2026-12-01T10:00:00+08:00", "2026/12/01", ""},
			{"from after to", "2026-12-01T12:00:01+08:00", "2026-12-01T12:00:00+08:00", ""},
			{"from after to sub-second", "2026-12-01T12:00:00.800+08:00", "2026-12-01T12:00:00.200+08:00", ""},
			{"from after to cross-timezone", "2026-12-01T10:00:01+08:00", "2026-12-01T02:00:00Z", ""},
			{"step 0s", "", "", "0s"},
			{"step -5s", "", "", "-5s"},
			{"step 500ms", "", "", "500ms"},
			{"step 1500ms", "", "", "1500ms"},
			{"step abc", "", "", "abc"},
		}

		for _, tc := range invalidCases {
			t.Run(tc.name, func(t *testing.T) {
				t.Parallel()

				_, err := monitor.ParseHistoryParams(tc.fromRaw, tc.toRaw, tc.stepRaw, now)
				if err == nil {
					t.Fatalf("ParseHistoryParams(%q, %q, %q) succeeded, want VALIDATION_ERROR", tc.fromRaw, tc.toRaw, tc.stepRaw)
				}
				var appErr *apperr.AppError
				if !errors.As(err, &appErr) {
					t.Fatalf("err = %T (%v), want *apperr.AppError", err, err)
				}
				if appErr.Status != http.StatusBadRequest {
					t.Errorf("appErr.Status = %d, want %d", appErr.Status, http.StatusBadRequest)
				}
				if appErr.Code != apperr.CodeValidationError {
					t.Errorf("appErr.Code = %q, want %q", appErr.Code, apperr.CodeValidationError)
				}
			})
		}
	})

	t.Run("rejects extreme years overflowing 4-digit RFC 3339 after Shanghai normalization or second rounding", func(t *testing.T) {
		t.Parallel()

		extremeCases := []struct {
			name       string
			fromRaw    string
			toRaw      string
			wantField  string
			wantReason string
		}{
			{
				name:       "to 9999-12-31T23:59:59Z overflows to year 10000 in +08:00",
				fromRaw:    "",
				toRaw:      "9999-12-31T23:59:59Z",
				wantField:  "to",
				wantReason: "out_of_range",
			},
			{
				name:       "from 9999-12-31T23:59:59.5+08:00 overflows to year 10000 after ceilToSecond",
				fromRaw:    "9999-12-31T23:59:59.5+08:00",
				toRaw:      "9999-12-31T23:59:59.9+08:00",
				wantField:  "from",
				wantReason: "out_of_range",
			},
			{
				name:       "from 0000-01-01T00:00:00+09:00 underflows to year -1 in +08:00",
				fromRaw:    "0000-01-01T00:00:00+09:00",
				toRaw:      "2026-12-01T12:00:00+08:00",
				wantField:  "from",
				wantReason: "out_of_range",
			},
			{
				name:       "default to-1h window underflows year 0000",
				fromRaw:    "",
				toRaw:      "0000-01-01T00:30:00+08:00",
				wantField:  "to",
				wantReason: "out_of_range",
			},
		}

		for _, tc := range extremeCases {
			t.Run(tc.name, func(t *testing.T) {
				t.Parallel()

				_, err := monitor.ParseHistoryParams(tc.fromRaw, tc.toRaw, "", now)
				if err == nil {
					t.Fatalf("ParseHistoryParams(%q, %q, \"\") succeeded, want 400 VALIDATION_ERROR", tc.fromRaw, tc.toRaw)
				}
				var appErr *apperr.AppError
				if !errors.As(err, &appErr) {
					t.Fatalf("err = %T (%v), want *apperr.AppError", err, err)
				}
				if appErr.Status != http.StatusBadRequest {
					t.Errorf("appErr.Status = %d, want %d", appErr.Status, http.StatusBadRequest)
				}
				if appErr.Code != apperr.CodeValidationError {
					t.Errorf("appErr.Code = %q, want %q", appErr.Code, apperr.CodeValidationError)
				}
				details, ok := appErr.Details.(map[string]any)
				if !ok {
					t.Fatalf("appErr.Details = %T (%#v), want map[string]any", appErr.Details, appErr.Details)
				}
				if details["field"] != tc.wantField {
					t.Errorf("appErr.Details[field] = %#v, want %q", details["field"], tc.wantField)
				}
				if details["reason"] != tc.wantReason {
					t.Errorf("appErr.Details[reason] = %#v, want %q", details["reason"], tc.wantReason)
				}
			})
		}

		// Valid max 4-digit Shanghai boundary (9999-12-31T15:59:59Z -> 9999-12-31T23:59:59+08:00) remains accepted.
		qMax, err := monitor.ParseHistoryParams("9999-12-31T15:59:59Z", "9999-12-31T15:59:59Z", "", now)
		if err != nil {
			t.Fatalf("ParseHistoryParams valid 9999 boundary failed: %v", err)
		}
		gotFrom, gotTo, ok := qMax.SQLiteBounds()
		if !ok || gotFrom != "9999-12-31T23:59:59+08:00" || gotTo != "9999-12-31T23:59:59+08:00" {
			t.Fatalf("SQLiteBounds() for valid 9999 boundary = (%q, %q, %v), want (9999-12-31T23:59:59+08:00, ..., true)", gotFrom, gotTo, ok)
		}
	})

	t.Run("Downsample step=0 returns raw samples with non-nil Disks", func(t *testing.T) {
		t.Parallel()

		raw := []monitor.MetricSample{
			{
				ID:          1,
				ServerID:    "srv-1",
				CollectedAt: "2026-12-01T10:00:10+08:00",
				CPUPercent:  15.5,
				Disks:       nil,
			},
			{
				ID:          2,
				ServerID:    "srv-1",
				CollectedAt: "2026-12-01T10:00:40+08:00",
				CPUPercent:  25.5,
				Disks: []monitor.DiskMount{
					{Device: "/dev/vda1", MountPoint: "/", FSType: "ext4", UsedBytes: 100, TotalBytes: 200, AvailBytes: 100, UsedPercent: 50},
				},
			},
		}

		got := monitor.Downsample(raw, 0)
		if len(got) != len(raw) {
			t.Fatalf("Downsample(step=0) len = %d, want %d", len(got), len(raw))
		}
		if got[0].Disks == nil || len(got[0].Disks) != 0 {
			t.Fatalf("got[0].Disks = %#v, want non-nil empty slice", got[0].Disks)
		}
		if got[0].CPUPercent != 15.5 || got[1].CPUPercent != 25.5 {
			t.Fatalf("Downsample(step=0) altered values: %+v", got)
		}
	})

	t.Run("Downsample 60s aggregates deterministic buckets monotonically with non-nil Disks", func(t *testing.T) {
		t.Parallel()

		diskBucket1Last := []monitor.DiskMount{
			{Device: "/dev/vda1", MountPoint: "/", FSType: "ext4", UsedBytes: 300, TotalBytes: 1000, AvailBytes: 700, UsedPercent: 30},
		}
		samples := []monitor.MetricSample{
			// Bucket 1: 10:00:00+08:00 (3 samples)
			{
				ID:               1,
				ServerID:         "srv-1",
				CollectedAt:      "2026-12-01T10:00:10+08:00",
				CPUPercent:       10.0,
				Load1:            0.30,
				Load5:            0.20,
				Load15:           0.10,
				MemUsedBytes:     1000,
				MemTotalBytes:    4000,
				DiskUsedBytes:    100,
				DiskTotalBytes:   1000,
				Disks:            []monitor.DiskMount{{Device: "/dev/vda1", MountPoint: "/", FSType: "ext4", UsedBytes: 100, TotalBytes: 1000, AvailBytes: 900, UsedPercent: 10}},
				NetRxBytesPerSec: 100.0,
				NetTxBytesPerSec: 10.0,
				UptimeSec:        100,
			},
			{
				ID:               2,
				ServerID:         "srv-1",
				CollectedAt:      "2026-12-01T10:00:30+08:00",
				CPUPercent:       20.0,
				Load1:            0.60,
				Load5:            0.50,
				Load15:           0.40,
				MemUsedBytes:     2000,
				MemTotalBytes:    4000,
				DiskUsedBytes:    200,
				DiskTotalBytes:   1000,
				Disks:            []monitor.DiskMount{{Device: "/dev/vda1", MountPoint: "/", FSType: "ext4", UsedBytes: 200, TotalBytes: 1000, AvailBytes: 800, UsedPercent: 20}},
				NetRxBytesPerSec: 200.0,
				NetTxBytesPerSec: 20.0,
				UptimeSec:        120,
			},
			{
				ID:               3,
				ServerID:         "srv-1",
				CollectedAt:      "2026-12-01T10:00:55+08:00",
				CPUPercent:       31.0, // mean = 61/3 = 20.333... -> 20.33
				Load1:            0.91, // mean = 1.81/3 = 0.6033... -> 0.60
				Load5:            0.80, // mean = 1.50/3 = 0.50
				Load15:           0.70, // mean = 1.20/3 = 0.40
				MemUsedBytes:     3001, // mean = 6001/3 = 2000.33 -> 2000
				MemTotalBytes:    4000,
				DiskUsedBytes:    302, // mean = 602/3 = 200.66 -> 201
				DiskTotalBytes:   1000,
				Disks:            diskBucket1Last,
				NetRxBytesPerSec: 301.0, // mean = 601/3 = 200.33
				NetTxBytesPerSec: 32.0,  // mean = 62/3 = 20.67
				UptimeSec:        145,   // mean = 365/3 = 121.66 -> 122
			},
			// Bucket 2: 10:01:00+08:00 (2 samples, last has nil Disks)
			{
				ID:               4,
				ServerID:         "srv-1",
				CollectedAt:      "2026-12-01T10:01:05+08:00",
				CPUPercent:       40.0,
				Load1:            1.0,
				Load5:            1.0,
				Load15:           1.0,
				MemUsedBytes:     2000,
				MemTotalBytes:    4000,
				DiskUsedBytes:    400,
				DiskTotalBytes:   1000,
				Disks:            []monitor.DiskMount{{Device: "/dev/vda1", MountPoint: "/", FSType: "ext4"}},
				NetRxBytesPerSec: 400.0,
				NetTxBytesPerSec: 40.0,
				UptimeSec:        200,
			},
			{
				ID:               5,
				ServerID:         "srv-1",
				CollectedAt:      "2026-12-01T10:01:50+08:00",
				CPUPercent:       60.0,
				Load1:            2.0,
				Load5:            1.5,
				Load15:           1.2,
				MemUsedBytes:     3001, // mean = 5001/2 = 2500.5 -> 2501
				MemTotalBytes:    4000,
				DiskUsedBytes:    500,
				DiskTotalBytes:   1000,
				Disks:            nil,
				NetRxBytesPerSec: 600.0,
				NetTxBytesPerSec: 60.0,
				UptimeSec:        245, // mean = 445/2 = 222.5 -> 223
			},
			// Bucket 3: 10:03:00+08:00 (1 sample, gap at 10:02)
			{
				ID:               6,
				ServerID:         "srv-1",
				CollectedAt:      "2026-12-01T10:03:20+08:00",
				CPUPercent:       5.55,
				Load1:            0.1,
				Load5:            0.1,
				Load15:           0.1,
				MemUsedBytes:     1024,
				MemTotalBytes:    4000,
				DiskUsedBytes:    500,
				DiskTotalBytes:   1000,
				Disks:            nil,
				NetRxBytesPerSec: 12.34,
				NetTxBytesPerSec: 56.78,
				UptimeSec:        335,
			},
		}

		got := monitor.Downsample(samples, 60*time.Second)
		if len(got) != 3 {
			t.Fatalf("Downsample(60s) len = %d, want 3 (got=%+v)", len(got), got)
		}

		// Verify strictly monotonically ascending Shanghai RFC3339 bucket timestamps.
		wantTimes := []string{
			"2026-12-01T10:00:00+08:00",
			"2026-12-01T10:01:00+08:00",
			"2026-12-01T10:03:00+08:00",
		}
		for i, wantTS := range wantTimes {
			if got[i].CollectedAt != wantTS {
				t.Errorf("got[%d].CollectedAt = %q, want %q", i, got[i].CollectedAt, wantTS)
			}
			if !strings.HasSuffix(got[i].CollectedAt, "+08:00") {
				t.Errorf("got[%d].CollectedAt = %q, want +08:00 suffix", i, got[i].CollectedAt)
			}
			if got[i].Disks == nil {
				t.Errorf("got[%d].Disks = nil, want non-nil slice", i)
			}
		}

		// Verify Bucket 1 averaged metrics and cloned last Disks.
		b0 := got[0]
		if b0.ServerID != "srv-1" {
			t.Errorf("b0.ServerID = %q, want %q", b0.ServerID, "srv-1")
		}
		if b0.CPUPercent != 20.33 || b0.Load1 != 0.6 || b0.Load5 != 0.5 || b0.Load15 != 0.4 {
			t.Errorf("b0 float metrics = (cpu=%.2f, load=%.2f/%.2f/%.2f), want (20.33, 0.60/0.50/0.40)", b0.CPUPercent, b0.Load1, b0.Load5, b0.Load15)
		}
		if b0.MemUsedBytes != 2000 || b0.MemTotalBytes != 4000 || b0.DiskUsedBytes != 201 || b0.DiskTotalBytes != 1000 || b0.UptimeSec != 122 {
			t.Errorf("b0 int metrics = (mem=%d/%d, disk=%d/%d, uptime=%d), want (2000/4000, 201/1000, 122)",
				b0.MemUsedBytes, b0.MemTotalBytes, b0.DiskUsedBytes, b0.DiskTotalBytes, b0.UptimeSec)
		}
		if b0.NetRxBytesPerSec != 200.33 || b0.NetTxBytesPerSec != 20.67 {
			t.Errorf("b0 net rates = (rx=%.2f, tx=%.2f), want (200.33, 20.67)", b0.NetRxBytesPerSec, b0.NetTxBytesPerSec)
		}
		if !reflect.DeepEqual(b0.Disks, diskBucket1Last) {
			t.Errorf("b0.Disks = %+v, want %+v", b0.Disks, diskBucket1Last)
		}
		// Mutating returned Disks must not mutate input slice.
		b0.Disks[0].UsedBytes = 999
		if diskBucket1Last[0].UsedBytes != 300 {
			t.Errorf("mutating Downsample Disks leaked to input slice: got %d, want 300", diskBucket1Last[0].UsedBytes)
		}

		// Verify Bucket 2 averaged metrics and non-nil empty Disks.
		b1 := got[1]
		if b1.CPUPercent != 50.0 || b1.Load1 != 1.5 || b1.Load5 != 1.25 || b1.Load15 != 1.1 {
			t.Errorf("b1 float metrics = (cpu=%.2f, load=%.2f/%.2f/%.2f), want (50.00, 1.50/1.25/1.10)", b1.CPUPercent, b1.Load1, b1.Load5, b1.Load15)
		}
		if b1.MemUsedBytes != 2501 || b1.DiskUsedBytes != 450 || b1.UptimeSec != 223 {
			t.Errorf("b1 int metrics = (mem=%d, disk=%d, uptime=%d), want (2501, 450, 223)", b1.MemUsedBytes, b1.DiskUsedBytes, b1.UptimeSec)
		}
		if len(b1.Disks) != 0 {
			t.Errorf("b1.Disks = %+v, want empty non-nil slice", b1.Disks)
		}

		// Verify empty input returns non-nil empty slice.
		emptyOut := monitor.Downsample(nil, 60*time.Second)
		if emptyOut == nil || len(emptyOut) != 0 {
			t.Fatalf("Downsample(nil, 60s) = %#v, want non-nil empty slice", emptyOut)
		}

		// Verify out-of-order input still produces deterministic ascending buckets with latest Disks.
		unordered := []monitor.MetricSample{samples[4], samples[2], samples[0], samples[3], samples[1]}
		gotUnordered := monitor.Downsample(unordered, 60*time.Second)
		if len(gotUnordered) != 2 {
			t.Fatalf("Downsample(unordered, 60s) len = %d, want 2", len(gotUnordered))
		}
		if gotUnordered[0].CollectedAt != "2026-12-01T10:00:00+08:00" || gotUnordered[1].CollectedAt != "2026-12-01T10:01:00+08:00" {
			t.Fatalf("Downsample(unordered) timestamps = [%q, %q]", gotUnordered[0].CollectedAt, gotUnordered[1].CollectedAt)
		}
		if !reflect.DeepEqual(gotUnordered[0].Disks, diskBucket1Last) {
			t.Fatalf("Downsample(unordered)[0].Disks = %+v, want %+v", gotUnordered[0].Disks, diskBucket1Last)
		}
	})
}

func TestRepository_RejectsNonFourDigitRFC3339Years(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	_, srvRepo, repo := openMonitorTestDB(t)
	seedTestServer(t, ctx, srvRepo, "srv-year-bounds")

	if _, err := repo.InsertSample(ctx, monitor.MetricSample{
		ServerID:    "srv-year-bounds",
		CollectedAt: "2026-12-01T10:00:00+08:00",
		CPUPercent:  10.0,
	}); err != nil {
		t.Fatalf("seed valid sample failed: %v", err)
	}

	for _, ts := range []string{
		"9999-12-31T23:59:59Z",
		"0000-01-01T00:00:00+09:00",
	} {
		if _, err := repo.InsertSample(ctx, monitor.MetricSample{
			ServerID:    "srv-year-bounds",
			CollectedAt: ts,
		}); err == nil {
			t.Errorf("InsertSample(%q) succeeded, want error for non-4-digit Shanghai year", ts)
		}
	}

	listCases := []struct {
		name string
		from string
		to   string
	}{
		{"to overflows year 9999", "2026-12-01T00:00:00+08:00", "9999-12-31T23:59:59Z"},
		{"from overflows year 9999 after ceilToSecond", "9999-12-31T23:59:59.5+08:00", "9999-12-31T23:59:59.9+08:00"},
		{"from underflows year 0000", "0000-01-01T00:00:00+09:00", "2026-12-01T23:59:59+08:00"},
	}
	for _, tc := range listCases {
		if _, err := repo.ListRange(ctx, "srv-year-bounds", tc.from, tc.to); err == nil {
			t.Errorf("ListRange(%s: %q..%q) succeeded, want error for non-4-digit Shanghai year", tc.name, tc.from, tc.to)
		}
	}

	for _, cutoff := range []string{
		"9999-12-31T23:59:59Z",
		"9999-12-31T23:59:59.5+08:00",
		"0000-01-01T00:00:00+09:00",
	} {
		if _, err := repo.DeleteBefore(ctx, cutoff); err == nil {
			t.Errorf("DeleteBefore(%q) succeeded, want error for non-4-digit Shanghai year", cutoff)
		}
	}

	// Ensure seeded sample was unaffected by rejected operations.
	got, err := repo.GetLatest(ctx, "srv-year-bounds")
	if err != nil || got == nil || got.CollectedAt != "2026-12-01T10:00:00+08:00" {
		t.Fatalf("seeded sample after rejected year-bound calls = (%+v, %v), want intact sample", got, err)
	}
}
