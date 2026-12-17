-- Version 8 adds M9 server certificate sync tables and extends tasks.action
-- with 'certificate_sync'. Keep tasks column order, composite key, indexes,
-- views and triggers intact.
CREATE TABLE tasks_v8 (
    id TEXT NOT NULL PRIMARY KEY,
    server_id TEXT NOT NULL REFERENCES servers(id) ON DELETE CASCADE,
    workload_id TEXT REFERENCES workloads(id) ON DELETE SET NULL,
    action TEXT NOT NULL CHECK(action IN ('deploy','start','stop','restart','remove','trigger','backup','certificate_sync')),
    status TEXT NOT NULL CHECK(status IN ('pending','running','succeeded','failed')),
    template_id TEXT,
    target_version INTEGER,
    config_revision INTEGER,
    sync_failure_stage TEXT NOT NULL DEFAULT '',
    error_details TEXT,
    payload_json TEXT NOT NULL DEFAULT '{}',
    output TEXT NOT NULL DEFAULT '',
    error_code TEXT NOT NULL DEFAULT '',
    error_message TEXT NOT NULL DEFAULT '',
    started_at TEXT,
    finished_at TEXT,
    created_at TEXT NOT NULL,
    template_name TEXT,
    UNIQUE(id,template_id)
);
INSERT INTO tasks_v8 SELECT * FROM tasks;
DROP TRIGGER docker_volume_deploy_succeeded;
DROP VIEW docker_successful_volume_declarations;
DROP VIEW docker_successful_volume_deploys;
DROP TABLE tasks;
ALTER TABLE tasks_v8 RENAME TO tasks;
CREATE UNIQUE INDEX idx_tasks_active_workload ON tasks(workload_id)
    WHERE workload_id IS NOT NULL AND status IN ('pending','running');
CREATE INDEX idx_tasks_workload_created ON tasks(workload_id, created_at DESC);
CREATE INDEX idx_tasks_server_created ON tasks(server_id, created_at DESC);
CREATE INDEX idx_tasks_status_created ON tasks(status, created_at ASC);

CREATE VIEW docker_successful_volume_deploys AS
SELECT w.id AS workload_id,t.server_id,a.endpoint,a.engine_id,t.id AS task_id
FROM tasks t JOIN workloads w ON w.id=t.workload_id AND w.server_id=t.server_id
JOIN compose_volume_attempts a ON a.workload_id=w.id AND a.attempt_id=t.id
WHERE w.type='docker_compose' AND t.action='deploy' AND t.status='succeeded' AND a.confirmed=1;
CREATE VIEW docker_successful_volume_declarations AS
SELECT d.*,i.actual_name AS name FROM docker_successful_volume_deploys d
JOIN compose_volume_items i ON i.workload_id=d.workload_id AND i.attempt_id=d.task_id
WHERE i.role='managed';
CREATE TRIGGER docker_volume_deploy_succeeded AFTER UPDATE OF status ON tasks
WHEN NEW.action='deploy' AND NEW.status='succeeded' AND OLD.status<>'succeeded'
BEGIN
    INSERT INTO compose_volume_deploy_sources(workload_id,server_id,endpoint,engine_id,task_id)
    SELECT workload_id,server_id,endpoint,engine_id,task_id FROM docker_successful_volume_deploys WHERE task_id=NEW.id;
    INSERT OR IGNORE INTO docker_volume_roles
    SELECT server_id,endpoint,engine_id,name,'managed' FROM docker_successful_volume_declarations WHERE task_id=NEW.id;
END;

CREATE TABLE certificate_publications (
    seq INTEGER PRIMARY KEY AUTOINCREMENT,
    id TEXT NOT NULL UNIQUE,
    certificate_id TEXT NOT NULL REFERENCES certificates(id) ON DELETE CASCADE,
    version_id TEXT NOT NULL,
    operation_id TEXT NOT NULL UNIQUE,
    created_at TEXT NOT NULL
);
CREATE INDEX idx_cert_publications_cert_seq ON certificate_publications(certificate_id, seq DESC);

