CREATE TABLE cloudflare_credentials (
 id TEXT PRIMARY KEY NOT NULL, name TEXT NOT NULL, note TEXT NOT NULL DEFAULT '',
 enabled INTEGER NOT NULL DEFAULT 1 CHECK(enabled IN (0,1)), revision INTEGER NOT NULL DEFAULT 1,
 token BLOB NOT NULL, data_json TEXT NOT NULL DEFAULT '{}', created_at TEXT NOT NULL, updated_at TEXT NOT NULL
);
CREATE TABLE certificate_accounts (
 id TEXT PRIMARY KEY NOT NULL, name TEXT NOT NULL, environment TEXT NOT NULL CHECK(environment IN ('production','staging')),
 email TEXT NOT NULL, account_url TEXT, status TEXT NOT NULL, revision INTEGER NOT NULL DEFAULT 1,
 data_json TEXT NOT NULL DEFAULT '{}', created_at TEXT NOT NULL, updated_at TEXT NOT NULL
);
CREATE UNIQUE INDEX certificate_account_identity ON certificate_accounts(environment,account_url) WHERE account_url<>'';
CREATE TABLE certificate_settings (
 id INTEGER PRIMARY KEY CHECK(id=1), revision INTEGER NOT NULL DEFAULT 1, check_time TEXT NOT NULL DEFAULT '02:00',
 webhook_ids TEXT NOT NULL DEFAULT '[]', cursor TEXT NOT NULL DEFAULT '', updated_at TEXT NOT NULL DEFAULT '',
 key_id TEXT NOT NULL DEFAULT ''
);
INSERT INTO certificate_settings(id) VALUES(1);
-- Reserved before creating the private workspace. Kept until the key is
-- durably removed, even if its owner row was never inserted or is gone.
CREATE TABLE certificate_key_operations (
 kind TEXT NOT NULL CHECK(kind IN ('account','order','probe')), id TEXT NOT NULL,
 workspace TEXT NOT NULL UNIQUE, identity TEXT NOT NULL, digest TEXT NOT NULL,
 PRIMARY KEY(kind,id)
);

CREATE TABLE certificates (
 id TEXT PRIMARY KEY NOT NULL, name TEXT NOT NULL, directory_name TEXT NOT NULL COLLATE NOCASE UNIQUE,
 source TEXT NOT NULL CHECK(source IN ('acme','import')), revision INTEGER NOT NULL DEFAULT 1,
 account_id TEXT REFERENCES certificate_accounts(id), auto_renew INTEGER NOT NULL DEFAULT 0 CHECK(auto_renew IN (0,1)),
 current_version_id TEXT, pending_version_id TEXT, version_counter INTEGER NOT NULL DEFAULT 0,
 directory_identity TEXT NOT NULL DEFAULT '', config_json TEXT NOT NULL DEFAULT '{}', created_at TEXT NOT NULL, updated_at TEXT NOT NULL,
 FOREIGN KEY(id,current_version_id) REFERENCES certificate_versions(certificate_id,id),
 FOREIGN KEY(id,pending_version_id) REFERENCES certificate_versions(certificate_id,id)
);
CREATE TABLE certificate_dns_bindings (
 certificate_id TEXT NOT NULL REFERENCES certificates(id) ON DELETE CASCADE, zone_id TEXT NOT NULL, zone_name TEXT NOT NULL,
 credential_id TEXT NOT NULL REFERENCES cloudflare_credentials(id), PRIMARY KEY(certificate_id,zone_id)
);
CREATE INDEX certificate_binding_credential ON certificate_dns_bindings(credential_id);
-- Audit IDs survive erasure of the referenced resources. Never put key material in data_json.
CREATE TABLE certificate_runs (
 id TEXT PRIMARY KEY NOT NULL, revision INTEGER NOT NULL DEFAULT 1, action TEXT NOT NULL, trigger TEXT NOT NULL,
 status TEXT NOT NULL CHECK(status IN ('pending','running','succeeded','skipped','failed','needs_review')),
 stage TEXT NOT NULL, certificate_id TEXT, account_id TEXT, parent_run_id TEXT, before_version_id TEXT, after_version_id TEXT,
 schedule_key TEXT UNIQUE, data_json TEXT NOT NULL DEFAULT '{}', sealed_input BLOB, created_at TEXT NOT NULL, updated_at TEXT NOT NULL
);
CREATE UNIQUE INDEX certificate_run_active ON certificate_runs(certificate_id)
 WHERE certificate_id<>'' AND status IN ('pending','running');
