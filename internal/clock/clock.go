package clock

import (
	"time"
	_ "time/tzdata"
)

const shanghaiOffsetSeconds = 8 * 3600

var shanghaiLocation = loadShanghaiLocation()

func loadShanghaiLocation() *time.Location {
	loc, err := time.LoadLocation("Asia/Shanghai")
	if err != nil {
		return time.FixedZone("CST", shanghaiOffsetSeconds)
	}
	return loc
}

// Location returns the Asia/Shanghai timezone location (+08:00).
func Location() *time.Location {
	return shanghaiLocation
}

// Now returns the current time in Asia/Shanghai (+08:00).
func Now() time.Time {
	return time.Now().In(shanghaiLocation)
}

// FormatRFC3339 formats t in Asia/Shanghai (+08:00) using RFC 3339.
func FormatRFC3339(t time.Time) string {
	return t.In(shanghaiLocation).Format(time.RFC3339)
}