CREATE TABLE certificate_sync_targets (
    id TEXT PRIMARY KEY NOT NULL,
    certificate_id TEXT NOT NULL REFERENCES certificates(id) ON DELETE RESTRICT,
    server_id TEXT NOT NULL REFERENCES servers(id) ON DELETE RESTRICT,
    revision INTEGER NOT NULL DEFAULT 1,
    auto_sync INTEGER NOT NULL DEFAULT 1 CHECK(auto_sync IN (0,1)),
    target_identity_json TEXT NOT NULL DEFAULT '{}',
    directory_identity TEXT NOT NULL DEFAULT '',
    verified_version_id TEXT,
    verified_at TEXT,
    verified_publication_id TEXT NOT NULL DEFAULT '',
    last_task_id TEXT,
    last_attempt_at TEXT,
    last_publication_id TEXT NOT NULL DEFAULT '',
    last_result TEXT NOT NULL DEFAULT '' CHECK(last_result IN ('','synced','unchanged','failed','rolled_back','needs_review','superseded')),
    needs_review INTEGER NOT NULL DEFAULT 0 CHECK(needs_review IN (0,1)),
    frozen INTEGER NOT NULL DEFAULT 0 CHECK(frozen IN (0,1)),
    reason TEXT NOT NULL DEFAULT '',
    data_json TEXT NOT NULL DEFAULT '{}',
    created_at TEXT NOT NULL,
    updated_at TEXT NOT NULL,
    UNIQUE(certificate_id, server_id)
);
CREATE INDEX idx_cert_sync_targets_server ON certificate_sync_targets(server_id);
CREATE INDEX idx_cert_sync_targets_cert ON certificate_sync_targets(certificate_id);

CREATE TABLE certificate_sync_pending (
    target_id TEXT PRIMARY KEY NOT NULL REFERENCES certificate_sync_targets(id) ON DELETE CASCADE,
    certificate_id TEXT NOT NULL REFERENCES certificates(id) ON DELETE CASCADE,
    publication_id TEXT NOT NULL,
    publication_seq INTEGER NOT NULL,
    version_id TEXT NOT NULL,
    target_revision INTEGER NOT NULL,
    created_at TEXT NOT NULL,
    updated_at TEXT NOT NULL
);

CREATE TABLE certificate_sync_tasks (
    task_id TEXT PRIMARY KEY NOT NULL REFERENCES tasks(id) ON DELETE CASCADE,
    target_id TEXT NOT NULL,
    certificate_id TEXT NOT NULL,
    certificate_name TEXT NOT NULL DEFAULT '',
    server_id TEXT NOT NULL REFERENCES servers(id) ON DELETE CASCADE,
    server_name TEXT NOT NULL DEFAULT '',
    directory TEXT NOT NULL DEFAULT '',
    trigger TEXT NOT NULL CHECK(trigger IN ('publish','manual','retry','reconcile')),
    publication_id TEXT NOT NULL DEFAULT '',
    publication_seq INTEGER NOT NULL DEFAULT 0,
    version_id TEXT,
    before_version_id TEXT,
    verified_version_id TEXT,
    retry_of TEXT,
    stage TEXT NOT NULL DEFAULT 'preflight' CHECK(stage IN ('preflight','transfer','verify','switch','readback','rollback','reconcile')),
    result TEXT NOT NULL DEFAULT '' CHECK(result IN ('','synced','unchanged','failed','rolled_back','needs_review','superseded')),
    reason TEXT NOT NULL DEFAULT '',
    notification_state TEXT NOT NULL DEFAULT 'not_required' CHECK(notification_state IN ('not_required','pending','sent','failed')),
    operation_id TEXT NOT NULL,
    write_started INTEGER NOT NULL DEFAULT 0 CHECK(write_started IN (0,1)),
    active INTEGER NOT NULL DEFAULT 1 CHECK(active IN (0,1)),
    evidence_json TEXT NOT NULL DEFAULT '{}',
    created_at TEXT NOT NULL,
    updated_at TEXT NOT NULL
);
CREATE UNIQUE INDEX idx_cert_sync_tasks_active_target ON certificate_sync_tasks(target_id) WHERE active=1;
CREATE INDEX idx_cert_sync_tasks_target_created ON certificate_sync_tasks(target_id, created_at DESC);
CREATE INDEX idx_cert_sync_tasks_cert ON certificate_sync_tasks(certificate_id, created_at DESC);

CREATE TABLE certificate_sync_requests (
    key TEXT PRIMARY KEY NOT NULL,
    action TEXT NOT NULL,
    scope_id TEXT NOT NULL DEFAULT '',
    digest TEXT NOT NULL,
    status INTEGER NOT NULL,
    data_json TEXT NOT NULL DEFAULT '{}',
    created_at TEXT NOT NULL
);

CREATE TABLE certificate_sync_notifications (
    id TEXT PRIMARY KEY NOT NULL,
    task_id TEXT NOT NULL REFERENCES tasks(id) ON DELETE CASCADE,
    certificate_id TEXT NOT NULL,
    server_id TEXT NOT NULL,
    destination_id TEXT NOT NULL,
    status TEXT NOT NULL CHECK(status IN ('pending','sent','failed')),
    next_retry_at TEXT,
    data_json TEXT NOT NULL DEFAULT '{}',
    created_at TEXT NOT NULL,
    updated_at TEXT NOT NULL,
    UNIQUE(task_id, destination_id)
);
CREATE INDEX idx_cert_sync_notifications_due ON certificate_sync_notifications(status, next_retry_at);
