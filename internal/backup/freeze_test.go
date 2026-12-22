package backup

import (
	"bytes"
	"database/sql"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/kongshan4219/stackpier/internal/apperr"
	"github.com/kongshan4219/stackpier/internal/config"
	"github.com/kongshan4219/stackpier/internal/store"
)

func seedLegacyFrozenFixture(t *testing.T) (*sql.DB, config.Config, *Library, string, string, []byte) {
	t.Helper()
	root := t.TempDir()
	dataDir := filepath.Join(root, "data")
	backupDir := filepath.Join(root, "workload-backups")
	if err := os.MkdirAll(dataDir, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(backupDir, 0700); err != nil {
		t.Fatal(err)
	}
	dbPath := filepath.Join(dataDir, "stackpier.db")
	db, err := store.Open(t.Context(), dbPath)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })

	cfg := config.Config{
		DataDir:           dataDir,
		DBPath:            dbPath,
		WorkloadBackupDir: backupDir,
		BackupLimits:      config.DefaultBackupLimits(),
	}

	// Build a real v1 primary store on disk with a published backup record.
	vol, err := inspectVolume(backupDir)
	if err != nil {
		t.Fatal(err)
	}
	storeID := uuid.NewString()
	idDoc := rootIdentity{
		ID:            storeID,
		Role:          "primary",
		DestinationID: "",
		FormatVersion: 1,
		Device:        vol.Device,
		MountPoint:    vol.Mount,
		Identity:      vol.Identity,
	}
	storeRaw, _ := json.Marshal(idDoc)
	if err = writePrivate(backupDir, "store.json", storeRaw); err != nil {
		t.Fatal(err)
	}
	if _, err = makePrivateDir(backupDir, "journal"); err != nil {
		t.Fatal(err)
	}
	if _, err = makePrivateDir(backupDir, ".staging"); err != nil {
		t.Fatal(err)
	}
	if err = cfg.MarkBackupUsed(storeID); err != nil {
		t.Fatal(err)
	}

	backupID := uuid.NewString()
	objectID := uuid.NewString()
	planID := uuid.NewString()
	batchID := uuid.NewString()
	workloadID := uuid.NewString()
	serverID := uuid.NewString()
	templateID := uuid.NewString()
	attemptID := uuid.NewString()
	now := time.Now().UTC()
	payloadBytes := []byte("LEGACY-SQL-DUMP-CONTENT-DO-NOT-DELETE")
	payloadSHA := libraryDigest(payloadBytes)
	relPath := "plans/" + planID + "/" + batchID + "/" + workloadID + "/" + backupID
	objDir, err := makePrivateDir(backupDir, relPath+"/payload")
	if err != nil {
		t.Fatal(err)
	}
	_ = objDir
	if err = writePrivate(backupDir, relPath+"/payload/all_databases.sql", payloadBytes); err != nil {
		t.Fatal(err)
	}

	rec := Record{
		ID:               backupID,
		AttemptID:        attemptID,
		SourceKind:       "workload",
		WorkloadID:       workloadID,
		ServerID:         serverID,
		TemplateID:       templateID,
		MethodID:         "full",
		FormatID:         "mysql-full-sql",
		PlanID:           planID,
		BatchID:          batchID,
		ContentMode:      "data",
		Status:           "available",
		Version:          1,
		DeployedRevision: 1,
		FormatVersion:    1,
		Revision:         1,
		SizeBytes:        int64(len(payloadBytes)),
		SourceVerified:   true,
		DataAt:           &now,
		SavedAt:          now,
		VerifiedAt:       &now,
	}
	m := manifest{
		FormatVersion: 1,
		StoreID:       storeID,
		Record:        rec,
		Entries:       []Entry{{Path: "all_databases.sql", Type: "file", SHA256: payloadSHA, Size: int64(len(payloadBytes))}},
	}
	mRaw, _ := json.Marshal(m)
	if err = writePrivate(backupDir, relPath+"/manifest.json", mRaw); err != nil {
		t.Fatal(err)
	}
	mDigest := libraryDigest(mRaw)
	rec.ManifestDigest = mDigest
	recRaw, _ := json.Marshal(rec)

	// Write a matching journal entry sequence 1 so replay validates.
	j := journalEntry{
		StoreID:     storeID,
		Sequence:    1,
		Previous:    "",
		OperationID: attemptID,
		Stage:       "published",
		CreatedAt:   now.Format(time.RFC3339Nano),
		Record:      &rec,
		Object: &Object{
			ID:        objectID,
			Kind:      "original",
			StoreID:   storeID,
			Status:    "available",
			Digest:    mDigest,
			SizeBytes: int64(len(payloadBytes)),
			BackupIDs: []string{backupID},
		},
		Path: relPath,
	}
	// Seed as a pre-existing v1 store and frozen_legacy DB state.
	j1 := j
	j1.Stage = "publish_intended"
	j1Raw, _ := json.Marshal(j1)
	if err = writePrivate(backupDir, "journal/"+j1.file(), j1Raw); err != nil {
		t.Fatal(err)
	}
	j2 := j
	j2.Sequence = 2
	j2.Previous = libraryDigest(j1Raw)
	j2Raw, _ := json.Marshal(j2)
	if err = writePrivate(backupDir, "journal/"+j2.file(), j2Raw); err != nil {
		t.Fatal(err)
	}

	if _, err = db.Exec(`INSERT INTO backup_stores(id,role,destination_id,root,device,mount_point,format_version,applied_sequence,applied_digest,status)
		VALUES(?,'primary','',?,?,?,1,2,?,'ready')`, storeID, backupDir, vol.Device, vol.Mount, libraryDigest(j2Raw)); err != nil {
		t.Fatal(err)
	}
	if _, err = db.Exec(`INSERT INTO backup_plans(id,revision,name,enabled,plan_json,cursor,next_at,created_at)
		VALUES(?,1,'legacy-plan',0,?,'','',?)`, planID, `{"id":"`+planID+`","name":"legacy-plan"}`, now.Format(time.RFC3339)); err != nil {
		t.Fatal(err)
	}
	if _, err = db.Exec(`INSERT INTO workload_backups(id,attempt_id,source_kind,workload_id,server_id,template_id,version,revision,deployed_revision,plan_id,batch_id,data_at,source_verified,saved_at,manifest_digest,archive_digest,size_bytes,entry_count,status,protected,verified_at,metadata_json)
		VALUES(?,?,'workload',?,?,?,1,1,1,?,?,?,1,?,?,'',?,1,'available',0,?,?)`,
		backupID, attemptID, workloadID, serverID, templateID, planID, batchID,
		now.Format(time.RFC3339Nano), now.Format(time.RFC3339Nano), mDigest, len(payloadBytes), now.Format(time.RFC3339Nano), string(recRaw)); err != nil {
		t.Fatal(err)
	}
	if _, err = db.Exec(`INSERT INTO backup_objects(id,kind,store_id,relative_path,digest,size_bytes,status,verified_at,created_at)
		VALUES(?,'original',?,?,?,?,'available',?,?)`,
		objectID, storeID, relPath, mDigest, len(payloadBytes), now.Format(time.RFC3339Nano), now.Format(time.RFC3339Nano)); err != nil {
		t.Fatal(err)
	}
	if _, err = db.Exec(`INSERT INTO backup_object_members(object_id,backup_id,position) VALUES(?,?,'.')`, objectID, backupID); err != nil {
		t.Fatal(err)
	}
	if _, err = db.Exec(`UPDATE backup_system_state SET mode='frozen_legacy', legacy_detected_at=?, legacy_summary_json='{"plans":1,"backups":1}' WHERE id=1`, now.Format(time.RFC3339)); err != nil {
		t.Fatal(err)
	}

	lib, err := OpenLibrary(t.Context(), db, cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = lib.Close() })
	return db, cfg, lib, backupID, filepath.Join(backupDir, relPath, "payload", "all_databases.sql"), payloadBytes
}

