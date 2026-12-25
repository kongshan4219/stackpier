package backup

import (
	"context"
	"database/sql"
	"encoding/json"
	"math"
	"sync"
	"time"

	"github.com/google/uuid"
)

// ProgressObservation is diagnostic only. A phase or counter never authorizes
// a state transition, removal, or retry. Nil counters represent unknown values.
type ProgressObservation struct {
	Phase         string    `json:"phase"`
	Generation    string    `json:"generation"`
	StartedAt     time.Time `json:"started_at"`
	ObservedAt    time.Time `json:"observed_at"`
	BytesDone     *int64    `json:"bytes_done,omitempty"`
	BytesTotal    *int64    `json:"bytes_total,omitempty"`
	EntriesDone   *int64    `json:"entries_done,omitempty"`
	EntriesTotal  *int64    `json:"entries_total,omitempty"`
	Rate          *float64  `json:"rate_bytes_per_sec,omitempty"`
	ETA           *int64    `json:"eta_sec,omitempty"`
	RuleID        string    `json:"rule_id,omitempty"`
	DestinationID string    `json:"destination_id,omitempty"`
	MemberID      string    `json:"member_id,omitempty"`
	MembersDone   *int64    `json:"members_done,omitempty"`
	MembersTotal  *int64    `json:"members_total,omitempty"`
	Status        string    `json:"status,omitempty"`
	Reason        string    `json:"reason,omitempty"`
}

func ptr64(n int64) *int64 { return &n }

type progressReporter struct {
	mu         sync.Mutex
	generation string
	now        func() time.Time
	last       ProgressObservation
	write      func(ProgressObservation)
}

func newProgressReporter(write func(ProgressObservation)) *progressReporter {
	return &progressReporter{generation: uuid.NewString(), now: time.Now, write: write}
}
func (r *progressReporter) observe(p ProgressObservation, force bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	now := r.now().UTC()
	prev := r.last
	same := p.Phase == prev.Phase && p.MemberID == prev.MemberID && p.RuleID == prev.RuleID && p.DestinationID == prev.DestinationID && p.Status == prev.Status
	reset := same && p.BytesDone != nil && prev.BytesDone != nil && *p.BytesDone < *prev.BytesDone
	if same && !reset && !force && now.Sub(prev.ObservedAt) < time.Second {
		return
	}
	p.Generation = r.generation
	p.StartedAt = now
	p.ObservedAt = now
	if same && !reset {
		p.StartedAt = prev.StartedAt
		if p.BytesDone != nil && prev.BytesDone != nil && now.After(prev.ObservedAt) {
			rate := float64(*p.BytesDone-*prev.BytesDone) / now.Sub(prev.ObservedAt).Seconds()
			if rate > 0 && !math.IsInf(rate, 0) && !math.IsNaN(rate) {
				p.Rate = &rate
				if p.BytesTotal != nil && *p.BytesTotal >= *p.BytesDone {
					eta := float64(*p.BytesTotal-*p.BytesDone) / rate
					if eta < float64(math.MaxInt64) {
						p.ETA = ptr64(int64(math.Ceil(eta)))
					}
				}
			}
		}
	}
	r.last = p
	r.write(p)
}

type progressContextKey struct{}
type progressSink func(ProgressObservation, bool)

func withProgress(ctx context.Context, sink progressSink) context.Context {
	return context.WithValue(ctx, progressContextKey{}, sink)
}
func ReportProgress(ctx context.Context, p ProgressObservation) { reportProgress(ctx, p, false) }
func reportProgress(ctx context.Context, p ProgressObservation, force bool) {
	if sink, ok := ctx.Value(progressContextKey{}).(progressSink); ok {
		sink(p, force)
	}
}

// ObserveAttempt binds writes to the admitted task, so a late callback from a
// prior reconciliation cannot modify the current attempt. Observations are best
// effort; the transaction that records business completion is independent.
func ObserveAttempt(ctx context.Context, db *sql.DB, attempt, task string) context.Context {
	r := newProgressReporter(func(p ProgressObservation) {
		raw, err := json.Marshal(p)
		if err != nil {
			return
		}
		_, _ = db.ExecContext(ctx, `UPDATE backup_attempts SET progress_json=?,
 bytes_done=CASE WHEN ?='fetching' THEN coalesce(?,bytes_done) ELSE bytes_done END
 WHERE id=? AND task_id=? AND stage NOT IN ('acknowledged','failed')`, string(raw), p.Phase, p.BytesDone, attempt, task)
	})
	return withProgress(ctx, r.observe)
}

// Batch progress retains only the last observation for each rule/destination.
// The coordinator serializes finalizers for a batch; all writes are synchronous.
func observeBatch(ctx context.Context, db *sql.DB, batch string) context.Context {
	var samples []ProgressObservation
	r := newProgressReporter(func(p ProgressObservation) {
		found := false
		for i := range samples {
			if samples[i].RuleID == p.RuleID && samples[i].DestinationID == p.DestinationID {
				if p.Status == "failed" {
					last := samples[i]
					last.Status, last.Reason, last.ObservedAt = p.Status, p.Reason, p.ObservedAt
					last.Rate, last.ETA = nil, nil
					p = last
				}
				samples[i] = p
				found = true
				break
			}
		}
		if !found {
			samples = append(samples, p)
		}
		raw, err := json.Marshal(samples)
		if err != nil {
			return
		}
		_, _ = db.ExecContext(ctx, "UPDATE backup_batches SET progress_json=? WHERE id=? AND status='running'", string(raw), batch)
	})
	return withProgress(ctx, r.observe)
}
func scopeProgress(ctx context.Context, rule, dest string) context.Context {
	return withProgress(ctx, func(p ProgressObservation, force bool) {
		p.RuleID = rule
		p.DestinationID = dest
		reportProgress(ctx, p, force)
	})
}

type progressWriter struct {
	dst     interface{ Write([]byte) (int, error) }
	onWrite func(int64)
}

func (w progressWriter) Write(p []byte) (int, error) {
	n, err := w.dst.Write(p)
	if n > 0 {
		w.onWrite(int64(n))
	}
	return n, err
}

type expectedProgressEntriesKey struct{}

func WithExpectedProgressEntries(ctx context.Context, n int64) context.Context {
	if n <= 0 {
		return ctx
	}
	return context.WithValue(ctx, expectedProgressEntriesKey{}, n)
}
func expectedProgressEntries(ctx context.Context) *int64 {
	n, ok := ctx.Value(expectedProgressEntriesKey{}).(int64)
	if !ok {
		return nil
	}
	return &n
}
