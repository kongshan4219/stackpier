-- The last successfully published deployment's service targets. Unlike the
-- independent inventory below this model belongs to, and dies with, its workload.
-- Deliberately empty on upgrade: 011 cannot reconstruct these bindings.
CREATE TABLE compose_deployed_volume_bindings (
    workload_id TEXT NOT NULL REFERENCES workloads(id) ON DELETE CASCADE,
    endpoint TEXT NOT NULL,
    engine_id TEXT NOT NULL,
    revision INTEGER NOT NULL,
    service TEXT NOT NULL,
    target TEXT NOT NULL,
    name TEXT NOT NULL,
    read_only INTEGER NOT NULL CHECK(read_only IN (0,1)),
    PRIMARY KEY(workload_id,service,target)
);

-- Successful staging task IDs identify project container config_files. Keep
-- all deployments (including models with no volume declarations) for the
-- workload's lifetime; pruning task history must not revoke these facts.
CREATE TABLE compose_volume_deploy_sources (
    workload_id TEXT NOT NULL REFERENCES workloads(id) ON DELETE CASCADE,
    server_id TEXT NOT NULL,
    endpoint TEXT NOT NULL,
    engine_id TEXT NOT NULL,
    task_id TEXT NOT NULL,
    PRIMARY KEY(workload_id,server_id,endpoint,engine_id,task_id)
) WITHOUT ROWID;

-- Actual full IDs (also for containers without volumes) in the latest
-- successful deployment sample. 011 has no container observations to import.
-- sample_task_id identifies the publishing action, not necessarily the
-- creator of a retained container. The parent is installed by its terminal
-- success trigger, later in the same transaction, and survives task pruning.
CREATE TABLE compose_deployed_containers (
    workload_id TEXT NOT NULL,
    server_id TEXT NOT NULL,
    endpoint TEXT NOT NULL,
    engine_id TEXT NOT NULL,
    container_id TEXT NOT NULL CHECK(length(container_id)=64 AND container_id NOT GLOB '*[^0-9a-f]*'),
    sample_task_id TEXT NOT NULL,
    PRIMARY KEY(workload_id,server_id,endpoint,engine_id,container_id),
    FOREIGN KEY(workload_id,server_id,endpoint,engine_id,sample_task_id)
        REFERENCES compose_volume_deploy_sources(workload_id,server_id,endpoint,engine_id,task_id)
        ON DELETE CASCADE DEFERRABLE INITIALLY DEFERRED
) WITHOUT ROWID;

-- A declaration can qualify (or permanently disqualify) a name, but only an
-- observed project container mount creates an inventory resource. Names are
-- scoped to the server registration AND bound endpoint/Engine, not instances.
CREATE TABLE docker_volume_roles (
    server_id TEXT NOT NULL REFERENCES servers(id) ON DELETE CASCADE,
    endpoint TEXT NOT NULL,
    engine_id TEXT NOT NULL,
    name TEXT NOT NULL,
    role TEXT NOT NULL CHECK(role IN ('managed','external')),
    PRIMARY KEY(server_id,endpoint,engine_id,name,role)
) WITHOUT ROWID;

CREATE TABLE docker_volumes (
    id TEXT NOT NULL PRIMARY KEY,
    server_id TEXT NOT NULL REFERENCES servers(id) ON DELETE CASCADE,
    endpoint TEXT NOT NULL,
    engine_id TEXT NOT NULL,
    name TEXT NOT NULL,
    first_seen_at TEXT NOT NULL,
    last_seen_at TEXT NOT NULL,
    state TEXT NOT NULL CHECK(state IN ('in_use','unused','absent','unknown')),
    state_at TEXT NOT NULL,
    last_checked_at TEXT NOT NULL DEFAULT '',
    last_checked_state TEXT NOT NULL DEFAULT '',
    -- A later positive global check need not be *this* project's container.
    -- Never resurrect an old mount disproved by an intervening negative check.
    last_no_refs_at TEXT NOT NULL DEFAULT '',
    UNIQUE(server_id,endpoint,engine_id,name)
);

