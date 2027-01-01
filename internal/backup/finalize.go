package backup

import (
	"context"
	"time"

	"github.com/google/uuid"
)

func (c *Controller) finish(ctx context.Context, id string) error {
	b, err := c.Batch(ctx, id)
	if err != nil {
		return err
	}
	if terminal(b.Status) {
		return nil
	}
	ctx = observeBatch(ctx, c.db, id)
	ids := map[string]string{}
	for _, i := range b.Items {
		if i.Status == "succeeded" {
			ids[i.MemberID] = i.BackupID
		}
	}
	all := len(ids) == len(b.Items)
	b.Archives = []ArchiveResult{}
	b.Cleanup = "skipped"
	v4Members := map[string]bool{}
	if !b.Cancelled {
		// Record v4 member archives directly produced during streaming ingest.
		for _, item := range b.Items {
			if item.BackupID == "" {
				continue
			}
			rec, recErr := c.lib.Record(ctx, item.BackupID)
			if recErr != nil || rec.RecoveryPoint == "" {
				continue
			}
			v4Members[item.MemberID] = true
			var indObj, priObj *Object
			for idx := range rec.Objects {
				o := &rec.Objects[idx]
				if o.RecoveryPoint == "" || o.Status != "available" {
					continue
				}
				switch o.StorageTier {
				case "independent":
					indObj = o
				case "primary":
					priObj = o
				}
			}
			ar := ArchiveResult{
				RuleID: "v4:" + item.MemberID,
				Status: "succeeded",
				Copies: []CopyResult{},
			}
			if indObj != nil {
				ar.ObjectID = indObj.ID
				cr := CopyResult{ID: "primary", Status: "succeeded"}
				if priObj != nil && rec.DualSyncStatus == "synced" {
					cr.ObjectID = priObj.ID
				} else {
					cr.Status = "failed"
					cr.Reason = rec.DualSyncStatus
					if cr.Reason == "" {
						cr.Reason = "copy_failed"
					}
					all = false
				}
				ar.Copies = append(ar.Copies, cr)
			} else if priObj != nil {
				ar.ObjectID = priObj.ID
				if rec.StorageMode == "dual" && rec.DualSyncStatus != "synced" {
					ar.Status = "failed"
					ar.Reason = rec.DualSyncStatus
					all = false
				}
			}
			b.Archives = append(b.Archives, ar)
		}
		for _, rule := range b.Snapshot.Rules {
			allV4 := len(rule.MemberIDs) > 0
			for _, key := range rule.MemberIDs {
				if !v4Members[key] {
					allV4 = false
					break
				}
			}
			if allV4 {
				if len(rule.DestinationIDs) == 0 {
					continue
				}
				b.Archives = append(b.Archives, ArchiveResult{
					RuleID: rule.ID,
					Status: "skipped",
					Reason: "superseded_by_v4",
					Copies: []CopyResult{},
				})
				continue
			}
			result := ArchiveResult{RuleID: rule.ID, Status: "skipped", Copies: []CopyResult{}}
			ruleCtx := scopeProgress(ctx, rule.ID, "")
			ReportProgress(ruleCtx, ProgressObservation{Phase: "archive_precheck", Status: "running"})
			members := map[string]string{}
			for _, key := range rule.MemberIDs {
				if ids[key] != "" {
					members[key] = ids[key]
				}
			}
			if len(members) != len(rule.MemberIDs) {
				result.Reason = "missing_member"
				all = false
			} else {
				obj, e := c.lib.Archive(ruleCtx, b.PlanID, b.ID, rule, members)
				if e != nil {
					result.Status = "failed"
					result.Reason = libraryReason(e)
					all = false
				} else {
					result.Status = "succeeded"
					result.ObjectID = obj.ID
					ReportProgress(ruleCtx, ProgressObservation{Phase: "archive_done", Status: "succeeded"})
					for _, dest := range rule.DestinationIDs {
						copyResult := CopyResult{ID: dest, Status: "succeeded"}
						copyCtx := scopeProgress(ctx, rule.ID, dest)
						replica, e := c.copyWithRetry(copyCtx, b, obj.ID, dest)
						if e != nil {
							copyResult.Status = "failed"
							copyResult.Reason = libraryReason(e)
							all = false
						} else {
							copyResult.ObjectID = replica.ID
						}
						ReportProgress(copyCtx, ProgressObservation{Phase: "copy_done", Status: copyResult.Status, Reason: copyResult.Reason})
						result.Copies = append(result.Copies, copyResult)
					}
				}
			}
			if result.Status != "succeeded" {
				ReportProgress(ruleCtx, ProgressObservation{Phase: "archive_done", Status: result.Status, Reason: result.Reason})
			}
			b.Archives = append(b.Archives, result)
		}
	}
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if err = c.db.QueryRowContext(ctx, "SELECT cancelled FROM backup_batches WHERE id=?", id).Scan(&b.Cancelled); err != nil {
		return err
	}
	switch {
	case b.Cancelled:
		b.Status = "cancelled"
	case all:
		b.Status = "succeeded"
	case len(ids) > 0:
		b.Status = "partial"
	default:
		b.Status = "failed"
	}
	if b.Status == "succeeded" && b.PlanID != "" && b.Origin == "" {
		// Never let an old snapshot silently expand the current cleanup scope.
		latest, err := loadPlan(ctx, c.db, b.PlanID)
		if err == nil && latest.Revision == b.Revision {
			zone, retention, rules, err := LoadRetention(ctx, c.db, b.PlanID)
			if err == nil && planHash(rules) == planHash(b.Snapshot.Rules) {
				ReportProgress(ctx, ProgressObservation{Phase: "retention", Status: "running"})
				cleanupStart := time.Now()
				err = c.lib.CleanupBatch(ctx, b, zone, retention, rules)
				if err == nil {
					planWorkloads := make([]string, 0, len(retention))
					for wid := range retention {
						planWorkloads = append(planWorkloads, wid)
					}
					_, err = c.lib.CleanupV4(ctx, V4RetentionOptions{
						PlanID:      b.PlanID,
						WorkloadIDs: planWorkloads,
						Timezone:    zone,
						ByWorkload:  retention,
						Now:         c.now(),
					})
				}
				if b.StageMetrics == nil {
					b.StageMetrics = map[string]any{}
				}
				b.StageMetrics["cleanup_ms"] = time.Since(cleanupStart).Milliseconds()
				b.Cleanup = "succeeded"
			}
			if err != nil {
				b.Cleanup = "failed"
			}
		}
	} else if b.Status == "succeeded" && b.PlanID == "" && c.lib.DualDisk() {
		// Manual backups in dual-disk mode prune only superseded independent
		// copies for the succeeded workload without deleting primary history.
		ReportProgress(ctx, ProgressObservation{Phase: "retention", Status: "running"})
		cleanupStart := time.Now()
		var succeededWorkloads []string
		for _, item := range b.Items {
			if item.Status == "succeeded" && item.WorkloadID != "" {
				succeededWorkloads = append(succeededWorkloads, item.WorkloadID)
			}
		}
		if len(succeededWorkloads) == 0 {
			b.Cleanup = "succeeded"
		} else if indScope, err := c.lib.IndependentRetentionScope(ctx, succeededWorkloads...); err == nil {
			for _, d := range indScope.Decisions {
				if d.Candidate {
					_ = c.lib.deleteObject(ctx, d.Object)
				}
			}
			b.Cleanup = "succeeded"
		} else {
			b.Cleanup = "failed"
		}
		if b.StageMetrics == nil {
			b.StageMetrics = map[string]any{}
		}
		b.StageMetrics["cleanup_ms"] = time.Since(cleanupStart).Milliseconds()
	}
	ReportProgress(ctx, ProgressObservation{Phase: "finalizing"})
	stamp := at(c.now())
	tx, err := c.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	metricsJSON := "{}"
	if len(b.StageMetrics) > 0 {
		metricsJSON = jsonText(b.StageMetrics)
	}
	storageMode := "single"
	if c.lib.DualDisk() {
		storageMode = "dual"
	}
	res, err := tx.ExecContext(ctx, `UPDATE backup_batches SET status=?,summary_json=?,finished_at=?,stage_metrics_json=?,storage_mode=? WHERE id=? AND cancelled=? AND status='running'`, b.Status, jsonText(b.Results), stamp, metricsJSON, storageMode, id, b.Cancelled)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return nil
	}
	event := uuid.NewString()
	if _, err = tx.ExecContext(ctx, "DELETE FROM backup_refs WHERE holder_kind='retry' AND holder_id=?", id); err != nil {
		return err
	}
	body := jsonText(map[string]any{"event_id": event, "time": stamp, "plan_id": b.PlanID, "batch_id": b.ID, "counts": b.Counts, "stage": b.Status, "cleanup": b.Cleanup})
	for _, dest := range b.Snapshot.WebhookIDs {
		if _, err = tx.ExecContext(ctx, "INSERT INTO backup_notifications(event_id,destination_id,body,status) VALUES(?,?,?,'pending')", event, dest, body); err != nil {
			return err
		}
	}
	return tx.Commit()
}

func (c *Controller) copyWithRetry(ctx context.Context, b Batch, object, dest string) (*Object, error) {
	for n := 0; ; n++ {
		ReportProgress(ctx, ProgressObservation{Phase: "copy_retry", Status: "running"})
		o, err := c.lib.Copy(ctx, object, dest)
		if err == nil || n >= b.Snapshot.Retry.MaxRetries {
			return o, err
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(time.Duration(b.Snapshot.Retry.Interval) * time.Second):
		}
		var cancelled bool
		if e := c.db.QueryRowContext(ctx, "SELECT cancelled FROM backup_batches WHERE id=?", b.ID).Scan(&cancelled); e != nil || cancelled {
			return nil, err
		}
	}
}
