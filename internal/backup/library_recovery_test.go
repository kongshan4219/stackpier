package backup

import (
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
)

func TestLibraryRollbackRequiresPlanReapprovalAfterReconciliation(t *testing.T) {
	for _, mode := range []string{"stale_database", "persisted_review"} {
		t.Run(mode, func(t *testing.T) {
			c, r, p, clock := planFixture(t)
			ctx := t.Context()
			if _, err := c.manual(ctx, frozenPlan{Plan: p}, ""); err != nil {
				t.Fatal(err)
			}
			if _, err := c.db.Exec(`INSERT INTO backup_notifications(event_id,destination_id,body,status)
				VALUES('pending','hook','{}','pending'),('delivered','hook','{}','sent')`); err != nil {
				t.Fatal(err)
			}
			if _, err := sampleSave(ctx, c.lib, sampleSource("", uuid.NewString(), uuid.NewString()), "saved"); err != nil {
				t.Fatal(err)
			}
			if err := c.lib.Close(); err != nil {
				t.Fatal(err)
			}
			query := "UPDATE backup_stores SET status='needs_review' WHERE role='primary'"
			if mode == "stale_database" {
				query = "UPDATE backup_stores SET applied_sequence=0,applied_digest='' WHERE role='primary'"
			}
			if _, err := c.db.Exec(query); err != nil {
				t.Fatal(err)
			}
			l, err := OpenLibrary(ctx, c.db, c.cfg)
			if l == nil {
				t.Fatalf("OpenLibrary returned no diagnostic handle: %v", err)
			}
			defer l.Close()
			if err == nil || libraryReason(err) != "reconciliation_required" {
				t.Fatal(err)
			}
			c.lib = l
			check := func() {
				t.Helper()
				plan, err := c.Plan(ctx, p.ID)
				if err != nil || plan.Enabled || plan.Revision <= p.Revision || plan.Groups[0].Members[0].Approved != "" {
					t.Fatalf("old plan approval survived rollback, enabled=%t revision=%d err=%v", plan.Enabled, plan.Revision, err)
				}
				var active int
				if err = c.db.QueryRow("SELECT count(*) FROM backup_batches WHERE cancelled=0").Scan(&active); err != nil || active != 0 {
					t.Fatal(active, err)
				}
				var preserved int
				if err = c.db.QueryRow(`SELECT count(*) FROM backup_notifications WHERE
					(event_id='pending' AND status='failed' AND reason='platform_restored')
					OR (event_id='delivered' AND status='sent')`).Scan(&preserved); err != nil || preserved != 2 {
					t.Fatalf("notification history changed or can be replayed, preserved=%d err=%v", preserved, err)
				}
			}
			check()
			preview := l.PreviewReconcile(ctx)
			op, err := l.Reconcile(ctx, preview["confirm_token"].(string))
			if err != nil {
				t.Fatal(err)
			}
			if result := waitLibrary(t, l, op); result.Status != "succeeded" {
				t.Fatal(result)
			}
			*clock = clock.Add(48 * time.Hour)
			if err = c.due(ctx); err != nil || len(r.queued) != 0 {
				t.Fatal(err, r.queued)
			}
			check()
		})
	}
}