-- This watermark, unlike the historical users below, is intentionally live.
-- Even an empty complete project scan supersedes an older list of mounts.
CREATE TABLE docker_volume_mount_scans (
    workload_id TEXT NOT NULL REFERENCES workloads(id) ON DELETE CASCADE,
    endpoint TEXT NOT NULL,
    engine_id TEXT NOT NULL,
    scanned_at TEXT NOT NULL,
    PRIMARY KEY(workload_id,endpoint,engine_id)
) WITHOUT ROWID;
CREATE TABLE docker_volume_mounts (
    volume_id TEXT NOT NULL REFERENCES docker_volumes(id) ON DELETE CASCADE,
    workload_id TEXT NOT NULL,
    workload_slug TEXT NOT NULL,
    workload_name TEXT NOT NULL,
    project_name TEXT NOT NULL,
    container_id TEXT NOT NULL,
    destination TEXT NOT NULL,
    read_only INTEGER NOT NULL CHECK(read_only IN (0,1)),
    first_seen_at TEXT NOT NULL,
    last_seen_at TEXT NOT NULL,
    PRIMARY KEY(volume_id,workload_id,project_name,container_id,destination,read_only)
) WITHOUT ROWID;
CREATE TABLE docker_volume_delete_results (
    id INTEGER PRIMARY KEY,
    volume_id TEXT NOT NULL REFERENCES docker_volumes(id) ON DELETE CASCADE,
    result TEXT NOT NULL CHECK(result IN ('deleted','in_use','absent','unknown','failed')),
    recorded_at TEXT NOT NULL
);
CREATE INDEX idx_docker_volume_delete_latest ON docker_volume_delete_results(volume_id,recorded_at DESC,id DESC);

-- Use the attempt's binding, never the workload's current Engine. A live
-- Engine acknowledgement alone (011 confirmed) is NOT deployment success.
CREATE VIEW docker_successful_volume_deploys AS
SELECT w.id AS workload_id,t.server_id,a.endpoint,a.engine_id,t.id AS task_id
FROM tasks t JOIN workloads w ON w.id=t.workload_id AND w.server_id=t.server_id
JOIN compose_volume_attempts a ON a.workload_id=w.id AND a.attempt_id=t.id
WHERE w.type='docker_compose' AND t.action='deploy' AND t.status='succeeded' AND a.confirmed=1;
INSERT INTO compose_volume_deploy_sources(workload_id,server_id,endpoint,engine_id,task_id)
SELECT workload_id,server_id,endpoint,engine_id,task_id FROM docker_successful_volume_deploys;

CREATE VIEW docker_successful_volume_declarations AS
SELECT d.*,i.actual_name AS name FROM docker_successful_volume_deploys d
JOIN compose_volume_items i ON i.workload_id=d.workload_id AND i.attempt_id=d.task_id
WHERE i.role='managed';
INSERT OR IGNORE INTO docker_volume_roles
SELECT server_id,endpoint,engine_id,name,'managed' FROM docker_successful_volume_declarations;
INSERT OR IGNORE INTO docker_volume_roles
SELECT w.server_id,a.endpoint,a.engine_id,i.actual_name,'external'
FROM compose_volume_items i JOIN compose_volume_attempts a USING(workload_id,attempt_id)
JOIN workloads w ON w.id=a.workload_id WHERE i.role='external';

CREATE TRIGGER docker_volume_prepare_external AFTER INSERT ON compose_volume_items WHEN NEW.role='external'
BEGIN
    INSERT OR IGNORE INTO docker_volume_roles
    SELECT w.server_id,a.endpoint,a.engine_id,NEW.actual_name,'external'
    FROM compose_volume_attempts a JOIN workloads w ON w.id=a.workload_id
    WHERE a.workload_id=NEW.workload_id AND a.attempt_id=NEW.attempt_id;
