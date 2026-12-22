CREATE TABLE backup_system_state (
 id INTEGER PRIMARY KEY CHECK(id=1),
 mode TEXT NOT NULL CHECK(mode IN ('v2_active','frozen_legacy')),
 legacy_detected_at TEXT NOT NULL DEFAULT '',
 legacy_summary_json TEXT NOT NULL DEFAULT '{}' CHECK(json_valid(legacy_summary_json)),
 switched_at TEXT NOT NULL DEFAULT '',
 schema_generation INTEGER NOT NULL DEFAULT 2 CHECK(schema_generation=2)
);

INSERT INTO backup_system_state(id,mode,legacy_detected_at,legacy_summary_json,switched_at,schema_generation)
SELECT 1,
 CASE WHEN (
   EXISTS(SELECT 1 FROM backup_plans WHERE deleted_at IS NULL)
   OR EXISTS(SELECT 1 FROM workload_backups WHERE status!='deleted')
   OR EXISTS(SELECT 1 FROM backup_template_settings)
   OR EXISTS(SELECT 1 FROM backup_restores)
   OR EXISTS(SELECT 1 FROM backup_batches)
   OR EXISTS(SELECT 1 FROM backup_stores WHERE applied_sequence>0)
 ) THEN 'frozen_legacy' ELSE 'v2_active' END,
 CASE WHEN (
   EXISTS(SELECT 1 FROM backup_plans WHERE deleted_at IS NULL)
   OR EXISTS(SELECT 1 FROM workload_backups WHERE status!='deleted')
   OR EXISTS(SELECT 1 FROM backup_template_settings)
   OR EXISTS(SELECT 1 FROM backup_restores)
   OR EXISTS(SELECT 1 FROM backup_batches)
   OR EXISTS(SELECT 1 FROM backup_stores WHERE applied_sequence>0)
 ) THEN strftime('%Y-%m-%dT%H:%M:%SZ','now') ELSE '' END,
 json_object(
   'plans', (SELECT count(*) FROM backup_plans WHERE deleted_at IS NULL),
   'backups', (SELECT count(*) FROM workload_backups WHERE status!='deleted'),
   'batches', (SELECT count(*) FROM backup_batches),
   'restores', (SELECT count(*) FROM backup_restores),
   'template_settings', (SELECT count(*) FROM backup_template_settings),
   'stores', (SELECT count(*) FROM backup_stores)
 ),
 '', 2;

UPDATE backup_plans SET enabled=0, next_at=''
WHERE EXISTS(SELECT 1 FROM backup_system_state WHERE id=1 AND mode='frozen_legacy');

CREATE TABLE backup_template_configs (
 template_id TEXT PRIMARY KEY REFERENCES project_templates(template_id) ON DELETE CASCADE,
 revision INTEGER NOT NULL DEFAULT 1 CHECK(revision>0),
 enabled INTEGER NOT NULL DEFAULT 0 CHECK(enabled IN (0,1)),
 run_as TEXT NOT NULL DEFAULT 'root',
 requires_running INTEGER NOT NULL DEFAULT 0 CHECK(requires_running IN (0,1)),
 container_access INTEGER NOT NULL DEFAULT 0 CHECK(container_access IN (0,1)),
 env_names_json TEXT NOT NULL DEFAULT '[]' CHECK(json_valid(env_names_json)),
 timeout_sec INTEGER NOT NULL DEFAULT 600 CHECK(timeout_sec>0),
 max_bytes INTEGER NOT NULL DEFAULT 1073741824 CHECK(max_bytes>0),
 updated_at TEXT NOT NULL
);

CREATE TABLE backup_template_approvals (
 template_id TEXT NOT NULL REFERENCES project_templates(template_id) ON DELETE CASCADE,
 template_version INTEGER NOT NULL CHECK(template_version>0),
 security_config_digest TEXT NOT NULL CHECK(length(security_config_digest)=64),
 has_backup_script INTEGER NOT NULL DEFAULT 0 CHECK(has_backup_script IN (0,1)),
 has_restore_script INTEGER NOT NULL DEFAULT 0 CHECK(has_restore_script IN (0,1)),
 approved_config_json TEXT NOT NULL CHECK(json_valid(approved_config_json)),
 approved_at TEXT NOT NULL,
 PRIMARY KEY(template_id,template_version)
);

ALTER TABLE backup_attempts ADD COLUMN systemd_unit TEXT NOT NULL DEFAULT '';

DROP INDEX backup_source_time;
DROP INDEX backup_plan_source;
DROP INDEX backup_template_format;
DROP INDEX backup_history;

