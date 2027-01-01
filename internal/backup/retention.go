package backup

import (
	"context"
	"slices"
	"strings"
	"time"
)

// Input is ordered by actual collection time, newest first, and then by ID.
// Selection happens once per source, regardless of its number of objects.
func retainedRecords(rows []*Record, policy Retention, now time.Time) map[string]string {
	keep := map[string]string{}
	if len(rows) == 0 {
		return keep
	}
	if policy.Mode == "" {
		policy = Retention{Mode: "count", Count: 7}
	}
	keep[rows[0].ID] = "latest"
	dates := map[string]bool{}
	day := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, now.Location())
	month := time.Date(day.Year(), day.Month(), 1, 0, 0, 0, 0, now.Location())
	for n, r := range rows {
		if r.DataAt == nil {
			keep[r.ID] = "missing_data_time"
			continue
		}
		local := r.DataAt.In(now.Location())
		date := time.Date(local.Year(), local.Month(), local.Day(), 0, 0, 0, 0, now.Location())
		key := date.Format(time.DateOnly)
		switch policy.Mode {
		case "count":
			if n > 0 && n < policy.Count {
				keep[r.ID] = "count"
			}
		case "duration":
			if n > 0 && !r.DataAt.Before(now.AddDate(0, 0, -policy.Days)) {
				keep[r.ID] = "duration"
			}
		case "calendar":
			if dates[key] {
				continue
			}
			dates[key] = true
			if n == 0 {
				continue
			}
			switch {
			case !date.Before(day.AddDate(0, 0, -6)):
				keep[r.ID] = "daily"
			case local.Day() == 15 && !date.Before(month.AddDate(0, -5, 0)):
				keep[r.ID] = "monthly"
			case (local.Day()-1)%7 == 0:
				if !date.Before(month) {
					keep[r.ID] = "weekly"
				} else if !date.Before(month.AddDate(0, -1, 0)) {
					replacement := month.AddDate(0, 0, local.Day()-1)
					if replacement.Month() != month.Month() || !dates[replacement.Format(time.DateOnly)] {
						keep[r.ID] = "previous_month"
					}
				}
			}
		}
	}
	return keep
}

type RetentionDecision struct {
	Object    Object `json:"object"`
	Reason    string `json:"reason"`
	Candidate bool   `json:"candidate"`
}

type CleanupScope struct {
	PlanID           string `json:"plan_id"`
	Revision         int    `json:"revision"`
	batchID          string
	Timezone         string              `json:"timezone"`
	Decisions        []RetentionDecision `json:"decisions"`
	ReclaimableBytes int64               `json:"reclaimable_bytes"`
}

