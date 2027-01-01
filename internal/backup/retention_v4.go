package backup

import (
	"context"
	"slices"
	"strings"
	"time"
)

// V4CleanupResult summarizes a completed v4 retention pass.
type V4CleanupResult struct {
	IndependentDeleted int   `json:"independent_deleted"`
	PrimaryDeleted     int   `json:"primary_deleted"`
	ReclaimedBytes     int64 `json:"reclaimed_bytes"`
}

func (l *Library) activeReferences(ctx context.Context) (map[string]bool, error) {
	refer := map[string]bool{}
	refs, err := l.libraryIDs(ctx, `SELECT backup_id FROM backup_refs UNION SELECT object_id FROM backup_refs
	UNION SELECT b.id FROM workload_backups b JOIN backup_claims c ON b.attempt_id=c.operation_id
	UNION SELECT b.id FROM workload_backups b JOIN backup_batches x ON b.batch_id=x.id WHERE x.status IN ('queued','running','needs_review')`)
	if err != nil {
		return nil, err
	}
	for _, id := range refs {
		if id != "" {
			refer[id] = true
		}
	}
	return refer, nil
}

// IndependentRetentionScope computes which recovery_point_v4 objects on the
// independent disk may be removed while guaranteeing each workload retains its
// latest valid dual-disk-synced recovery point. It never touches other
// workloads or removes the last valid copy when a newer backup failed to sync.
func (l *Library) IndependentRetentionScope(ctx context.Context) (CleanupScope, error) {
	scope := CleanupScope{Decisions: []RetentionDecision{}}
	if !l.DualDisk() {
		return scope, nil
	}
	if err := l.Ready(); err != nil {
		return scope, err
	}
	if err := l.IndependentReady(); err != nil {
		return scope, err
	}
	refer, err := l.activeReferences(ctx)
	if err != nil {
		return scope, err
	}
	ids, err := l.libraryIDs(ctx, `SELECT DISTINCT b.id FROM workload_backups b
		JOIN backup_object_members m ON m.backup_id=b.id
		JOIN backup_objects o ON o.id=m.object_id
		WHERE b.status!='deleted' AND o.status!='deleted' AND o.storage_tier='independent' AND o.recovery_point!=''
		ORDER BY b.data_at DESC, b.id DESC`)
	if err != nil {
		return scope, err
	}
	grouped := map[string][]*Record{}
	for _, id := range ids {
		r, e := l.Record(ctx, id)
		if e != nil {
			return scope, e
		}
		key := r.WorkloadID
		if key == "" {
			key = r.ID
		}
		grouped[key] = append(grouped[key], r)
	}
	for _, rows := range grouped {
		slices.SortFunc(rows, func(a, b *Record) int {
			if a.DataAt == nil && b.DataAt == nil {
				return strings.Compare(b.ID, a.ID)
			}
			if a.DataAt == nil {
				return -1
			}
			if b.DataAt == nil {
				return 1
			}
			if cmp := b.DataAt.Compare(*a.DataAt); cmp != 0 {
				return cmp
			}
			return strings.Compare(b.ID, a.ID)
		})
		// Identify the newest fully dual-synced valid recovery point.
		latestSyncedID := ""
		for _, r := range rows {
			if isDualSyncedRecord(r) {
				latestSyncedID = r.ID
				break
			}
		}
		for _, r := range rows {
			for _, o := range r.Objects {
				if o.StorageTier != "independent" || o.RecoveryPoint == "" || o.Status != "available" {
					continue
				}
				reason := ""
				switch {
				case latestSyncedID == "":
					reason = "no_synced_replacement"
				case r.ID == latestSyncedID:
					reason = "latest_independent"
				case r.Protected:
					reason = "backup_protected"
				case refer[r.ID] || refer[o.ID]:
					reason = "backup_in_use"
				case !isDualSyncedRecord(r):
					reason = "primary_copy_pending"
				}
				decision := RetentionDecision{Object: o, Reason: reason, Candidate: reason == ""}
				if decision.Candidate {
					decision.Reason = "independent_superseded"
					scope.ReclaimableBytes += o.SizeBytes
				}
				scope.Decisions = append(scope.Decisions, decision)
			}
		}
	}
	slices.SortFunc(scope.Decisions, func(a, b RetentionDecision) int { return strings.Compare(a.Object.ID, b.Object.ID) })
	return scope, nil
}

func isDualSyncedRecord(r *Record) bool {
	if r == nil || r.Status != "available" || r.DualSyncStatus != "synced" {
		return false
	}
	var indDigest, priDigest string
	for _, o := range r.Objects {
		if o.Status != "available" || o.RecoveryPoint == "" {
			continue
		}
		if o.StorageTier == "independent" {
			indDigest = o.Digest
		}
		if o.StorageTier == "primary" {
			priDigest = o.Digest
		}
	}
	return indDigest != "" && priDigest != "" && indDigest == priDigest
}

