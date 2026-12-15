-- Version 6 adds the internal backup action. Keep column order and the
-- composite key referenced by task_version_refs from the UUID migration.
CREATE TABLE tasks_v6 (
    id TEXT NOT NULL PRIMARY KEY,
    server_id TEXT NOT NULL REFERENCES servers(id) ON DELETE CASCADE,
    workload_id TEXT REFERENCES workloads(id) ON DELETE SET NULL,
    action TEXT NOT NULL CHECK(action IN ('deploy','start','stop','restart','remove','trigger','backup')),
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
INSERT INTO tasks_v6 SELECT * FROM tasks;
DROP TRIGGER docker_volume_deploy_succeeded;
DROP VIEW docker_successful_volume_declarations;
DROP VIEW docker_successful_volume_deploys;
DROP TABLE tasks;
ALTER TABLE tasks_v6 RENAME TO tasks;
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