func (l *Library) retentionScope(ctx context.Context, plan, zone string, byWorkload map[string]Retention, rules []Rule) (CleanupScope, error) {
	scope := CleanupScope{PlanID: plan, Timezone: zone, Decisions: []RetentionDecision{}}
	if err := l.Ready(); err != nil {
		return scope, err
	}
	if plan == "" {
		return scope, invalidLibrary("plan_id")
	}
	location, err := time.LoadLocation(zone)
	if err != nil {
		return scope, invalidLibrary("timezone")
	}
	now := time.Now().In(location)
	ids, err := l.libraryIDs(ctx, "SELECT id FROM workload_backups WHERE plan_id=? AND source_kind='workload' AND status!='deleted' ORDER BY data_at DESC,id DESC", plan)
	if err != nil {
		return scope, err
	}
	ruleByID := map[string]Rule{}
	for _, rule := range rules {
		ruleByID[rule.ID] = rule
	}
	grouped := map[string][]*Record{}
	objects := map[string]Object{}
	keep := map[string]string{}
	refer := map[string]bool{}
	bad := map[string]bool{}
	refs, err := l.libraryIDs(ctx, `SELECT backup_id FROM backup_refs UNION SELECT object_id FROM backup_refs
	UNION SELECT b.id FROM workload_backups b JOIN backup_claims c ON b.attempt_id=c.operation_id
	UNION SELECT b.id FROM workload_backups b JOIN backup_batches x ON b.batch_id=x.id WHERE x.status IN ('queued','running','needs_review')`)
	if err != nil {
		return scope, err
	}
	for _, id := range refs {
		if id != "" {
			refer[id] = true
		}
	}
	for _, id := range ids {
		r, e := l.Record(ctx, id)
		if e != nil {
			return scope, e
		}
		grouped[r.WorkloadID] = append(grouped[r.WorkloadID], r)
		if r.Status != "available" || len(r.Objects) == 0 || r.DataAt == nil {
			bad[r.WorkloadID] = true
		}
		for _, o := range r.Objects {
			if o.RecoveryPoint != "" {
				continue
			}
			objects[o.ID] = o
			if o.Status != "available" {
				bad[r.WorkloadID] = true
			}
			switch {
			case r.Protected:
				keep[o.ID] = "backup_protected"
			case refer[id] || refer[o.ID]:
				keep[o.ID] = "backup_in_use"
			case o.Kind != "original" && ruleByID[o.RuleID].ID == "":
				keep[o.ID] = "rule_removed"
			}
		}
	}
	for work, rows := range grouped {
		policy, active := byWorkload[work]
		if !active || bad[work] {
			for _, r := range rows {
				for _, o := range r.Objects {
					if !active {
						keep[o.ID] = "member_removed"
					} else {
						keep[o.ID] = "source_unverified"
					}
				}
			}
			continue
		}
		slices.SortFunc(rows, func(a, b *Record) int {
			if cmp := b.DataAt.Compare(*a.DataAt); cmp != 0 {
				return cmp
			}
			return strings.Compare(b.ID, a.ID)
		})
		selected := retainedRecords(rows, policy, now)
		archiveKeep := map[string]map[string]string{}
		for _, rule := range rules {
			var matches []*Record
			for _, r := range rows {
				if slices.ContainsFunc(r.Objects, func(o Object) bool { return o.RuleID == rule.ID }) {
					matches = append(matches, r)
				}
			}
			archiveKeep[rule.ID] = retainedRecords(matches, rule.Retention, now)
		}
		for _, r := range rows {
			var original string
			var archived []Object
			for _, o := range r.Objects {
				if o.Kind == "original" {
					original = o.ID
					continue
				}
				if key := archiveKeep[o.RuleID][r.ID]; key != "" && keep[o.ID] == "" {
					keep[o.ID] = "rule_" + key
				}
				if o.Kind == "archive" {
					archived = append(archived, o)
				}
				if o.Kind == "copy" && !slices.Contains(ruleByID[o.RuleID].DestinationIDs, o.DestinationID) {
					keep[o.ID] = "destination_removed"
				}
			}
			key := selected[r.ID]
			if key == "" {
				continue
			}
			// A retained backup may lose an old original only when a complete,
			// readable archive survives this same cleanup.
			if key == "latest" || len(archived) == 0 {
				if original != "" && keep[original] == "" {
					keep[original] = key
				}
			}
			if len(archived) > 0 && original == "" && !slices.ContainsFunc(archived, func(o Object) bool { return keep[o.ID] != "" }) {
				keep[archived[0].ID] = key
			}
			if original != "" && !slices.ContainsFunc(archived, func(o Object) bool { return keep[o.ID] != "" }) && keep[original] == "" {
				keep[original] = key
			}
		}
	}
	for _, o := range objects {
		reason := keep[o.ID]
		item := RetentionDecision{Object: o, Reason: reason, Candidate: reason == ""}
		if item.Candidate {
			scope.ReclaimableBytes += o.SizeBytes
			item.Reason = "expired"
			if o.Kind == "original" {
				for _, other := range objects {
					if other.Kind == "archive" && keep[other.ID] != "" && slices.Contains(other.BackupIDs, o.BackupIDs[0]) {
						item.Reason = "archived"
						break
					}
				}
			}
		}
		scope.Decisions = append(scope.Decisions, item)
	}
	slices.SortFunc(scope.Decisions, func(a, b RetentionDecision) int { return strings.Compare(a.Object.ID, b.Object.ID) })
	return scope, nil
}

func (l *Library) CleanupBatch(ctx context.Context, b Batch, zone string, byWorkload map[string]Retention, rules []Rule) error {
	if err := l.ensureActiveV2(ctx); err != nil {
		return err
	}
	if b.Revision <= 0 || b.ID == "" || b.PlanID == "" || b.Cancelled {
		return conflictLibrary("preview_stale")
	}
	scope, err := l.retentionScope(ctx, b.PlanID, zone, byWorkload, rules)
	if err != nil {
		return err
	}
	scope.Revision, scope.batchID = b.Revision, b.ID
	return l.executeCleanup(ctx, scope, byWorkload, rules)
}