CREATE TABLE workload_backups_v9 (
 id TEXT PRIMARY KEY NOT NULL,
 attempt_id TEXT UNIQUE,
 source_kind TEXT NOT NULL CHECK(source_kind IN ('workload','import')),
 workload_id TEXT,
 server_id TEXT,
 template_id TEXT NOT NULL,
 version INTEGER NOT NULL CHECK(version>0),
 revision INTEGER NOT NULL DEFAULT 1 CHECK(revision>0),
 deployed_revision INTEGER,
 plan_id TEXT,
 batch_id TEXT,
 data_at TEXT,
 source_verified INTEGER NOT NULL DEFAULT 0 CHECK(source_verified IN (0,1)),
 saved_at TEXT NOT NULL,
 manifest_digest TEXT NOT NULL CHECK(length(manifest_digest)=64),
 archive_digest TEXT NOT NULL DEFAULT '',
 size_bytes INTEGER NOT NULL CHECK(size_bytes>=0),
 entry_count INTEGER NOT NULL DEFAULT 0 CHECK(entry_count>=0),
 status TEXT NOT NULL CHECK(status IN ('staging','available','deleting','deleted','quarantined')),
 protected INTEGER NOT NULL DEFAULT 0 CHECK(protected IN (0,1)),
 verified_at TEXT,
 metadata_json TEXT NOT NULL CHECK(json_valid(metadata_json))
);

INSERT INTO workload_backups_v9(
 id,attempt_id,source_kind,workload_id,server_id,template_id,version,revision,deployed_revision,
 plan_id,batch_id,data_at,source_verified,saved_at,manifest_digest,archive_digest,size_bytes,
 entry_count,status,protected,verified_at,metadata_json
)
SELECT
 id,attempt_id,source_kind,workload_id,server_id,template_id,version,revision,deployed_revision,
 plan_id,batch_id,data_at,source_verified,saved_at,manifest_digest,'',size_bytes,
 0,status,protected,verified_at,metadata_json
FROM workload_backups;

DROP TABLE workload_backups;
ALTER TABLE workload_backups_v9 RENAME TO workload_backups;

CREATE INDEX backup_source_time ON workload_backups(workload_id,saved_at DESC);
CREATE INDEX backup_plan_source ON workload_backups(plan_id,workload_id,data_at DESC);
CREATE INDEX backup_template_version ON workload_backups(template_id,version);
CREATE INDEX backup_history ON workload_backups(saved_at DESC,id DESC);

DROP TRIGGER backup_release_restore;
DROP INDEX backup_restore_sources;
DROP INDEX backup_restore_versions;

CREATE TABLE backup_restores_v9 (
 id TEXT PRIMARY KEY,
 workload_id TEXT NOT NULL UNIQUE,
 backup_id TEXT NOT NULL,
 template_id TEXT NOT NULL,
 target_version INTEGER NOT NULL,
 restore_mode TEXT NOT NULL DEFAULT 'script' CHECK(restore_mode IN ('script','extract')),
 extract_subdir TEXT NOT NULL DEFAULT '',
 approval_digest TEXT NOT NULL DEFAULT '',
 manifest_digest TEXT NOT NULL,
 phase TEXT NOT NULL CHECK(phase IN ('bound','deploying_files','uploading','restoring','publish_intent','needs_review','consumed','failed','abandoned')),
 revision INTEGER NOT NULL DEFAULT 1,
 task_id TEXT,
 systemd_unit TEXT NOT NULL DEFAULT '',
 binding_digest TEXT NOT NULL,
 receipt_json TEXT,
 consumed_at TEXT,
 awaiting_start INTEGER NOT NULL DEFAULT 0 CHECK(awaiting_start IN (0,1)),
 verification TEXT NOT NULL DEFAULT 'unverified' CHECK(verification IN ('unverified','passed','failed')),
 checks_json TEXT,
 verified_at TEXT,
 created_at TEXT NOT NULL
);

INSERT INTO backup_restores_v9(
 id,workload_id,backup_id,template_id,target_version,restore_mode,extract_subdir,approval_digest,
 manifest_digest,phase,revision,task_id,systemd_unit,binding_digest,receipt_json,consumed_at,
 awaiting_start,verification,checks_json,verified_at,created_at
)
SELECT
 id,workload_id,backup_id,template_id,target_version,'script','','',
 manifest_digest,
 CASE WHEN phase IN ('preparing','write_intent','written') THEN 'needs_review' ELSE phase END,
 revision,task_id,'',binding_digest,receipt_json,consumed_at,
 awaiting_start,verification,checks_json,verified_at,created_at
FROM backup_restores;

DROP TABLE backup_restores;
ALTER TABLE backup_restores_v9 RENAME TO backup_restores;

CREATE INDEX backup_restore_sources ON backup_restores(backup_id,verified_at);
CREATE INDEX backup_restore_versions ON backup_restores(template_id,target_version,phase);

CREATE TRIGGER backup_release_restore AFTER DELETE ON workloads
BEGIN
 DELETE FROM backup_refs WHERE holder_kind='restore' AND holder_id IN (SELECT id FROM backup_restores WHERE workload_id=OLD.id);
 DELETE FROM backup_restores WHERE workload_id=OLD.id AND phase='bound';
 UPDATE backup_restores SET phase='abandoned' WHERE workload_id=OLD.id AND phase NOT IN ('consumed','abandoned');
END;

DROP TABLE backup_template_settings;
DROP TABLE backup_recovered_templates;