// PrimaryV4RetentionScope computes expired recovery_point_v4 objects on the
// primary store per workload, respecting count/duration/calendar policies,
// per-workload overrides, protection flags, and active references.
func (l *Library) PrimaryV4RetentionScope(ctx context.Context, zone string, defaultPolicy Retention, byWorkload map[string]Retention, now time.Time) (CleanupScope, error) {
	scope := CleanupScope{Timezone: zone, Decisions: []RetentionDecision{}}
	if err := l.Ready(); err != nil {
		return scope, err
	}
	loc := time.UTC
	if zone != "" {
		parsed, err := time.LoadLocation(zone)
		if err != nil {
			return scope, invalidLibrary("timezone")
		}
		loc = parsed
	}
	if now.IsZero() {
		now = time.Now()
	}
	now = now.In(loc)
	if defaultPolicy.Mode == "" {
		defaultPolicy = Retention{Mode: "count", Count: 7}
	}
	refer, err := l.activeReferences(ctx)
	if err != nil {
		return scope, err
	}
	ids, err := l.libraryIDs(ctx, `SELECT DISTINCT b.id FROM workload_backups b
		JOIN backup_object_members m ON m.backup_id=b.id
		JOIN backup_objects o ON o.id=m.object_id
		WHERE b.status!='deleted' AND o.status!='deleted' AND o.storage_tier='primary' AND o.recovery_point!=''
		ORDER BY b.data_at DESC, b.id DESC`)
	if err != nil {
		return scope, err
	}
	grouped := map[string][]*Record{}
	for _, id := range ids {
		r, e := l.Record(ctx, id)
		if e != nil {
			return scope, e
		}
		key := r.WorkloadID
		if key == "" {
			key = r.ID
		}
		grouped[key] = append(grouped[key], r)
	}
	for work, rows := range grouped {
		slices.SortFunc(rows, func(a, b *Record) int {
			if a.DataAt == nil && b.DataAt == nil {
				return strings.Compare(b.ID, a.ID)
			}
			if a.DataAt == nil {
				return -1
			}
			if b.DataAt == nil {
				return 1
			}
			if cmp := b.DataAt.Compare(*a.DataAt); cmp != 0 {
				return cmp
			}
			return strings.Compare(b.ID, a.ID)
		})
		policy := defaultPolicy
		if override, ok := byWorkload[work]; ok && override.Mode != "" {
			policy = override
		}
		keepMap := retainedRecords(rows, policy, now)
		for _, r := range rows {
			for _, o := range r.Objects {
				if o.StorageTier != "primary" || o.RecoveryPoint == "" || o.Status != "available" {
					continue
				}
				reason := keepMap[r.ID]
				switch {
				case r.Protected:
					reason = "backup_protected"
				case refer[r.ID] || refer[o.ID]:
					reason = "backup_in_use"
				case r.Status != "available":
					reason = "source_unverified"
				}
				decision := RetentionDecision{Object: o, Reason: reason, Candidate: reason == ""}
				if decision.Candidate {
					decision.Reason = "expired"
					scope.ReclaimableBytes += o.SizeBytes
				}
				scope.Decisions = append(scope.Decisions, decision)
			}
		}
	}
	slices.SortFunc(scope.Decisions, func(a, b RetentionDecision) int { return strings.Compare(a.Object.ID, b.Object.ID) })
	return scope, nil
}

// CleanupV4 runs independent-disk cleanup (when in dual-disk mode) followed by
// primary-store v4 history retention. It is safe to repeat and preserves any
// protected, referenced, or unsynced recovery points.
func (l *Library) CleanupV4(ctx context.Context, zone string, defaultPolicy Retention, byWorkload map[string]Retention, now time.Time) (V4CleanupResult, error) {
	var res V4CleanupResult
	if err := l.ensureActiveV2(ctx); err != nil {
		return res, err
	}
	if l.DualDisk() {
		indScope, err := l.IndependentRetentionScope(ctx)
		if err != nil {
			return res, err
		}
		for _, d := range indScope.Decisions {
			if !d.Candidate {
				continue
			}
			if err := l.deleteObject(ctx, d.Object); err != nil {
				return res, err
			}
			res.IndependentDeleted++
			res.ReclaimedBytes += d.Object.SizeBytes
		}
	}
	priScope, err := l.PrimaryV4RetentionScope(ctx, zone, defaultPolicy, byWorkload, now)
	if err != nil {
		return res, err
	}
	for _, d := range priScope.Decisions {
		if !d.Candidate {
			continue
		}
		if err := l.deleteObject(ctx, d.Object); err != nil {
			return res, err
		}
		res.PrimaryDeleted++
		res.ReclaimedBytes += d.Object.SizeBytes
	}
	return res, nil
}
