package certificate

import (
	"fmt"
	"sync"
	"time"

	"github.com/kongshan4219/stackpier/internal/clock"
	"github.com/kongshan4219/stackpier/internal/schedule"
)

const day = 24 * time.Hour

func renewAt(begin, end time.Time, days int) time.Time {
	lead := end.Sub(begin) / 3
	if days <= int(lead/day) {
		lead = time.Duration(days) * day
	}
	return end.Add(-lead)
}

func threshold(left time.Duration) int {
	for _, n := range []int{0, 1, 3, 7, 15} {
		if left <= time.Duration(n)*day {
			return n
		}
	}
	return -1
}

func retryAt(now time.Time, failures int, earliest time.Time) time.Time {
	next := now.Add([]time.Duration{time.Hour, 6 * time.Hour, 12 * time.Hour, day}[min(3, failures)])
	if next.Before(earliest) {
		return earliest.In(clock.Location())
	}
	return next
}

// Only the 1,440 canonical HH:mm values can enter the cache. Share the
// parsed Shanghai schedule across the dispatcher and certificate list.
var checkTimes sync.Map

func dailyCron(at string) (*schedule.Cron, error) {
	if cached, ok := checkTimes.Load(at); ok {
		return cached.(*schedule.Cron), nil
	}
	h, err := time.Parse("15:04", at)
	if err != nil || h.Format("15:04") != at {
		return nil, invalid("check_time")
	}
	cron, err := schedule.Parse(fmt.Sprintf("%d %d * * *", h.Minute(), h.Hour()), "Asia/Shanghai")
	if err != nil {
		return nil, err
	}
	cached, _ := checkTimes.LoadOrStore(at, cron)
	return cached.(*schedule.Cron), nil
}
