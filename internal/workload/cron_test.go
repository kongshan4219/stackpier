package workload_test

import (
	"net/http"
	"slices"
	"testing"

	"github.com/kongshan4219/stackpier/internal/apperr"
	"github.com/kongshan4219/stackpier/internal/workload"
)

func TestParseCronToOnCalendar_Valid(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name string
		expr string
		want []string
	}{
		{
			name: "every minute wildcard",
			expr: "* * * * *",
			want: []string{"*-*-* *:*:00"},
		},
		{
			name: "fixed time daily",
			expr: "30 3 * * *",
			want: []string{"*-*-* 03:30:00"},
		},
		{
			name: "extra surrounding and internal spaces",
			expr: "  30   3  *  *  *  ",
			want: []string{"*-*-* 03:30:00"},
		},
		{
			name: "step range and weekday range",
			expr: "*/5 9-17/2 * * 1-5",
			want: []string{"Mon,Tue,Wed,Thu,Fri *-*-* 09..17/2:00/5:00"},
		},
		{
			name: "start value with step and dom wildcard step",
			expr: "5/15 2/4 */3 4/2 *",
			want: []string{"*-04..12/2-01/3 02..23/4:05..59/15:00"},
		},
		{
			name: "sunday as 0",
			expr: "0 0 * * 0",
			want: []string{"Sun *-*-* 00:00:00"},
		},
		{
			name: "sunday as 7",
			expr: "0 0 * * 7",
			want: []string{"Sun *-*-* 00:00:00"},
		},
		{
			name: "sunday deduplicated 0 and 7",
			expr: "0 0 * * 0,7",
			want: []string{"Sun *-*-* 00:00:00"},
		},
		{
			name: "weekday range crossing to 7",
			expr: "0 8 * * 5-7",
			want: []string{"Fri,Sat,Sun *-*-* 08:00:00"},
		},
		{
			name: "weekday lowercase aliases",
			expr: "0 8 * * mon,wed,fri",
			want: []string{"Mon,Wed,Fri *-*-* 08:00:00"},
		},
		{
			name: "weekday mixed case deduplicated canonical order",
			expr: "0 8 * * FRI,SUN,MON,wed,0,7",
			want: []string{"Mon,Wed,Fri,Sun *-*-* 08:00:00"},
		},
		{
			name: "weekday named range ending in sun",
			expr: "0 8 * * fri-sun",
			want: []string{"Fri,Sat,Sun *-*-* 08:00:00"},
		},
		{
			name: "weekday named range starting in sun",
			expr: "0 8 * * sun-tue",
			want: []string{"Mon,Tue,Sun *-*-* 08:00:00"},
		},
		{
			name: "weekday range with step",
			expr: "0 8 * * 1-5/2",
			want: []string{"Mon,Wed,Fri *-*-* 08:00:00"},
		},
		{
			name: "weekday wildcard with step",
			expr: "0 8 * * */2",
			want: []string{"Tue,Thu,Sat,Sun *-*-* 08:00:00"},
		},
		{
			name: "minute step max boundary 60",
			expr: "*/60 * * * *",
			want: []string{"*-*-* *:00/60:00"},
		},
		{
			name: "hour step max boundary 24",
			expr: "0 */24 * * *",
			want: []string{"*-*-* 00/24:00:00"},
		},
		{
			name: "dom step max boundary 31",
			expr: "0 0 */31 * *",
			want: []string{"*-*-01/31 00:00:00"},
		},
		{
			name: "month step max boundary 12",
			expr: "0 0 * */12 *",
			want: []string{"*-01/12-* 00:00:00"},
		},
		{
			name: "weekday range step max boundary 7",
			expr: "0 0 * * 1-6/7",
			want: []string{"Mon *-*-* 00:00:00"},
		},
		{
			name: "weekday wildcard step max boundary 7",
			expr: "0 0 * * */7",
			want: []string{"Sun *-*-* 00:00:00"},
		},
		{
			name: "month aliases lowercase",
			expr: "0 0 1 jan,dec *",
			want: []string{"*-01,12-01 00:00:00"},
		},
		{
			name: "month alias range with step",
			expr: "0 0 1 JAN-MAR/2,oct *",
			want: []string{"*-01..03/2,10-01 00:00:00"},
		},
		{
			name: "dom and dow both constrained produces OR pair",
			expr: "15 4 1,15 * 1",
			want: []string{
				"*-*-01,15 04:15:00",
				"Mon *-*-* 04:15:00",
			},
		},
		{
			name: "dom and dow both constrained preserves month on both lines",
			expr: "15 4 1,15 jan,jun 5-7",
			want: []string{
				"*-01,06-01,15 04:15:00",
				"Fri,Sat,Sun *-01,06-* 04:15:00",
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := workload.ParseCronToOnCalendar(tc.expr)
			if err != nil {
				t.Fatalf("ParseCronToOnCalendar(%q) error = %v, want nil", tc.expr, err)
			}
			if !slices.Equal(got, tc.want) {
				t.Fatalf("ParseCronToOnCalendar(%q) = %#v, want %#v", tc.expr, got, tc.want)
			}
		})
	}
}