func assertFrozenError(t *testing.T, err error, label string) {
	t.Helper()
	var app *apperr.AppError
	if !errors.As(err, &app) || app.Status != 409 {
		t.Fatalf("%s: expected 409 frozen error, got %v", label, err)
	}
	details, _ := app.Details.(map[string]any)
	if details["reason"] != ErrReasonBackupLegacyFrozen {
		t.Fatalf("%s: expected reason=%s, got %+v", label, ErrReasonBackupLegacyFrozen, details)
	}
}

func TestFreezeBlocksWritesAllowsReadExportAndSwitchV2PreservesArchives(t *testing.T) {
	db, cfg, lib, backupID, archiveFile, wantBytes := seedLegacyFrozenFixture(t)

	st, err := lib.SystemStatus(t.Context())
	if err != nil || st.Mode != BackupModeFrozenLegacy {
		t.Fatalf("expected frozen_legacy, got %+v %v", st, err)
	}

	// Mutating operations must all be rejected with 409 backup_legacy_frozen.
	_, err = lib.Save(t.Context(), Record{}, nil, nil, nil)
	assertFrozenError(t, err, "Save")
	_, err = lib.CreateImport(t.Context(), ImportInput{})
	assertFrozenError(t, err, "CreateImport")
	_, err = lib.Protect(t.Context(), backupID, 1, true, false)
	assertFrozenError(t, err, "Protect")
	_, err = lib.Delete(t.Context(), backupID, 1, backupID, "tok")
	assertFrozenError(t, err, "Delete")
	err = lib.Journal(t.Context(), uuid.NewString(), "dispatched", uuid.NewString(), uuid.NewString())
	assertFrozenError(t, err, "Journal")

	ctrl := NewController(db, lib, cfg, nil)
	_, err = ctrl.SavePlan(t.Context(), "", Plan{Name: "new"})
	assertFrozenError(t, err, "SavePlan")
	_, err = ctrl.Single(t.Context(), uuid.NewString(), true, Action{Method: "full", Mode: "data"})
	assertFrozenError(t, err, "Single")

	// Read and download export of legacy records must still work in frozen mode.
	recs, total, err := lib.Records(t.Context(), map[string]string{}, 50, 0)
	if err != nil || total != 1 || len(recs) != 1 || recs[0].ID != backupID {
		t.Fatalf("Records in frozen mode failed: total=%d len=%d err=%v", total, len(recs), err)
	}
	preview, err := lib.PreviewDownload(t.Context(), backupID, DownloadInput{})
	if err != nil {
		t.Fatalf("PreviewDownload in frozen mode: %v", err)
	}
	tok, _ := preview["confirm_token"].(string)
	if tok == "" {
		t.Fatalf("expected download confirm_token, got %+v", preview)
	}
	var buf bytes.Buffer
	if err = lib.Download(t.Context(), backupID, DownloadInput{Token: tok}, func(string, int64) io.Writer { return &buf }); err != nil {
		t.Fatalf("Download in frozen mode: %v", err)
	}
	if !bytes.Equal(buf.Bytes(), wantBytes) {
		t.Fatalf("downloaded bytes mismatch: got %q want %q", buf.String(), string(wantBytes))
	}

	// Switch preview exposes preserved paths and rejects bad confirmations.
	swPreview, err := lib.PreviewSwitchV2(t.Context())
	if err != nil {
		t.Fatalf("PreviewSwitchV2: %v", err)
	}
	swToken, _ := swPreview["confirm_token"].(string)
	if swToken == "" {
		t.Fatalf("expected switch confirm_token, got %+v", swPreview)
	}
	if _, err = lib.SwitchV2(t.Context(), SwitchV2Input{ConfirmExported: false, ConfirmPhrase: SwitchV2ConfirmPhrase, ConfirmToken: swToken}); err == nil {
		t.Fatal("accepted switch without confirm_exported")
	}
	if _, err = lib.SwitchV2(t.Context(), SwitchV2Input{ConfirmExported: true, ConfirmPhrase: "WRONG", ConfirmToken: swToken}); err == nil {
		t.Fatal("accepted switch with wrong phrase")
	}
	if _, err = lib.SwitchV2(t.Context(), SwitchV2Input{ConfirmExported: true, ConfirmPhrase: SwitchV2ConfirmPhrase, ConfirmToken: "bad.token"}); err == nil {
		t.Fatal("accepted switch with invalid token")
	}

	// Valid explicit switch clears metadata only and NEVER deletes disk archives.
	res, err := lib.SwitchV2(t.Context(), SwitchV2Input{
		ConfirmExported: true,
		ConfirmPhrase:   SwitchV2ConfirmPhrase,
		ConfirmToken:    swToken,
	})
	if err != nil {
		t.Fatalf("SwitchV2: %v", err)
	}
	if res.Mode != BackupModeV2Active || res.SwitchedAt == "" {
		t.Fatalf("unexpected switch result: %+v", res)
	}
	if res.ClearedMetadata["workload_backups"] != 1 || res.ClearedMetadata["backup_plans"] != 1 {
		t.Fatalf("unexpected cleared metadata: %+v", res.ClearedMetadata)
	}
	cleanBackupDir := filepath.Clean(cfg.WorkloadBackupDir)
	foundPath := false
	for _, p := range res.PreservedArchivePaths {
		if p == cleanBackupDir {
			foundPath = true
		}
	}
	if !foundPath || !strings.Contains(res.Notice, cleanBackupDir) {
		t.Fatalf("response missing preserved path %q: paths=%v notice=%q", cleanBackupDir, res.PreservedArchivePaths, res.Notice)
	}

	// Archive file on disk MUST remain byte-for-byte intact.
	gotDisk, err := os.ReadFile(archiveFile)
	if err != nil || !bytes.Equal(gotDisk, wantBytes) {
		t.Fatalf("legacy archive file was altered or deleted: err=%v len=%d", err, len(gotDisk))
	}

	// SQLite index metadata is cleared.
	var remaining int
	if err = db.QueryRow(`SELECT (SELECT count(*) FROM workload_backups)+(SELECT count(*) FROM backup_plans)+(SELECT count(*) FROM backup_objects)`).Scan(&remaining); err != nil || remaining != 0 {
		t.Fatalf("legacy index metadata not cleared: %d %v", remaining, err)
	}

	// Reopening the library must keep v2_active and NOT resurrect legacy rows.
	if err = lib.Close(); err != nil {
		t.Fatal(err)
	}
	lib2, err := OpenLibrary(t.Context(), db, cfg)
	if err != nil {
		t.Fatalf("OpenLibrary after switch-v2: %v", err)
	}
	defer lib2.Close()
	st2, err := lib2.SystemStatus(t.Context())
	if err != nil || st2.Mode != BackupModeV2Active {
		t.Fatalf("expected v2_active after reopen, got %+v %v", st2, err)
	}
	if _, total2, err := lib2.Records(t.Context(), map[string]string{}, 50, 0); err != nil || total2 != 0 {
		t.Fatalf("legacy records resurrected after reopen: total=%d err=%v", total2, err)
	}
}
