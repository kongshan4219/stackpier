CREATE TABLE backup_stores (
 id TEXT PRIMARY KEY NOT NULL,
 role TEXT NOT NULL CHECK(role IN ('primary','directory','mount','sync')),
 destination_id TEXT NOT NULL UNIQUE DEFAULT '',
 root TEXT NOT NULL UNIQUE,
 device TEXT NOT NULL,
 mount_point TEXT NOT NULL,
 format_version INTEGER NOT NULL,
 applied_sequence INTEGER NOT NULL DEFAULT 0 CHECK(applied_sequence>=0),
 applied_digest TEXT NOT NULL DEFAULT '',
 status TEXT NOT NULL DEFAULT 'ready'
);

-- No foreign keys to live plans, tasks, templates or servers. The record and
-- its provenance must outlive them, including after an index rebuild.
CREATE TABLE workload_backups (
 id TEXT PRIMARY KEY NOT NULL,
 attempt_id TEXT UNIQUE,
 source_kind TEXT NOT NULL CHECK(source_kind IN ('workload','import')),
 workload_id TEXT,
 server_id TEXT,
 template_id TEXT NOT NULL,
 version INTEGER NOT NULL CHECK(version>0),
 revision INTEGER NOT NULL DEFAULT 1 CHECK(revision>0),
 deployed_revision INTEGER,
 method_id TEXT,
 format TEXT NOT NULL,
 format_version INTEGER NOT NULL CHECK(format_version>0),
 plan_id TEXT,
 batch_id TEXT,
 content_mode TEXT NOT NULL DEFAULT 'data' CHECK(content_mode IN ('data','disaster')),
 data_at TEXT,
 source_verified INTEGER NOT NULL DEFAULT 0 CHECK(source_verified IN (0,1)),
 saved_at TEXT NOT NULL,
 manifest_digest TEXT NOT NULL CHECK(length(manifest_digest)=64),
 size_bytes INTEGER NOT NULL CHECK(size_bytes>=0),
 status TEXT NOT NULL CHECK(status IN ('staging','available','deleting','deleted','quarantined')),
 protected INTEGER NOT NULL DEFAULT 0 CHECK(protected IN (0,1)),
 verified_at TEXT,
 metadata_json TEXT NOT NULL CHECK(json_valid(metadata_json))
);
CREATE INDEX backup_source_time ON workload_backups(workload_id,saved_at DESC);
CREATE INDEX backup_plan_source ON workload_backups(plan_id,workload_id,data_at DESC);
CREATE INDEX backup_template_format ON workload_backups(template_id,format,format_version);
CREATE INDEX backup_history ON workload_backups(saved_at DESC,id DESC);

CREATE TABLE backup_objects (
 id TEXT PRIMARY KEY NOT NULL,
 kind TEXT NOT NULL CHECK(kind IN ('original','archive','copy')),
 rule_id TEXT,
 store_id TEXT NOT NULL REFERENCES backup_stores(id),
 parent_id TEXT REFERENCES backup_objects(id),
 relative_path TEXT NOT NULL,
 digest TEXT NOT NULL CHECK(length(digest)=64),
 size_bytes INTEGER NOT NULL CHECK(size_bytes>=0),
 status TEXT NOT NULL CHECK(status IN ('available','quarantined','deleting','deleted')),
 verified_at TEXT,
 created_at TEXT NOT NULL,
 UNIQUE(store_id,relative_path)
);
CREATE TABLE backup_object_members (
 object_id TEXT NOT NULL REFERENCES backup_objects(id),
 backup_id TEXT NOT NULL REFERENCES workload_backups(id),
 position TEXT NOT NULL,
 PRIMARY KEY(object_id,backup_id)
);
CREATE INDEX backup_member_objects ON backup_object_members(backup_id);

CREATE TABLE backup_refs (
 holder_kind TEXT NOT NULL,
 holder_id TEXT NOT NULL,
 backup_id TEXT NOT NULL DEFAULT '',
 object_id TEXT NOT NULL DEFAULT '',
 template_id TEXT NOT NULL DEFAULT '',
 version INTEGER NOT NULL DEFAULT 0,
 PRIMARY KEY(holder_kind,holder_id,backup_id,object_id,template_id,version)
);
CREATE INDEX backup_refs_by_record ON backup_refs(backup_id);
CREATE INDEX backup_refs_by_template ON backup_refs(template_id,version);

CREATE TABLE backup_operations (
 id TEXT PRIMARY KEY NOT NULL,
 kind TEXT NOT NULL,
 status TEXT NOT NULL CHECK(status IN ('uploading','queued','running','succeeded','failed','cancelled','needs_review')),
 stage TEXT NOT NULL DEFAULT '',
 target_id TEXT NOT NULL DEFAULT '',
 request_id TEXT NOT NULL DEFAULT '',
 request_digest TEXT NOT NULL DEFAULT '',
 bytes_done INTEGER NOT NULL DEFAULT 0 CHECK(bytes_done>=0),
 bytes_total INTEGER,
 reason TEXT NOT NULL DEFAULT '',
 result_id TEXT NOT NULL DEFAULT '',
 created_at TEXT NOT NULL,
 updated_at TEXT NOT NULL,
 expires_at TEXT,
 metadata_json TEXT NOT NULL DEFAULT '{}' CHECK(json_valid(metadata_json))
);
CREATE INDEX backup_operations_status ON backup_operations(status,expires_at);
CREATE TABLE backup_import_entries (
 operation_id TEXT NOT NULL REFERENCES backup_operations(id),
 entry_index INTEGER NOT NULL CHECK(entry_index>=0),
 relative_path TEXT NOT NULL,
 entry_type TEXT NOT NULL CHECK(entry_type IN ('file','directory')),
 size_bytes INTEGER NOT NULL CHECK(size_bytes>=0),
 declared_sha256 TEXT NOT NULL DEFAULT '',
 sha256 TEXT NOT NULL DEFAULT '',
 received INTEGER NOT NULL DEFAULT 0 CHECK(received IN (0,1)),
 PRIMARY KEY(operation_id,entry_index),
 UNIQUE(operation_id,relative_path)
);
CREATE TABLE backup_events (
 operation_id TEXT NOT NULL,
 sequence INTEGER NOT NULL,
 backup_id TEXT NOT NULL,
 kind TEXT NOT NULL,
 reason TEXT NOT NULL DEFAULT '',
 created_at TEXT NOT NULL,
 PRIMARY KEY(operation_id,sequence)
);
CREATE INDEX backup_event_list ON backup_events(backup_id,created_at DESC);