func TestParseCronToOnCalendar_Invalid(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name string
		expr string
	}{
		{"empty", ""},
		{"whitespace only", "   "},
		{"four fields", "* * * *"},
		{"six fields", "* * * * * *"},
		{"minute out of range 60", "60 * * * *"},
		{"minute negative", "-1 * * * *"},
		{"hour out of range 24", "0 24 * * *"},
		{"dom out of range 0", "0 0 0 * *"},
		{"dom out of range 32", "0 0 32 * *"},
		{"month out of range 0", "0 0 * 0 *"},
		{"month out of range 13", "0 0 * 13 *"},
		{"dow out of range 8", "0 0 * * 8"},
		{"step zero wildcard", "*/0 * * * *"},
		{"step zero range", "1-10/0 * * * *"},
		{"step zero dow", "0 0 * * */0"},
		{"step negative", "*/-2 * * * *"},
		{"step non-numeric", "*/abc * * * *"},
		{"step missing", "*/ * * * *"},
		{"step exceeds minute span 61", "*/61 * * * *"},
		{"step exceeds minute span range 61", "1-10/61 * * * *"},
		{"step exceeds minute span start 61", "5/61 * * * *"},
		{"step exceeds hour span 25", "0 */25 * * *"},
		{"step exceeds dom span 32", "0 0 */32 * *"},
		{"step exceeds month span 13", "0 0 * */13 *"},
		{"step exceeds dow span wildcard 8", "0 0 * * */8"},
		{"step exceeds dow span range 8", "0 0 * * 1-6/8"},
		{"step exceeds dow int64 max", "0 0 * * 1-6/9223372036854775807"},
		{"step exceeds minute int64 max", "*/9223372036854775807 * * * *"},
		{"step exceeds int32 overflow", "*/2147483648 * * * *"},
		{"step exceeds huge integer", "*/999999999999999999999999999999 * * * *"},
		{"multiple slashes", "1/2/3 * * * *"},
		{"inverted range minute", "10-5 * * * *"},
		{"inverted range hour", "0 18-9 * * *"},
		{"inverted range dom", "0 0 20-10 * *"},
		{"inverted range month", "0 0 * dec-jan *"},
		{"inverted range dow numeric", "0 0 * * 5-1"},
		{"inverted range dow to zero", "0 0 * * 5-0"},
		{"inverted range dow named", "0 0 * * fri-mon"},
		{"illegal shell chars", "0 0 * * ;id"},
		{"newline injection", "0 0 * * *\nUser=root"},
		{"tab control char", "0 0\t* * *"},
		{"non-ascii nbsp separator", "0\u00a00\u00a0*\u00a0*\u00a0*"},
		{"nul byte", "0 0 * * *\x00"},
		{"trailing backslash", `0 0 * * * \`},
		{"macro unsupported", "@daily"},
		{"question mark unsupported", "0 0 ? * *"},
		{"empty list leading comma", ",1 * * * *"},
		{"empty list trailing comma", "1, * * * *"},
		{"empty list double comma", "1,,2 * * * *"},
		{"wildcard in list", "*,5 * * * *"},
		{"wildcard in dow list", "0 0 * * *,1"},
		{"month alias in minute", "jan * * * *"},
		{"dow alias in dom", "0 0 mon * *"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := workload.ParseCronToOnCalendar(tc.expr)
			if got != nil {
				t.Fatalf("ParseCronToOnCalendar(%q) returned %#v on error", tc.expr, got)
			}
			appErr := assertAppError(t, err, http.StatusBadRequest, apperr.CodeValidationError)
			details, _ := appErr.Details.(map[string]any)
			if details["field"] != "spec.schedule" {
				t.Fatalf("details.field = %v, want spec.schedule (details=%#v)", details["field"], details)
			}
		})
	}
}

func TestParseCron_ResolveTimerSchedules(t *testing.T) {
	t.Parallel()

	t.Run("on_calendar valid and trimmed", func(t *testing.T) {
		got, err := workload.ResolveTimerSchedules("on_calendar", "  *-*-* 03:00:00  ")
		if err != nil {
			t.Fatalf("ResolveTimerSchedules(on_calendar) error = %v", err)
		}
		want := []string{"*-*-* 03:00:00"}
		if !slices.Equal(got, want) {
			t.Fatalf("got = %#v, want %#v", got, want)
		}
	})

	t.Run("on_calendar invalid inputs", func(t *testing.T) {
		bad := []string{
			"",
			"   ",
			"daily\nExecStart=/bin/sh",
			"daily\r\nUser=root",
			"daily\x00",
			`daily \`,
			`daily \   `,
		}
		for _, expr := range bad {
			_, err := workload.ResolveTimerSchedules("on_calendar", expr)
			appErr := assertAppError(t, err, http.StatusBadRequest, apperr.CodeValidationError)
			details, _ := appErr.Details.(map[string]any)
			if details["field"] != "spec.schedule" {
				t.Fatalf("expr=%q details.field = %v, want spec.schedule", expr, details["field"])
			}
		}
	})

	t.Run("cron delegates to ParseCronToOnCalendar", func(t *testing.T) {
		got, err := workload.ResolveTimerSchedules("cron", "15 4 1,15 * 1")
		if err != nil {
			t.Fatalf("ResolveTimerSchedules(cron) error = %v", err)
		}
		want := []string{"*-*-01,15 04:15:00", "Mon *-*-* 04:15:00"}
		if !slices.Equal(got, want) {
			t.Fatalf("got = %#v, want %#v", got, want)
		}

		_, err = workload.ResolveTimerSchedules("cron", "60 * * * *")
		appErr := assertAppError(t, err, http.StatusBadRequest, apperr.CodeValidationError)
		details, _ := appErr.Details.(map[string]any)
		if details["field"] != "spec.schedule" {
			t.Fatalf("details.field = %v, want spec.schedule", details["field"])
		}
	})

	t.Run("unknown schedule_type rejected", func(t *testing.T) {
		for _, st := range []string{"", "interval", "CRON", "oncalendar"} {
			_, err := workload.ResolveTimerSchedules(st, "daily")
			appErr := assertAppError(t, err, http.StatusBadRequest, apperr.CodeValidationError)
			details, _ := appErr.Details.(map[string]any)
			if details["field"] != "spec.schedule_type" {
				t.Fatalf("schedule_type=%q details.field = %v, want spec.schedule_type", st, details["field"])
			}
		}
	})
}