func TestLibraryRollbackReplaysProtectionClaimsAndDeletion(t *testing.T) {
	db, cfg := libraryFixture(t)
	ctx := t.Context()
	l, err := OpenLibrary(ctx, db, cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	source := sampleSource("", uuid.NewString(), uuid.NewString())
	r, err := sampleSave(ctx, l, source, "saved")
	if err != nil {
		t.Fatal(err)
	}
	if _, err = l.Protect(ctx, r.ID, 1, true, false); err != nil {
		t.Fatal(err)
	}
	doomed, err := sampleSave(ctx, l, sampleSource("", uuid.NewString(), uuid.NewString()), "removed")
	if err != nil {
		t.Fatal(err)
	}
	scope, err := l.PreviewDelete(ctx, doomed.ID)
	if err != nil {
		t.Fatal(err)
	}
	op, err := l.Delete(ctx, doomed.ID, 1, doomed.ID, scope["confirm_token"].(string))
	if err != nil {
		t.Fatal(err)
	}
	if got := waitLibrary(t, l, op); got.Status != "succeeded" {
		t.Fatal(got)
	}
	pending := uuid.NewString()
	if err = l.Journal(ctx, pending, "dispatched", source.WorkloadID, source.ServerID); err != nil {
		t.Fatal(err)
	}
	if err = l.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err = db.Exec(`DELETE FROM backup_object_members; DELETE FROM backup_objects; DELETE FROM workload_backups; DELETE FROM backup_events; UPDATE backup_stores SET applied_sequence=0,applied_digest=''`); err != nil {
		t.Fatal(err)
	}
	l, err = OpenLibrary(ctx, db, cfg)
	if l != nil {
		defer l.Close()
	}
	if err == nil || libraryReason(err) != "reconciliation_required" || l.Ready() == nil {
		t.Fatal("rollback did not freeze auto-cleanup", err)
	}
	if restored, e := l.Record(ctx, r.ID); e != nil || !restored.Protected {
		t.Fatalf("missing protection %+v %v", restored, e)
	}
	if restored, e := l.Record(ctx, doomed.ID); e != nil || restored.Status != "deleted" {
		t.Fatalf("deleted backup resurrected %+v %v", restored, e)
	}
	var holder string
	if e := db.QueryRow("SELECT operation_id FROM backup_claims WHERE workload_id=?", source.WorkloadID).Scan(&holder); e != nil || holder != pending {
		t.Fatal("missing export claim", e)
	}
	p := l.PreviewReconcile(ctx)
	op, err = l.Reconcile(ctx, p["confirm_token"].(string))
	if err != nil {
		t.Fatal(err)
	}
	if got := waitLibrary(t, l, op); got.Status != "succeeded" {
		t.Fatal(got)
	}
	readSample(t, l, r.ID, "saved")
}

func TestLibraryCrashBeforeDeletionIntentRestoresAdmission(t *testing.T) {
	db, cfg := libraryFixture(t)
	ctx := t.Context()
	l, err := OpenLibrary(ctx, db, cfg)
	if err != nil {
		t.Fatal(err)
	}
	r, err := sampleSave(ctx, l, sampleSource("", uuid.NewString(), uuid.NewString()), "original")
	if err != nil {
		t.Fatal(err)
	}
	if err = l.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err = db.Exec("UPDATE workload_backups SET status='deleting'; UPDATE backup_objects SET status='deleting'"); err != nil {
		t.Fatal(err)
	}
	l, err = OpenLibrary(ctx, db, cfg)
	if l != nil {
		defer l.Close()
	}
	if err != nil {
		t.Fatal(err)
	}
	readSample(t, l, r.ID, "original")
}

func TestLibraryRollbackWithPendingDeletionOfMissingBytes(t *testing.T) {
	db, cfg := libraryFixture(t)
	ctx := t.Context()
	l, err := OpenLibrary(ctx, db, cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	old, err := sampleSave(ctx, l, sampleSource("", uuid.NewString(), uuid.NewString()), "old")
	if err != nil {
		t.Fatal(err)
	}
	if err = l.deleteObject(ctx, old.Objects[0]); err != nil {
		t.Fatal(err)
	}
	if err = l.Close(); err != nil {
		t.Fatal(err)
	}
	// Power loss after the bytes have gone, before the completion record.
	// The restored platform DB predates the creation of this object.
	dir := filepath.Join(cfg.WorkloadBackupDir, "journal")
	files, err := os.ReadDir(dir)
	if err != nil || len(files) != 4 {
		t.Fatal(err)
	}
	if err = os.Remove(filepath.Join(dir, files[3].Name())); err != nil {
		t.Fatal(err)
	}
	if _, err = db.Exec(`DELETE FROM backup_object_members; DELETE FROM backup_objects;
		DELETE FROM workload_backups; DELETE FROM backup_events;
		UPDATE backup_stores SET applied_sequence=0,applied_digest=''`); err != nil {
		t.Fatal(err)
	}
	l, err = OpenLibrary(ctx, db, cfg)
	if l == nil {
		t.Fatalf("OpenLibrary returned no diagnostic handle: %v", err)
	}
	defer l.Close()
	if err == nil || libraryReason(err) != "reconciliation_required" {
		t.Fatal(err)
	}
	record, e := l.Record(ctx, old.ID)
	if e != nil || record.Status != "deleted" {
		t.Fatalf("lost deletion evidence %+v %v", record, e)
	}
	preview := l.PreviewReconcile(ctx)
	op, err := l.Reconcile(ctx, preview["confirm_token"].(string))
	if err != nil {
		t.Fatal(err)
	}
	if got := waitLibrary(t, l, op); got.Status != "succeeded" {
		t.Fatal(got)
	}
	if _, err = l.Open(ctx, old.ID); err == nil {
		t.Fatal("resurrected deleted bytes")
	}
}

func TestRollbackCannotConsumeRestoreFromJournalAlone(t *testing.T) {
	db, cfg := libraryFixture(t)
	ctx := t.Context()
	l, err := OpenLibrary(ctx, db, cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	op, work, server := uuid.NewString(), uuid.NewString(), uuid.NewString()
	if _, err = db.Exec(`INSERT INTO backup_restores(id,workload_id,backup_id,template_id,target_version,restore_profile_id,profile_json,manifest_digest,phase,binding_digest,created_at)
	VALUES(?,?,'backup','template',1,'mysql','{}','digest','bound','binding','now')`, op, work); err != nil {
		t.Fatal(err)
	}
	for _, stage := range []string{"write_intent", "publish_intent", "consumed"} {
		if err = l.Journal(ctx, op, stage, work, server); err != nil {
			t.Fatal(err)
		}
	}
	if err = l.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err = db.Exec("UPDATE backup_stores SET applied_sequence=0,applied_digest=''"); err != nil {
		t.Fatal(err)
	}
	l, err = OpenLibrary(ctx, db, cfg)
	if l != nil {
		defer l.Close()
	}
	if err == nil || libraryReason(err) != "reconciliation_required" {
		t.Fatal(err)
	}
	var phase string
	var claimed bool
	if err = db.QueryRow("SELECT phase,EXISTS(SELECT 1 FROM backup_claims WHERE operation_id=?) FROM backup_restores WHERE id=?", op, op).Scan(&phase, &claimed); err != nil {
		t.Fatal(err)
	}
	if !claimed || phase != "needs_review" {
		t.Fatal("restored old DB incorrectly trusted a consumption receipt without the deployment transaction", claimed, phase)
	}
}

func TestLibraryDisasterDoesNotLeakConfiguration(t *testing.T) {
	db, cfg := libraryFixture(t)
	ctx := t.Context()
	l, err := OpenLibrary(ctx, db, cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	source := sampleSource("", uuid.NewString(), uuid.NewString())
	source.ContentMode = "disaster"
	secret := `{"env_json":{"DB_PASSWORD":"TOP-SECRET"}}`
	deploy := []Entry{{Path: "config.json", Size: int64(len(secret)), SHA256: libraryDigest([]byte(secret)), Type: "file"}, {Path: "template/app", Size: 3, SHA256: libraryDigest([]byte("app")), Type: "file"}}
	r, err := l.Save(ctx, source, sampleData("business"), deploy, func(section string, i int, w io.Writer) error {
		payload := "business"
		if section == "deployment" {
			payload = []string{secret, "app"}[i]
		}
		_, err := io.WriteString(w, payload)
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{"manifest.json", "deployment/config.json"} {
		raw, e := os.ReadFile(filepath.Join(cfg.WorkloadBackupDir, r.Objects[0].Path, path))
		if e != nil || strings.Contains(string(raw), "TOP-SECRET") != (path == "deployment/config.json") {
			t.Fatal("secret isolation failed", path, e)
		}
	}
	for _, kind := range []string{"member", "package"} {
		in := DownloadInput{Scope: kind}
		preview, e := l.PreviewDownload(ctx, r.ID, in)
		if e != nil {
			t.Fatal(e)
		}
		in.Token = preview["confirm_token"].(string)
		var out strings.Builder
		if e = l.Download(ctx, r.ID, in, func(string, int64) io.Writer { return &out }); e != nil {
			t.Fatal(e)
		}
		if strings.Contains(out.String(), "TOP-SECRET") != (kind == "package") || !strings.Contains(out.String(), "business") {
			t.Fatal("download scope leak")
		}
		if e = l.Download(ctx, r.ID, in, func(string, int64) io.Writer { return failingOutput{} }); e == nil {
			t.Fatal("ignored client disconnect")
		}
		var count int
		if e = db.QueryRow("SELECT count(*) FROM backup_refs WHERE holder_kind='download'").Scan(&count); e != nil || count != 0 {
			t.Fatal("stale read references")
		}
	}
}

type failingOutput struct{}

func (failingOutput) Write([]byte) (int, error) { return 0, errors.New("client disconnected") }

func TestArchiveRotationChecksAllRequiredCopies(t *testing.T) {
	db, cfg := libraryFixture(t)
	ctx := t.Context()
	l, err := OpenLibrary(ctx, db, cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	plan, work := uuid.NewString(), uuid.NewString()
	rule := Rule{ID: uuid.NewString(), MemberIDs: []string{"a"}, Compression: "gzip", DestinationIDs: []string{"disk"}}
	var records []*Record
	var copies []*Object
	for i := 0; i < 2; i++ {
		batch := uuid.NewString()
		source := sampleSource(plan, batch, work)
		now := time.Now().UTC().AddDate(0, 0, i-2)
		source.DataAt = &now
		r, e := sampleSave(ctx, l, source, "SQL")
		if e != nil {
			t.Fatal(e)
		}
		archive, e := l.Archive(ctx, plan, batch, rule, map[string]string{"a": r.ID})
		if e != nil {
			t.Fatal(e)
		}
		copy, e := l.Copy(ctx, archive.ID, "disk")
		if e != nil {
			t.Fatal(e)
		}
		copies = append(copies, copy)
		records = append(records, r)
	}
	missing := filepath.Join(cfg.BackupDestinations[0].Path, copies[0].Path)
	if err = os.Rename(missing, missing+".offline"); err != nil {
		t.Fatal(err)
	}
	offline, e := l.PreviewDelete(ctx, records[0].ID)
	if e != nil || offline["confirm_token"] != nil {
		t.Fatal("deletion allowed an offline copy", e)
	}
	policies := map[string]Retention{work: {Mode: "count", Count: 2}}
	if err = l.Cleanup(ctx, plan, "UTC", policies, []Rule{rule}); err == nil {
		t.Fatal("ignored missing replica")
	}
	if r, e := l.Record(ctx, records[0].ID); e != nil || len(r.Objects) != 3 {
		t.Fatal("removed original before verification")
	}
	if err = os.Rename(missing+".offline", missing); err != nil {
		t.Fatal(err)
	}
	preview, e := l.PreviewDelete(ctx, records[0].ID)
	if e != nil || preview["confirm_token"] == nil {
		t.Fatal("valid replica blocked", e)
	}
	// A damaged last object must be detected before deleting the first one.
	dataFile := filepath.Join(missing, "payload.tar.gz")
	data, e := os.ReadFile(dataFile)
	if e != nil {
		t.Fatal(e)
	}
	if e = os.WriteFile(dataFile, []byte("corrupt"), 0600); e != nil {
		t.Fatal(e)
	}
	op, e := l.Delete(ctx, records[0].ID, 1, records[0].ID, preview["confirm_token"].(string))
	if e == nil && waitLibrary(t, l, op).Status == "succeeded" {
		t.Fatal("deleted with corrupt replica")
	}
	if r, e := l.Record(ctx, records[0].ID); e != nil || len(r.Objects) != 3 || l.Ready() != nil {
		t.Fatal("partially deleted before verifying all objects", e)
	}
	if e = os.WriteFile(dataFile, data, 0600); e != nil {
		t.Fatal(e)
	}
	if err = l.Cleanup(ctx, plan, "UTC", policies, []Rule{rule}); err != nil {
		t.Fatal(err)
	}
	if r, e := l.Record(ctx, records[0].ID); e != nil || len(r.Objects) != 2 {
		t.Fatal("did not release verified original", e)
	}
	readSample(t, l, records[0].ID, "SQL")
}
