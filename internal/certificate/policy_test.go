package certificate

import (
	"testing"
	"time"

	"github.com/kongshan4219/stackpier/internal/clock"
)

func TestRenewalAndAlertThresholds(t *testing.T) {
	end := time.Date(2026, 8, 1, 0, 0, 0, 0, clock.Location())
	day := 24 * time.Hour
	for _, tc := range []struct {
		life time.Duration
		days int
		want time.Duration
	}{
		{90 * day, 15, 15 * day}, {30 * day, 15, 10 * day}, {day + time.Second, 15, (day + time.Second) / 3}, {90 * day, 45, 30 * day}, {30 * day, 1, day},
	} {
		if got := renewAt(end.Add(-tc.life), end, tc.days); end.Sub(got) != tc.want {
			t.Errorf("renewal %v: %v", tc, end.Sub(got))
		}
	}
	for delta, want := range map[time.Duration]int{16 * day: -1, 15 * day: 15, 7 * day: 7, 2 * day: 3, day: 1, 0: 0, -day: 0} {
		if got := threshold(delta); got != want {
			t.Errorf("threshold(%v)=%v", delta, got)
		}
	}
	for failures, hours := range []int{1, 6, 12, 24, 24} {
		if got := retryAt(end, failures, time.Time{}); got.Sub(end) != time.Duration(hours)*time.Hour {
			t.Fatalf("failures %d: %v", failures, got)
		}
	}
	if got := retryAt(end, 0, end.Add(day)); !got.Equal(end.Add(day)) {
		t.Fatal(got)
	}
}

func TestLastDailySlot(t *testing.T) {
	at := time.Date(2026, 8, 1, 2, 0, 0, 0, clock.Location())
	daily, err := dailyCron("02:00")
	if err != nil {
		t.Fatal(err)
	}
	if got := daily.AtOrBefore(at.UTC()); !got.Equal(at) {
		t.Fatal(got)
	}
	if got := daily.AtOrBefore(at.Add(-time.Nanosecond)); !got.Equal(at.Add(-24 * time.Hour)) {
		t.Fatal(got)
	}
	if got := daily.Next(at.UTC()); !got.Equal(at.Add(day)) || got.Location().String() != "Asia/Shanghai" {
		t.Fatal(got)
	}
	if got := daily.Next(at.Add(-time.Nanosecond)); !got.Equal(at) {
		t.Fatal(got)
	}
	if again, e := dailyCron("02:00"); e != nil || again != daily {
		t.Fatal("expected cached check time")
	}
	for _, bad := range []string{"2:00", "02:60", "24:00", "02:00:00", "* * * * *"} {
		if _, e := dailyCron(bad); e == nil {
			t.Errorf("invalid check time %q", bad)
		}
	}
}

func TestDetailUsesRevisedDailySlot(t *testing.T) {
	now := time.Date(2026, 8, 1, 23, 58, 59, 999999999, clock.Location())
	s := fixture(t, Options{Now: func() time.Time { return now.UTC() }})
	d := basicDefinition()
	addDefinition(t, s, d)
	if _, err := s.db.Exec("UPDATE certificate_settings SET check_time='23:59'"); err != nil {
		t.Fatal(err)
	}
	detail, err := s.Detail(t.Context(), d.ID)
	if err != nil || detail.NextCheckAt == nil || !detail.NextCheckAt.Equal(now.Add(time.Nanosecond)) {
		t.Fatalf("late slot %v %v", detail.NextCheckAt, err)
	}
	now = now.Add(time.Nanosecond)
	detail, err = s.Detail(t.Context(), d.ID)
	if err != nil || detail.NextCheckAt == nil || !detail.NextCheckAt.Equal(now.Add(day)) {
		t.Fatalf("tomorrow %v %v", detail.NextCheckAt, err)
	}
}
