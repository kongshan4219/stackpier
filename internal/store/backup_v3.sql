ALTER TABLE servers ADD COLUMN backup_cache_root TEXT NOT NULL DEFAULT '';
ALTER TABLE servers ADD COLUMN backup_local_stream INTEGER NOT NULL DEFAULT 0 CHECK(backup_local_stream IN (0,1));

CREATE TABLE backup_stores_v12 (
 id TEXT PRIMARY KEY NOT NULL,
 role TEXT NOT NULL CHECK(role IN ('primary','independent','directory','mount','sync','legacy_readonly')),
 destination_id TEXT NOT NULL UNIQUE DEFAULT '',
 root TEXT NOT NULL UNIQUE,
 device TEXT NOT NULL,
 mount_point TEXT NOT NULL,
 format_version INTEGER NOT NULL,
 applied_sequence INTEGER NOT NULL DEFAULT 0 CHECK(applied_sequence>=0),
 applied_digest TEXT NOT NULL DEFAULT '',
 status TEXT NOT NULL DEFAULT 'ready'
);
INSERT INTO backup_stores_v12(id,role,destination_id,root,device,mount_point,format_version,applied_sequence,applied_digest,status)
 SELECT id,role,destination_id,root,device,mount_point,format_version,applied_sequence,applied_digest,status FROM backup_stores;
DROP TABLE backup_stores;
ALTER TABLE backup_stores_v12 RENAME TO backup_stores;

CREATE TABLE workload_backup_configs (
 workload_id TEXT PRIMARY KEY REFERENCES workloads(id) ON DELETE CASCADE,
 revision INTEGER NOT NULL DEFAULT 1 CHECK(revision>0),
 compression TEXT NOT NULL DEFAULT 'gzip' CHECK(compression IN ('gzip','none')),
 cache_enabled INTEGER NOT NULL DEFAULT 0 CHECK(cache_enabled IN (0,1)),
 max_bytes INTEGER NOT NULL DEFAULT 0 CHECK(max_bytes>=0),
 export_timeout_sec INTEGER NOT NULL DEFAULT 0 CHECK(export_timeout_sec>=0),
 archive_timeout_sec INTEGER NOT NULL DEFAULT 0 CHECK(archive_timeout_sec>=0),
 updated_at TEXT NOT NULL
);

ALTER TABLE backup_objects ADD COLUMN storage_tier TEXT NOT NULL DEFAULT 'primary' CHECK(storage_tier IN ('primary','independent','legacy'));
ALTER TABLE backup_objects ADD COLUMN recovery_point TEXT NOT NULL DEFAULT '';
ALTER TABLE backup_objects ADD COLUMN compression TEXT NOT NULL DEFAULT '';
UPDATE backup_objects SET storage_tier='legacy' WHERE store_id IN (SELECT id FROM backup_stores WHERE role IN ('directory','mount','sync','legacy_readonly'));
UPDATE backup_objects SET storage_tier='independent' WHERE store_id IN (SELECT id FROM backup_stores WHERE role='independent');

ALTER TABLE workload_backups ADD COLUMN compression TEXT NOT NULL DEFAULT 'gzip';
ALTER TABLE workload_backups ADD COLUMN recovery_point TEXT NOT NULL DEFAULT '';
ALTER TABLE workload_backups ADD COLUMN storage_mode TEXT NOT NULL DEFAULT 'single' CHECK(storage_mode IN ('single','dual'));
ALTER TABLE workload_backups ADD COLUMN dual_sync_status TEXT NOT NULL DEFAULT '';
ALTER TABLE workload_backups ADD COLUMN cleanup_state TEXT NOT NULL DEFAULT 'clean';

ALTER TABLE backup_batches ADD COLUMN recovery_point TEXT NOT NULL DEFAULT '';
ALTER TABLE backup_batches ADD COLUMN storage_mode TEXT NOT NULL DEFAULT 'single' CHECK(storage_mode IN ('single','dual'));
ALTER TABLE backup_batches ADD COLUMN stage_metrics_json TEXT NOT NULL DEFAULT '{}' CHECK(json_valid(stage_metrics_json));

UPDATE stackpier_metadata SET schema_version=12 WHERE id=1;