END;
-- The task worker runs OnCompleteTx BEFORE setting terminal status. Gate the
-- positive evidence on that final update so a failed/rolled-back callback,
-- interrupted run or confirmed action that failed publication grants nothing.
CREATE TRIGGER docker_volume_deploy_succeeded AFTER UPDATE OF status ON tasks
WHEN NEW.action='deploy' AND NEW.status='succeeded' AND OLD.status<>'succeeded'
BEGIN
    INSERT INTO compose_volume_deploy_sources(workload_id,server_id,endpoint,engine_id,task_id)
    SELECT workload_id,server_id,endpoint,engine_id,task_id FROM docker_successful_volume_deploys WHERE task_id=NEW.id;
    INSERT OR IGNORE INTO docker_volume_roles
    SELECT server_id,endpoint,engine_id,name,'managed' FROM docker_successful_volume_declarations WHERE task_id=NEW.id;
END;

-- 011 clients ignore unknown schema_migrations rows. Fence even connections
-- that stayed open across upgrade; do not use a marker stored in main. 010
-- and earlier clients are still fenced by the original 011 triggers.
CREATE VIEW docker_inventory_legacy_writer AS SELECT 1 WHERE NOT EXISTS(
    SELECT 1 FROM pragma_table_list WHERE schema='temp' AND type='table' AND name='stackpier_writer_012');
CREATE TRIGGER compose_workload_insert_012 BEFORE INSERT ON workloads
WHEN NEW.type='docker_compose' AND EXISTS(SELECT 1 FROM docker_inventory_legacy_writer)
BEGIN SELECT RAISE(ABORT,'Compose workloads require a migration 011/012 writer'); END;
CREATE TRIGGER compose_workload_update_012 BEFORE UPDATE ON workloads
WHEN (OLD.type='docker_compose' OR NEW.type='docker_compose') AND EXISTS(SELECT 1 FROM docker_inventory_legacy_writer)
BEGIN SELECT RAISE(ABORT,'Compose workloads require a migration 011/012 writer'); END;
CREATE TRIGGER compose_workload_delete_012 BEFORE DELETE ON workloads
WHEN OLD.type='docker_compose' AND EXISTS(SELECT 1 FROM docker_inventory_legacy_writer)
BEGIN SELECT RAISE(ABORT,'Compose workloads require a migration 011/012 writer'); END;
CREATE TRIGGER compose_task_insert_012 BEFORE INSERT ON tasks
WHEN EXISTS(SELECT 1 FROM workloads WHERE id=NEW.workload_id AND type='docker_compose') AND EXISTS(SELECT 1 FROM docker_inventory_legacy_writer)
BEGIN SELECT RAISE(ABORT,'Compose tasks require a migration 011/012 writer'); END;
CREATE TRIGGER compose_task_update_012 BEFORE UPDATE ON tasks
WHEN EXISTS(SELECT 1 FROM workloads WHERE id IN (OLD.workload_id,NEW.workload_id) AND type='docker_compose') AND EXISTS(SELECT 1 FROM docker_inventory_legacy_writer)
BEGIN SELECT RAISE(ABORT,'Compose tasks require a migration 011/012 writer'); END;
-- Also fence Prepare and Confirm of an already-claimed 011 task, independent
-- of whether they happen to modify the workload row.
CREATE TRIGGER compose_attempt_insert_012 BEFORE INSERT ON compose_volume_attempts
WHEN EXISTS(SELECT 1 FROM docker_inventory_legacy_writer)
BEGIN SELECT RAISE(ABORT,'Compose evidence requires a migration 012 writer'); END;
CREATE TRIGGER compose_attempt_update_012 BEFORE UPDATE ON compose_volume_attempts
WHEN EXISTS(SELECT 1 FROM docker_inventory_legacy_writer)
BEGIN SELECT RAISE(ABORT,'Compose evidence requires a migration 012 writer'); END;
CREATE TRIGGER docker_inventory_server_delete BEFORE DELETE ON servers
WHEN EXISTS(SELECT 1 FROM docker_inventory_legacy_writer) AND
    (EXISTS(SELECT 1 FROM docker_volumes WHERE server_id=OLD.id) OR EXISTS(SELECT 1 FROM docker_volume_roles WHERE server_id=OLD.id))
BEGIN SELECT RAISE(ABORT,'Volume inventory deletion requires a migration 012 writer'); END;
