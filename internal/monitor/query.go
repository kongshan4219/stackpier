package monitor

import (
	"errors"
	"fmt"
	"math"
	"math/big"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/kongshan4219/stackpier/internal/apperr"
	"github.com/kongshan4219/stackpier/internal/clock"
)

const (
	defaultHistoryWindow = time.Hour
	minRFC3339Year       = 0
	maxRFC3339Year       = 9999
)

var errTimestampYearOutOfRange = errors.New("timestamp year out of RFC 3339 4-digit range (0000-9999)")

// HistoryQuery holds parsed and normalized query parameters for historical metric lookup.
// From and To are always normalized to Asia/Shanghai (+08:00) while preserving exact
// parsed precision; Step is 0 when downsampling is not requested.
type HistoryQuery struct {
	From time.Time
	To   time.Time
	Step time.Duration
}

// SQLiteBounds converts the exact closed interval [From, To] into second-precision
// Asia/Shanghai (+08:00) RFC 3339 strings suitable for querying collected_at.
// If From contains sub-second nanoseconds it is rounded up to the next whole second,
// and To is rounded down to the whole second. When the rounded interval becomes empty
// (from > to), ok is false and callers should return an empty list without error.
func (q HistoryQuery) SQLiteBounds() (fromRFC3339, toRFC3339 string, ok bool) {
	loc := clock.Location()
	fromCeil := ceilToSecond(q.From.In(loc))
	toFloor := floorToSecond(q.To.In(loc))
	if fromCeil.After(toFloor) {
		return "", "", false
	}
	return clock.FormatRFC3339(fromCeil), clock.FormatRFC3339(toFloor), true
}

// ParseHistoryParams parses optional RFC 3339 (or RFC 3339 Nano) from/to timestamps and
// an optional downsampling step duration.
//
// Defaults:
//   - empty toRaw defaults to now (in Asia/Shanghai);
//   - empty fromRaw defaults to to - 1h (so empty from/to defaults to [now-1h, now]);
//   - empty stepRaw yields Step == 0 (no downsampling).
//
// Validation errors return *apperr.AppError with HTTP 400 VALIDATION_ERROR.
func ParseHistoryParams(fromRaw, toRaw, stepRaw string, now time.Time) (HistoryQuery, error) {
	loc := clock.Location()
	if now.IsZero() {
		now = clock.Now()
	} else {
		now = now.In(loc)
	}

	fromTrimmed := strings.TrimSpace(fromRaw)
	toTrimmed := strings.TrimSpace(toRaw)
	stepTrimmed := strings.TrimSpace(stepRaw)

	var (
		from    time.Time
		to      time.Time
		hasFrom bool
		hasTo   bool
		err     error
	)

	if fromTrimmed != "" {
		from, err = parseRFC3339NanoShanghai(fromTrimmed)
		if err != nil {
			if errors.Is(err, errTimestampYearOutOfRange) {
				return HistoryQuery{}, validationError("from", "out_of_range", "from must have a 4-digit RFC 3339 year (0000-9999) in Asia/Shanghai (+08:00)")
			}
			return HistoryQuery{}, validationError("from", "invalid_format", "from must be a valid RFC 3339 timestamp")
		}
		hasFrom = true
	}

	if toTrimmed != "" {
		to, err = parseRFC3339NanoShanghai(toTrimmed)
		if err != nil {
			if errors.Is(err, errTimestampYearOutOfRange) {
				return HistoryQuery{}, validationError("to", "out_of_range", "to must have a 4-digit RFC 3339 year (0000-9999) in Asia/Shanghai (+08:00)")
			}
			return HistoryQuery{}, validationError("to", "invalid_format", "to must be a valid RFC 3339 timestamp")
		}
		hasTo = true
	}

	if !hasTo {
		to = now
	}
	if err := validateRFC3339Year(floorToSecond(to)); err != nil {
		return HistoryQuery{}, validationError("to", "out_of_range", "to must have a 4-digit RFC 3339 year (0000-9999) in Asia/Shanghai (+08:00)")
	}
	if !hasFrom {
		from = to.Add(-defaultHistoryWindow)
		if err := validateRFC3339Year(from); err != nil {
			if hasTo {
				return HistoryQuery{}, validationError("to", "out_of_range", "default query window from to-1h exceeds 4-digit RFC 3339 year (0000-9999) in Asia/Shanghai (+08:00)")
			}
			return HistoryQuery{}, validationError("from", "out_of_range", "from must have a 4-digit RFC 3339 year (0000-9999) in Asia/Shanghai (+08:00)")
		}
	}
	if err := validateRFC3339Year(ceilToSecond(from)); err != nil {
		field := "from"
		if !hasFrom && hasTo {
			field = "to"
		}
		return HistoryQuery{}, validationError(field, "out_of_range", field+" must have a 4-digit RFC 3339 year (0000-9999) in Asia/Shanghai (+08:00)")
	}

	if from.After(to) {
		return HistoryQuery{}, validationError("from", "from_after_to", "from must not be after to")
	}

	var step time.Duration
	if stepTrimmed != "" {
		parsedStep, err := time.ParseDuration(stepTrimmed)
		if err != nil {
			return HistoryQuery{}, validationError("step", "invalid_format", "step must be a valid Go duration such as '60s' or '5m'")
		}
		if parsedStep <= 0 {
			return HistoryQuery{}, validationError("step", "out_of_range", "step must be greater than 0")
		}
		if parsedStep%time.Second != 0 {
			return HistoryQuery{}, validationError("step", "invalid_granularity", "step must be a whole-second multiple")
		}
		step = parsedStep
	}

	return HistoryQuery{
		From: from,
		To:   to,
		Step: step,
	}, nil
}