CREATE INDEX certificate_run_time ON certificate_runs(certificate_id,created_at DESC,id DESC);
CREATE TABLE certificate_versions (
 id TEXT PRIMARY KEY NOT NULL, certificate_id TEXT NOT NULL REFERENCES certificates(id), number INTEGER NOT NULL,
 source TEXT NOT NULL CHECK(source IN ('acme','import')), run_id TEXT NOT NULL REFERENCES certificate_runs(id),
 data_json TEXT NOT NULL, digest TEXT NOT NULL, identity TEXT NOT NULL, created_at TEXT NOT NULL,
 UNIQUE(certificate_id,id), UNIQUE(certificate_id,number), UNIQUE(certificate_id,digest)
);
CREATE TRIGGER certificate_version_immutable BEFORE UPDATE OF id,certificate_id,number,source,run_id,data_json,digest,created_at ON certificate_versions
 BEGIN SELECT RAISE(ABORT,'immutable certificate version'); END;
CREATE TABLE certificate_orders (
 id TEXT PRIMARY KEY NOT NULL, run_id TEXT NOT NULL UNIQUE REFERENCES certificate_runs(id),
 account_id TEXT REFERENCES certificate_accounts(id) ON DELETE SET NULL, environment TEXT NOT NULL,
 order_url TEXT, status TEXT NOT NULL, data_json TEXT NOT NULL DEFAULT '{}', created_at TEXT NOT NULL, updated_at TEXT NOT NULL
);
CREATE UNIQUE INDEX certificate_order_identity ON certificate_orders(environment,account_id,order_url) WHERE order_url<>'';
CREATE TABLE certificate_challenges (
 id TEXT PRIMARY KEY NOT NULL, order_id TEXT NOT NULL REFERENCES certificate_orders(id),
 credential_id TEXT REFERENCES cloudflare_credentials(id) ON DELETE SET NULL, credential_revision INTEGER NOT NULL,
 zone_id TEXT NOT NULL, txt_name TEXT NOT NULL, record_id TEXT, status TEXT NOT NULL,
 data_json TEXT NOT NULL DEFAULT '{}', created_at TEXT NOT NULL, updated_at TEXT NOT NULL
);
CREATE INDEX certificate_txt_group ON certificate_challenges(zone_id,txt_name);
CREATE INDEX certificate_challenge_order ON certificate_challenges(order_id);
CREATE TABLE certificate_file_operations (
 id TEXT PRIMARY KEY NOT NULL, run_id TEXT NOT NULL UNIQUE REFERENCES certificate_runs(id),
 certificate_id TEXT NOT NULL, action TEXT NOT NULL, stage TEXT NOT NULL,
 before_version_id TEXT, after_version_id TEXT, data_json TEXT NOT NULL, created_at TEXT NOT NULL, updated_at TEXT NOT NULL
);
CREATE UNIQUE INDEX certificate_file_pending ON certificate_file_operations(certificate_id) WHERE stage<>'done';
CREATE TABLE certificate_requests (
 key TEXT PRIMARY KEY NOT NULL, action TEXT NOT NULL, resource_id TEXT, digest TEXT NOT NULL,
 status INTEGER NOT NULL, run_id TEXT, data_json TEXT NOT NULL DEFAULT '{}', created_at TEXT NOT NULL
);
CREATE TABLE certificate_notifications (
 id TEXT PRIMARY KEY NOT NULL, event TEXT NOT NULL, certificate_id TEXT NOT NULL,
 version_id TEXT, threshold INTEGER, destination_id TEXT NOT NULL, status TEXT NOT NULL,
 next_retry_at TEXT, data_json TEXT NOT NULL DEFAULT '{}', created_at TEXT NOT NULL, updated_at TEXT NOT NULL
);
CREATE INDEX certificate_notification_due ON certificate_notifications(status,next_retry_at);
