package store

import (
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"
)

func TestM7V2FreshInstallActive(t *testing.T) {
	path := filepath.Join(t.TempDir(), "fresh.db")
	db, err := Open(t.Context(), path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	var version, gen int
	var mode, detected, switched string
	if err = db.QueryRow(`SELECT m.schema_version, s.mode, s.legacy_detected_at, s.switched_at, s.schema_generation
		FROM stackpier_metadata m, backup_system_state s WHERE m.id=1 AND s.id=1`).Scan(&version, &mode, &detected, &switched, &gen); err != nil {
		t.Fatal(err)
	}
	if version != 10 || mode != "v2_active" || detected != "" || switched != "" || gen != 2 {
		t.Fatalf("unexpected fresh state: version=%d mode=%q detected=%q switched=%q gen=%d", version, mode, detected, switched, gen)
	}

	var legacyTables int
	if err = db.QueryRow(`SELECT count(*) FROM sqlite_schema WHERE name IN ('backup_template_settings','backup_recovered_templates')`).Scan(&legacyTables); err != nil || legacyTables != 0 {
		t.Fatalf("legacy tables remain: %d %v", legacyTables, err)
	}
	var newTables int
	if err = db.QueryRow(`SELECT count(*) FROM sqlite_schema WHERE name IN ('backup_system_state','backup_template_configs','backup_template_approvals')`).Scan(&newTables); err != nil || newTables != 3 {
		t.Fatalf("missing v2 tables: %d %v", newTables, err)
	}
}

func TestM7V2UpgradeEmptyLegacyActive(t *testing.T) {
	old, path := versionFive(t)
	if _, err := old.Exec(strings.Join(m6Schemas[5:8], "\n") + "\nUPDATE stackpier_metadata SET schema_version=8;"); err != nil {
		t.Fatal(err)
	}
	db, err := Open(t.Context(), path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	var version int
	var mode string
	if err = db.QueryRow(`SELECT m.schema_version, s.mode FROM stackpier_metadata m, backup_system_state s WHERE m.id=1 AND s.id=1`).Scan(&version, &mode); err != nil {
		t.Fatal(err)
	}
	if version != 10 || mode != "v2_active" {
		t.Fatalf("empty legacy upgrade should be v2_active: version=%d mode=%q", version, mode)
	}
}

func TestM7V2UpgradeFreezesLegacyData(t *testing.T) {
	old, path := versionFive(t)
	digest := strings.Repeat("a", 64)
	if _, err := old.Exec(strings.Join(m6Schemas[5:8], "\n") + `
UPDATE stackpier_metadata SET schema_version=8;
INSERT INTO backup_plans(id,revision,name,enabled,plan_json,cursor,next_at,created_at)
 VALUES('plan-1',3,'nightly',1,'{"name":"nightly"}','2026-12-20T00:00:00Z','2026-12-21T00:00:00Z','2026-12-01T00:00:00Z');
INSERT INTO backup_template_settings(template_id,revision,version,declaration_digest,enabled_at)
 VALUES('5d2d2329-72ad-4a4a-ae4c-51cb5618122b',1,1,'` + digest + `','2026-12-01T00:00:00Z');
INSERT INTO workload_backups(id,source_kind,workload_id,server_id,template_id,version,revision,method_id,format,format_version,plan_id,content_mode,saved_at,manifest_digest,size_bytes,status,metadata_json)
 VALUES('bk-1','workload','w','s','5d2d2329-72ad-4a4a-ae4c-51cb5618122b',1,1,'full','mysql-full-sql',1,'plan-1','data','2026-12-20T01:00:00Z','` + digest + `',4096,'available','{"id":"bk-1"}');
INSERT INTO backup_restores(id,workload_id,backup_id,template_id,target_version,restore_profile_id,profile_json,manifest_digest,phase,revision,binding_digest,created_at)
 VALUES('rs-1','w','bk-1','5d2d2329-72ad-4a4a-ae4c-51cb5618122b',1,'mysql','{}','` + digest + `','written',2,'` + digest + `','2026-12-20T02:00:00Z');
`); err != nil {
		t.Fatal(err)
	}

	db, err := Open(t.Context(), path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	var version, enabled int
	var mode, detected, summaryRaw, nextAt, bkDigest, restorePhase string
	if err = db.QueryRow(`SELECT m.schema_version, s.mode, s.legacy_detected_at, s.legacy_summary_json,
		p.enabled, p.next_at, b.manifest_digest, r.phase
		FROM stackpier_metadata m, backup_system_state s, backup_plans p, workload_backups b, backup_restores r
		WHERE m.id=1 AND s.id=1 AND p.id='plan-1' AND b.id='bk-1' AND r.id='rs-1'`).
		Scan(&version, &mode, &detected, &summaryRaw, &enabled, &nextAt, &bkDigest, &restorePhase); err != nil {
		t.Fatal(err)
	}
	if version != 10 || mode != "frozen_legacy" || detected == "" {
		t.Fatalf("expected frozen_legacy v9: version=%d mode=%q detected=%q", version, mode, detected)
	}
	if enabled != 0 || nextAt != "" {
		t.Fatalf("legacy plan was not disabled: enabled=%d next_at=%q", enabled, nextAt)
	}
	if bkDigest != digest {
		t.Fatalf("legacy backup digest lost: %q", bkDigest)
	}
	if restorePhase != "needs_review" {
		t.Fatalf("legacy written restore should map to needs_review, got %q", restorePhase)
	}
	var summary map[string]int
	if err = json.Unmarshal([]byte(summaryRaw), &summary); err != nil {
		t.Fatal(err)
	}
	if summary["plans"] != 1 || summary["backups"] != 1 || summary["restores"] != 1 || summary["template_settings"] != 1 {
		t.Fatalf("unexpected legacy summary: %+v", summary)
	}

	// Verify old columns were removed and new columns exist.
	var oldCols int
	if err = db.QueryRow(`SELECT count(*) FROM pragma_table_info('workload_backups') WHERE name IN ('method_id','format','format_version','content_mode')`).Scan(&oldCols); err != nil || oldCols != 0 {
		t.Fatalf("legacy columns remain on workload_backups: %d %v", oldCols, err)
	}
	var newCols int
	if err = db.QueryRow(`SELECT count(*) FROM pragma_table_info('workload_backups') WHERE name IN ('archive_digest','entry_count')`).Scan(&newCols); err != nil || newCols != 2 {
		t.Fatalf("new columns missing on workload_backups: %d %v", newCols, err)
	}
	var attemptUnit int
	if err = db.QueryRow(`SELECT count(*) FROM pragma_table_info('backup_attempts') WHERE name='systemd_unit'`).Scan(&attemptUnit); err != nil || attemptUnit != 1 {
		t.Fatalf("systemd_unit missing on backup_attempts: %d %v", attemptUnit, err)
	}

	// Reopen must stay frozen_legacy.
	again, err := Open(t.Context(), path)
	if err != nil {
		t.Fatal(err)
	}
	defer again.Close()
	var reopenMode string
	if err = again.QueryRow(`SELECT mode FROM backup_system_state WHERE id=1`).Scan(&reopenMode); err != nil || reopenMode != "frozen_legacy" {
		t.Fatalf("reopen did not preserve frozen_legacy: %q %v", reopenMode, err)
	}
}

func TestM7V2MigrationRollback(t *testing.T) {
	old, path := versionFive(t)
	if _, err := old.Exec(strings.Join(m6Schemas[5:8], "\n") + `
UPDATE stackpier_metadata SET schema_version=8;
INSERT INTO task_executions VALUES('dangling','w','{}','');
`); err != nil {
		t.Fatal(err)
	}
	if db, err := Open(t.Context(), path); err == nil {
		db.Close()
		t.Fatal("upgrade accepted dangling foreign key")
	}
	var intact bool
	if err := old.QueryRow(`SELECT schema_version=8
		AND NOT EXISTS(SELECT 1 FROM sqlite_schema WHERE name='backup_system_state' OR name='backup_template_configs' OR name='workload_backups_v9')
		AND EXISTS(SELECT 1 FROM sqlite_schema WHERE name='backup_template_settings')
		FROM stackpier_metadata`).Scan(&intact); err != nil || !intact {
		t.Fatalf("failed v9 migration altered v8 db: %v %v", intact, err)
	}
}