// Downsample aggregates samples into deterministic fixed-width time buckets aligned on
// floor(unixSeconds / stepSeconds) and returns the bucketed series in ascending time order.
//
// Aggregation rules:
//   - step <= 0 (or < 1s): returns a cloned copy of samples without bucketing, with all Disks non-nil;
//   - CollectedAt: bucket start timestamp formatted in Asia/Shanghai (+08:00) RFC 3339;
//   - floating-point metrics: arithmetic mean rounded half-away-from-zero to 2 decimal places (round2);
//   - integer metrics (memory, disk, uptime): exact arithmetic mean rounded half-away-from-zero;
//   - Disks: deep copy of the chronologically latest sample's Disks in the bucket (always non-nil);
//   - ID/ServerID: carried from the chronologically latest sample in the bucket.
func Downsample(samples []MetricSample, step time.Duration) []MetricSample {
	if len(samples) == 0 {
		return make([]MetricSample, 0)
	}

	stepSec := int64(step / time.Second)
	if step <= 0 || stepSec <= 0 {
		out := make([]MetricSample, len(samples))
		for i, s := range samples {
			s.Disks = cloneDisks(s.Disks)
			out[i] = s
		}
		return out
	}

	type bucketAcc struct {
		count int64

		sumCPU    float64
		sumLoad1  float64
		sumLoad5  float64
		sumLoad15 float64
		sumNetRx  float64
		sumNetTx  float64

		memUsed   int64MeanAcc
		memTotal  int64MeanAcc
		diskUsed  int64MeanAcc
		diskTotal int64MeanAcc
		uptimeSec int64MeanAcc

		hasLast   bool
		lastTS    time.Time
		lastID    int64
		lastIndex int
		serverID  string
		lastDisks []DiskMount
	}

	buckets := make(map[int64]*bucketAcc)
	for idx, s := range samples {
		ts, err := parseRFC3339NanoShanghai(s.CollectedAt)
		if err != nil {
			continue
		}

		bucketKey := floorDiv(ts.Unix(), stepSec)
		acc, ok := buckets[bucketKey]
		if !ok {
			acc = &bucketAcc{}
			buckets[bucketKey] = acc
		}

		acc.count++
		acc.sumCPU += s.CPUPercent
		acc.sumLoad1 += s.Load1
		acc.sumLoad5 += s.Load5
		acc.sumLoad15 += s.Load15
		acc.sumNetRx += s.NetRxBytesPerSec
		acc.sumNetTx += s.NetTxBytesPerSec

		acc.memUsed.add(s.MemUsedBytes)
		acc.memTotal.add(s.MemTotalBytes)
		acc.diskUsed.add(s.DiskUsedBytes)
		acc.diskTotal.add(s.DiskTotalBytes)
		acc.uptimeSec.add(s.UptimeSec)

		isLater := !acc.hasLast ||
			ts.After(acc.lastTS) ||
			(ts.Equal(acc.lastTS) && (s.ID > acc.lastID || (s.ID == acc.lastID && idx > acc.lastIndex)))
		if isLater {
			acc.hasLast = true
			acc.lastTS = ts
			acc.lastID = s.ID
			acc.lastIndex = idx
			acc.serverID = s.ServerID
			acc.lastDisks = s.Disks
		}
	}

	keys := make([]int64, 0, len(buckets))
	for k := range buckets {
		keys = append(keys, k)
	}
	slices.Sort(keys)

	result := make([]MetricSample, 0, len(keys))
	for _, k := range keys {
		acc := buckets[k]
		cnt := float64(acc.count)
		bucketStart := time.Unix(k*stepSec, 0)

		result = append(result, MetricSample{
			ID:               acc.lastID,
			ServerID:         acc.serverID,
			CollectedAt:      clock.FormatRFC3339(bucketStart),
			CPUPercent:       round2(acc.sumCPU / cnt),
			Load1:            round2(acc.sumLoad1 / cnt),
			Load5:            round2(acc.sumLoad5 / cnt),
			Load15:           round2(acc.sumLoad15 / cnt),
			MemUsedBytes:     acc.memUsed.meanRounded(acc.count),
			MemTotalBytes:    acc.memTotal.meanRounded(acc.count),
			DiskUsedBytes:    acc.diskUsed.meanRounded(acc.count),
			DiskTotalBytes:   acc.diskTotal.meanRounded(acc.count),
			Disks:            cloneDisks(acc.lastDisks),
			NetRxBytesPerSec: round2(acc.sumNetRx / cnt),
			NetTxBytesPerSec: round2(acc.sumNetTx / cnt),
			UptimeSec:        acc.uptimeSec.meanRounded(acc.count),
		})
	}
	return result
}

