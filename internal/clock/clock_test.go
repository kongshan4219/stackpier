package clock_test

import (
	"strings"
	"testing"
	"time"

	"github.com/kongshan4219/stackpier/internal/clock"
)

func TestFormatRFC3339_UsesShanghaiOffset(t *testing.T) {
	t.Parallel()

	est := time.FixedZone("EST", -5*3600)
	cases := []struct {
		name  string
		input time.Time
		want  string
	}{
		{
			name:  "utc winter timestamp",
			input: time.Date(2026, 11, 30, 5, 30, 0, 0, time.UTC),
			want:  "2026-11-30T13:30:00+08:00",
		},
		{
			name:  "utc summer timestamp without dst",
			input: time.Date(2026, 7, 15, 10, 15, 45, 0, time.UTC),
			want:  "2026-07-15T18:15:45+08:00",
		},
		{
			name:  "utc crosses day boundary in shanghai",
			input: time.Date(2026, 11, 30, 18, 30, 0, 0, time.UTC),
			want:  "2026-12-01T02:30:00+08:00",
		},
		{
			name:  "non-utc input converts to shanghai",
			input: time.Date(2026, 11, 30, 0, 30, 0, 0, est),
			want:  "2026-11-30T13:30:00+08:00",
		},
	}

	for _, tc := range cases {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			got := clock.FormatRFC3339(tc.input)
			if !strings.HasSuffix(got, "+08:00") {
				t.Fatalf("FormatRFC3339(%v) = %q, want +08:00 suffix", tc.input, got)
			}
			if got != tc.want {
				t.Fatalf("FormatRFC3339(%v) = %q, want %q", tc.input, got, tc.want)
			}

			parsed, err := time.Parse(time.RFC3339, got)
			if err != nil {
				t.Fatalf("time.Parse(RFC3339, %q) failed: %v", got, err)
			}
			if !parsed.Equal(tc.input) {
				t.Fatalf("parsed time %v does not equal original instant %v", parsed, tc.input)
			}
		})
	}
}

func TestLocationAndNow_UseShanghaiOffset(t *testing.T) {
	t.Parallel()

	loc := clock.Location()
	if loc == nil {
		t.Fatal("Location() returned nil")
	}

	now := clock.Now()
	if now.Location() != loc {
		t.Fatalf("Now().Location() = %v, want %v", now.Location(), loc)
	}

	_, offset := now.Zone()
	if offset != 8*3600 {
		t.Fatalf("Now().Zone() offset = %d, want %d", offset, 8*3600)
	}

	formatted := clock.FormatRFC3339(now)
	if !strings.HasSuffix(formatted, "+08:00") {
		t.Fatalf("FormatRFC3339(Now()) = %q, want +08:00 suffix", formatted)
	}
}