func (l *Library) executeCleanup(ctx context.Context, scope CleanupScope, policy map[string]Retention, rules []Rule) error {
	approved := map[string]bool{}
	for _, d := range scope.Decisions {
		if d.Candidate {
			approved[d.Object.ID] = true
		}
	}
	if len(approved) == 0 {
		return nil
	}
	// A missing disk, a corrupt archive or a damaged last backup blocks the
	// entire sweep. Never infer successful replication from its old index row.
	for _, d := range scope.Decisions {
		if d.Reason == "member_removed" || d.Reason == "rule_removed" {
			continue
		}
		if _, err := l.verifyObject(ctx, d.Object, "", ""); err != nil {
			return err
		}
	}
	for _, d := range scope.Decisions {
		if !approved[d.Object.ID] {
			continue
		}
		if scope.Revision != 0 {
			var rev int
			if err := l.db.QueryRowContext(ctx, "SELECT revision FROM backup_plans WHERE id=? AND deleted_at IS NULL", scope.PlanID).Scan(&rev); err != nil || rev != scope.Revision {
				return conflictLibrary("preview_stale")
			}
		}
		current, err := l.retentionScope(ctx, scope.PlanID, scope.Timezone, policy, rules)
		if err != nil {
			return err
		}
		safe := false
		for _, item := range current.Decisions {
			if item.Object.ID == d.Object.ID && item.Candidate && item.Object.Digest == d.Object.Digest {
				safe = true
			}
			if !item.Candidate && item.Object.Kind != "original" && slices.ContainsFunc(item.Object.BackupIDs, func(id string) bool { return slices.Contains(d.Object.BackupIDs, id) }) {
				if _, err = l.verifyObject(ctx, item.Object, "", ""); err != nil {
					return err
				}
			}
		}
		if safe {
			if err = l.deleteChecked(ctx, d.Object, &scope); err != nil {
				return err
			}
		}
	}
	return nil
}

func (l *Library) planCleanupScope(ctx context.Context, id string) (CleanupScope, map[string]Retention, []Rule, error) {
	var revision int
	if err := l.db.QueryRowContext(ctx, "SELECT revision FROM backup_plans WHERE id=? AND deleted_at IS NULL", id).Scan(&revision); err != nil {
		return CleanupScope{}, nil, nil, planRead(err)
	}
	zone, policies, rules, err := LoadRetention(ctx, l.db, id)
	if err != nil {
		return CleanupScope{}, nil, nil, err
	}
	scope, err := l.retentionScope(ctx, id, zone, policies, rules)
	if err == nil {
		err = l.db.QueryRowContext(ctx, "SELECT revision FROM backup_plans WHERE id=? AND deleted_at IS NULL", id).Scan(&scope.Revision)
		if err == nil && (revision <= 0 || scope.Revision != revision) {
			err = conflictLibrary("preview_stale")
		}
	}
	return scope, policies, rules, err
}

func (l *Library) PreviewCleanup(ctx context.Context, id string) (map[string]any, error) {
	scope, _, _, err := l.planCleanupScope(ctx, id)
	if err != nil && scope.PlanID == "" {
		return nil, err
	}
	return Preview("cleanup", scope, previewIssues(err), nil), nil
}

func (l *Library) CleanupPlan(ctx context.Context, id string, revision int, token string) (string, error) {
	if err := l.ensureActiveV2(ctx); err != nil {
		return "", err
	}
	scope, policy, rules, err := l.planCleanupScope(ctx, id)
	if err != nil {
		return "", err
	}
	if revision != 0 && revision != scope.Revision {
		return "", libraryRevision(scope.Revision)
	}
	if err = Confirm("cleanup", scope, token); err != nil {
		return "", err
	}
	return l.StartOperation(ctx, "cleanup", id, func(ctx context.Context) (string, error) {
		if err := l.executeCleanup(ctx, scope, policy, rules); err != nil {
			return id, err
		}
		planWorkloads := make([]string, 0, len(policy))
		for wid := range policy {
			planWorkloads = append(planWorkloads, wid)
		}
		_, err := l.CleanupV4(ctx, V4RetentionOptions{
			PlanID:      id,
			WorkloadIDs: planWorkloads,
			Timezone:    scope.Timezone,
			ByWorkload:  policy,
			Now:         time.Now(),
		})
		return id, err
	})
}