func validateRFC3339Year(t time.Time) error {
	y := t.Year()
	if y < minRFC3339Year || y > maxRFC3339Year {
		return fmt.Errorf("%w: got year %d", errTimestampYearOutOfRange, y)
	}
	return nil
}

func parseRFC3339NanoShanghai(raw string) (time.Time, error) {
	t, err := time.Parse(time.RFC3339Nano, strings.TrimSpace(raw))
	if err != nil {
		return time.Time{}, err
	}
	shanghai := t.In(clock.Location())
	if err := validateRFC3339Year(shanghai); err != nil {
		return time.Time{}, err
	}
	return shanghai, nil
}

func ceilToSecond(t time.Time) time.Time {
	if t.Nanosecond() > 0 {
		return t.Truncate(time.Second).Add(time.Second)
	}
	return t
}

func floorToSecond(t time.Time) time.Time {
	return t.Truncate(time.Second)
}

func floorDiv(a, b int64) int64 {
	q := a / b
	r := a % b
	if r < 0 {
		q--
	}
	return q
}

func cloneDisks(src []DiskMount) []DiskMount {
	if len(src) == 0 {
		return make([]DiskMount, 0)
	}
	dst := make([]DiskMount, len(src))
	copy(dst, src)
	return dst
}

func validationError(field, reason, message string) *apperr.AppError {
	return apperr.New(
		http.StatusBadRequest,
		apperr.CodeValidationError,
		message,
		map[string]any{
			"field":  field,
			"reason": reason,
		},
	)
}

// int64MeanAcc accumulates int64 values without overflow (falling back to big.Int if needed)
// and computes the exact arithmetic mean rounded half-away-from-zero.
type int64MeanAcc struct {
	sum      int64
	overflow bool
	bigSum   *big.Int
}

func (a *int64MeanAcc) add(v int64) {
	if a.overflow {
		a.bigSum.Add(a.bigSum, big.NewInt(v))
		return
	}
	if (v > 0 && a.sum > math.MaxInt64-v) || (v < 0 && a.sum < math.MinInt64-v) {
		a.overflow = true
		a.bigSum = big.NewInt(a.sum)
		a.bigSum.Add(a.bigSum, big.NewInt(v))
		return
	}
	a.sum += v
}

func (a *int64MeanAcc) meanRounded(count int64) int64 {
	if count <= 0 {
		return 0
	}
	if !a.overflow {
		q := a.sum / count
		r := a.sum % count
		if r >= 0 {
			if r*2 >= count {
				q++
			}
		} else if (-r)*2 >= count {
			q--
		}
		return q
	}

	var q, r big.Int
	d := big.NewInt(count)
	q.QuoRem(a.bigSum, d, &r)
	absR2 := new(big.Int).Abs(&r)
	absR2.Lsh(absR2, 1)
	if absR2.Cmp(d) >= 0 {
		if a.bigSum.Sign() >= 0 {
			q.Add(&q, big.NewInt(1))
		} else {
			q.Sub(&q, big.NewInt(1))
		}
	}
	return q.Int64()
}
