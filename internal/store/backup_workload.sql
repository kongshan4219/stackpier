CREATE TABLE backup_template_settings (
    template_id TEXT PRIMARY KEY REFERENCES project_templates(template_id) ON DELETE CASCADE,
    revision INTEGER NOT NULL CHECK(revision>0),
    version INTEGER NOT NULL CHECK(version>0),
    declaration_digest TEXT NOT NULL,
    enabled_at TEXT NOT NULL
);

CREATE TABLE backup_publications (
    workload_id TEXT PRIMARY KEY REFERENCES workloads(id) ON DELETE CASCADE,
    version INTEGER NOT NULL,
    revision INTEGER NOT NULL,
    task_id TEXT NOT NULL,
    release_digest TEXT NOT NULL,
    spec_json TEXT NOT NULL,
    env_json TEXT NOT NULL,
    desired_state TEXT NOT NULL
);

-- Claims must survive task interruption and old database snapshots.
CREATE TABLE backup_claims (
    workload_id TEXT PRIMARY KEY,
    server_id TEXT NOT NULL,
    operation_id TEXT NOT NULL UNIQUE,
    reason TEXT NOT NULL,
    evidence TEXT NOT NULL DEFAULT '',
    exporting INTEGER NOT NULL DEFAULT 0 CHECK(exporting IN (0,1))
);
CREATE UNIQUE INDEX backup_active_export ON backup_claims(server_id) WHERE exporting=1;

-- Retain consumption and verification evidence after full removal.
CREATE TABLE backup_restores (
    id TEXT PRIMARY KEY,
    workload_id TEXT NOT NULL UNIQUE,
    backup_id TEXT NOT NULL,
    template_id TEXT NOT NULL,
    target_version INTEGER NOT NULL,
    restore_profile_id TEXT NOT NULL,
    profile_json TEXT NOT NULL,
    manifest_digest TEXT NOT NULL,
    phase TEXT NOT NULL CHECK(phase IN ('bound','preparing','write_intent','written','publish_intent','needs_review','consumed','abandoned')),
    revision INTEGER NOT NULL DEFAULT 1,
    task_id TEXT,
    binding_digest TEXT NOT NULL,
    receipt_json TEXT,
    consumed_at TEXT,
    awaiting_start INTEGER NOT NULL DEFAULT 0 CHECK(awaiting_start IN (0,1)),
    verification TEXT NOT NULL DEFAULT 'unverified' CHECK(verification IN ('unverified','passed','failed')),
    checks_json TEXT,
    verified_at TEXT,
    cleaned_at TEXT,
    created_at TEXT NOT NULL
);
CREATE INDEX backup_restore_sources ON backup_restores(backup_id,verified_at);
CREATE INDEX backup_restore_versions ON backup_restores(template_id,target_version,phase);
CREATE TABLE backup_recovered_templates (
    template_id TEXT PRIMARY KEY REFERENCES project_templates(template_id) ON DELETE CASCADE,
    backup_id TEXT NOT NULL,
    manifest_digest TEXT NOT NULL
);

CREATE TRIGGER backup_release_restore AFTER DELETE ON workloads
BEGIN
    DELETE FROM backup_refs WHERE holder_kind='restore' AND holder_id IN (SELECT id FROM backup_restores WHERE workload_id=OLD.id);
    DELETE FROM backup_restores WHERE workload_id=OLD.id AND phase='bound';
    UPDATE backup_restores SET phase='abandoned' WHERE workload_id=OLD.id AND phase NOT IN ('consumed','abandoned');
END;
