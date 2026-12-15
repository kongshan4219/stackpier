package schedule

import (
	"testing"
	"time"
)

func TestCalendar(t *testing.T) {
	for _, s := range []struct{ cron, base, want string }{
		{"30 2 * * *", "2026-03-08T05:00:00Z", "2026-03-09T06:30:00Z"},
		{"30 1 * * *", "2026-11-01T05:30:00Z", "2026-11-02T06:30:00Z"},
		{"30 1 * * *", "2026-11-01T04:00:00Z", "2026-11-01T05:30:00Z"},
		{"0 0 15 * mon", "2026-04-13T04:01:00Z", "2026-04-15T04:00:00Z"},
		{"0 0 15 * mon", "2026-04-15T04:01:00Z", "2026-04-20T04:00:00Z"},
		{"*/15 23 * jan sun", "2025-12-30T01:00:00Z", "2026-01-05T04:00:00Z"},
	} {
		c, err := Parse(s.cron, "America/New_York")
		if err != nil {
			t.Fatal(err)
		}
		base, _ := time.Parse(time.RFC3339, s.base)
		got := c.Next(base)
		if got.UTC().Format(time.RFC3339) != s.want {
			t.Errorf("%+v got %s", s, got)
		}
		if prev := c.AtOrBefore(got.Add(1 * time.Second)); !prev.Equal(got) {
			t.Error(prev)
		}
	}
}
