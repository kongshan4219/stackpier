package schedule

import (
	"strconv"
	"strings"
	"time"
	_ "time/tzdata"
)

type Cron struct {
	Zone                          *time.Location
	minute, hour, dom, month, dow uint64
	either                        bool
}

// numeric consumes only canonical, range checked output of parseCronNumericField.
func numeric(expr string, max int) uint64 {
	if expr == "*" {
		return ^uint64(0)
	}
	var bits uint64
	for _, item := range strings.Split(expr, ",") {
		base, s, stepSet := strings.Cut(item, "/")
		start, end, ranged := strings.Cut(base, "..")
		a, _ := strconv.Atoi(start)
		b, step := a, 1
		if stepSet {
			step, _ = strconv.Atoi(s)
			b = max
		}
		if ranged {
			b, _ = strconv.Atoi(end)
		}
		for i := a; i <= b; i += step {
			bits |= 1 << i
		}
	}
	return bits
}

func Parse(expr, zone string) (*Cron, error) {
	if len(expr) > 1024 {
		return nil, validationError("schedule", "invalid_cron", "cron too long")
	}
	f, err := parse(expr)
	if err != nil {
		return nil, err
	}
	loc, err := time.LoadLocation(zone)
	if err != nil || zone == "" || zone == "Local" {
		return nil, validationError("schedule.timezone", "invalid_timezone", "请选择有效的 IANA 时区")
	}
	c := &Cron{Zone: loc, minute: numeric(f.minute, 59), hour: numeric(f.hour, 23), dom: numeric(f.dom, 31), month: numeric(f.month, 12), either: f.useOr}
	for i, label := range canonicalDOWNames {
		if f.dow == "*" || strings.Contains(f.dow, label) {
			c.dow |= 1 << ((i + 1) % 7)
		}
	}
	return c, nil
}

func (c *Cron) Next(t time.Time) time.Time {
	return c.find(t.Truncate(time.Minute).Add(time.Minute), 1)
}

func (c *Cron) AtOrBefore(t time.Time) time.Time { return c.find(t.Truncate(time.Minute), -1) }
func (c *Cron) find(t time.Time, direction int) time.Time {
	// Walk actual instants. Skip missing wall times and ignore a repeated
	// minute after the zone offset decreases. Eight years covers leap gaps.
	t = t.In(c.Zone)
	for left := 8 * 366 * 1440; left > 0; {
		day, week := c.dom&(1<<t.Day()) != 0, c.dow&(1<<t.Weekday()) != 0
		step := 1
		if c.month&(1<<t.Month()) == 0 || c.hour&(1<<t.Hour()) == 0 || !(day && week || c.either && (day || week)) {
			step = 60 - t.Minute()
			if direction < 0 {
				step = t.Minute() + 1
			}
			begin, end := t.ZoneBounds()
			if direction > 0 && !end.IsZero() {
				step = min(step, max(1, int(end.Sub(t)/time.Minute)))
			}
			if direction < 0 && !begin.IsZero() {
				step = min(step, int(t.Sub(begin)/time.Minute)+1)
			}
		} else if c.minute&(1<<t.Minute()) != 0 && firstOccurrence(t) {
			return t
		}
		left -= step
		t = t.Add(time.Duration(step*direction) * time.Minute)
	}
	return time.Time{}
}

func firstOccurrence(t time.Time) bool {
	begin, _ := t.ZoneBounds()
	if begin.IsZero() || t.Sub(begin) >= 24*time.Hour {
		return true
	}
	_, current := t.Zone()
	_, previous := begin.Add(-time.Second).Zone()
	return t.Sub(begin) >= time.Duration(previous-current)*time.Second
}
