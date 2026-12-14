-- Independent M6 baseline. The application executes this file in one transaction.
CREATE TABLE stackpier_metadata (
    id INTEGER PRIMARY KEY CHECK(id=1),
    format_generation TEXT NOT NULL,
    schema_version INTEGER NOT NULL
);
INSERT INTO stackpier_metadata VALUES (1,'M6',1);

CREATE TABLE system_settings (
    key        TEXT NOT NULL PRIMARY KEY,
    value      TEXT NOT NULL,
    updated_at TEXT NOT NULL
);
CREATE TABLE servers (
    id                   TEXT NOT NULL PRIMARY KEY,
    name                 TEXT NOT NULL,
    host                 TEXT NOT NULL,
    port                 INTEGER NOT NULL DEFAULT 22,
    username             TEXT NOT NULL,
    auth_type            TEXT NOT NULL CHECK(auth_type IN ('password','private_key')),
    ssh_secret           TEXT NOT NULL,
    ssh_passphrase       TEXT NOT NULL DEFAULT '',
    host_key_fingerprint TEXT NOT NULL DEFAULT '',
    use_sudo             INTEGER NOT NULL DEFAULT 0,
    managed_root         TEXT NOT NULL DEFAULT '/opt/stackpier',
    monitor_enabled      INTEGER NOT NULL DEFAULT 1,
    monitor_interval_sec INTEGER NOT NULL DEFAULT 30,
    status               TEXT NOT NULL DEFAULT 'unknown',
    last_error           TEXT NOT NULL DEFAULT '',
    os_info              TEXT NOT NULL DEFAULT '',
    arch                 TEXT NOT NULL DEFAULT '',
    cpu_cores            INTEGER NOT NULL DEFAULT 0,
    memory_total_bytes   INTEGER NOT NULL DEFAULT 0,
    capabilities_json    TEXT NOT NULL DEFAULT '{}',
    observation_generation INTEGER NOT NULL DEFAULT 0,
    last_seen_at         TEXT,
    created_at           TEXT NOT NULL,
    updated_at           TEXT NOT NULL
);
CREATE TRIGGER servers_observation_changed AFTER UPDATE OF status, last_seen_at ON servers
BEGIN
    UPDATE servers SET observation_generation = observation_generation + 1 WHERE id = NEW.id;
END;
CREATE TABLE metric_samples (
    id                   INTEGER PRIMARY KEY AUTOINCREMENT,
    server_id            TEXT NOT NULL REFERENCES servers(id) ON DELETE CASCADE,
    collected_at         TEXT NOT NULL,
    cpu_percent          REAL NOT NULL,
    load_1               REAL NOT NULL,
    load_5               REAL NOT NULL,
    load_15              REAL NOT NULL,
    mem_used_bytes       INTEGER NOT NULL,
    mem_total_bytes      INTEGER NOT NULL,
    disk_used_bytes      INTEGER NOT NULL,
    disk_total_bytes     INTEGER NOT NULL,
    disks_json           TEXT NOT NULL DEFAULT '[]',
    net_rx_bytes_per_sec REAL NOT NULL DEFAULT 0,
    net_tx_bytes_per_sec REAL NOT NULL DEFAULT 0,
    uptime_sec           INTEGER NOT NULL
);

CREATE INDEX idx_metric_samples_server_time
    ON metric_samples(server_id, collected_at DESC);

CREATE TABLE project_templates (
    template_name TEXT NOT NULL PRIMARY KEY,
    latest_version INTEGER,
    deployment_relations_verified INTEGER NOT NULL DEFAULT 1 CHECK(deployment_relations_verified IN (0,1)),
    has_updates INTEGER NOT NULL DEFAULT 0,
    directory_missing INTEGER NOT NULL DEFAULT 0,
    problem TEXT NOT NULL DEFAULT ''
);
CREATE TABLE template_versions (
    template_name TEXT NOT NULL REFERENCES project_templates(template_name) ON DELETE CASCADE,
    version INTEGER NOT NULL,
    previous_version INTEGER,
    manifest_sha256 TEXT NOT NULL,
    state TEXT NOT NULL,
    PRIMARY KEY(template_name,version),
    FOREIGN KEY(template_name,previous_version) REFERENCES template_versions(template_name,version)
);
CREATE TABLE template_operations (
    id TEXT NOT NULL PRIMARY KEY,
    status TEXT NOT NULL,
    progress_json TEXT NOT NULL
);

CREATE TABLE workloads (
    id                TEXT NOT NULL PRIMARY KEY,
    server_id         TEXT NOT NULL REFERENCES servers(id) ON DELETE RESTRICT,
    template_name TEXT NOT NULL REFERENCES project_templates(template_name) ON DELETE RESTRICT,
    deployed_version INTEGER,
    synced_version INTEGER,
    sync_generation INTEGER NOT NULL DEFAULT 0,
    remote_touched INTEGER NOT NULL DEFAULT 0,
    compose_endpoint TEXT NOT NULL DEFAULT '',
    compose_engine_id TEXT NOT NULL DEFAULT '',
    slug              TEXT NOT NULL,
    name              TEXT NOT NULL,
    description       TEXT NOT NULL DEFAULT '',
    type              TEXT NOT NULL CHECK(type IN ('binary','systemd_service','docker_compose','systemd_timer')),
    spec_json         TEXT NOT NULL,
    env_json          TEXT NOT NULL DEFAULT '{}',
    config_revision   INTEGER NOT NULL DEFAULT 1,
    deployed_revision INTEGER NOT NULL DEFAULT 0,
    desired_state     TEXT NOT NULL,
    observed_state    TEXT NOT NULL DEFAULT 'unknown',
    last_synced_at    TEXT,
    created_at        TEXT NOT NULL,
    updated_at        TEXT NOT NULL,
    UNIQUE(server_id, slug),
    UNIQUE(id,template_name),
    FOREIGN KEY(template_name,deployed_version) REFERENCES template_versions(template_name,version),
    FOREIGN KEY(template_name,synced_version) REFERENCES template_versions(template_name,version)
);

CREATE INDEX idx_workloads_server_id ON workloads(server_id);
CREATE INDEX idx_workloads_type ON workloads(type);

CREATE TABLE workload_env_history (
    server_id TEXT NOT NULL REFERENCES servers(id) ON DELETE CASCADE,
    slug TEXT NOT NULL,
    workload_id TEXT NOT NULL,
    revision INTEGER NOT NULL,
    sealed_values BLOB NOT NULL,
    PRIMARY KEY (workload_id, revision)
);
CREATE INDEX workload_env_namespace ON workload_env_history(server_id, slug);
CREATE TABLE tasks (
    id            TEXT NOT NULL PRIMARY KEY,
    server_id     TEXT NOT NULL REFERENCES servers(id) ON DELETE CASCADE,
    workload_id   TEXT REFERENCES workloads(id) ON DELETE SET NULL,
    action        TEXT NOT NULL CHECK(action IN ('deploy','start','stop','restart','remove','trigger')),
    status        TEXT NOT NULL CHECK(status IN ('pending','running','succeeded','failed')),
    template_name TEXT,
    target_version INTEGER,
    config_revision INTEGER,
    sync_failure_stage TEXT NOT NULL DEFAULT '',
    error_details TEXT,
    payload_json  TEXT NOT NULL DEFAULT '{}',
    output        TEXT NOT NULL DEFAULT '',
    error_code    TEXT NOT NULL DEFAULT '',
    error_message TEXT NOT NULL DEFAULT '',
    started_at    TEXT,
    finished_at   TEXT,
    created_at    TEXT NOT NULL,
    UNIQUE(id,template_name)
);

CREATE UNIQUE INDEX idx_tasks_active_workload
    ON tasks(workload_id)
    WHERE workload_id IS NOT NULL AND status IN ('pending', 'running');

CREATE INDEX idx_tasks_workload_created ON tasks(workload_id, created_at DESC);
CREATE INDEX idx_tasks_server_created ON tasks(server_id, created_at DESC);
CREATE INDEX idx_tasks_status_created ON tasks(status, created_at ASC);

CREATE TABLE task_executions (
    task_id     TEXT NOT NULL PRIMARY KEY REFERENCES tasks(id) ON DELETE CASCADE,
    workload_id TEXT NOT NULL,
    input_json  TEXT NOT NULL,
    created_at  TEXT NOT NULL
);

CREATE TABLE task_version_refs (
    task_id TEXT NOT NULL,
    template_name TEXT NOT NULL,
    version INTEGER NOT NULL,
    PRIMARY KEY(task_id,template_name,version),
    FOREIGN KEY(task_id,template_name) REFERENCES tasks(id,template_name) ON DELETE RESTRICT,
    FOREIGN KEY(template_name,version) REFERENCES template_versions(template_name,version) ON DELETE RESTRICT
);
CREATE TABLE recovery_version_refs (
    workload_id TEXT NOT NULL,
    template_name TEXT NOT NULL,
    version INTEGER NOT NULL,
    PRIMARY KEY(workload_id,template_name,version),
    FOREIGN KEY(workload_id,template_name) REFERENCES workloads(id,template_name) ON DELETE RESTRICT,
    FOREIGN KEY(template_name,version) REFERENCES template_versions(template_name,version) ON DELETE RESTRICT
);

CREATE TABLE compose_volume_origins (
    workload_id TEXT NOT NULL PRIMARY KEY REFERENCES workloads(id) ON DELETE CASCADE,
    endpoint    TEXT NOT NULL,
    engine_id   TEXT NOT NULL,
    complete    INTEGER NOT NULL CHECK(complete IN (0,1)),
    CHECK(complete=0 OR (endpoint<>'' AND engine_id<>''))
);

CREATE TABLE compose_volume_attempts (
    workload_id TEXT NOT NULL REFERENCES workloads(id) ON DELETE CASCADE,
    attempt_id  TEXT NOT NULL CHECK(attempt_id<>''),
    endpoint    TEXT NOT NULL CHECK(endpoint<>''),
    engine_id   TEXT NOT NULL CHECK(engine_id<>''),
    revision    INTEGER NOT NULL CHECK(revision>=1),
    confirmed   INTEGER NOT NULL DEFAULT 0 CHECK(confirmed IN (0,1)),
    PRIMARY KEY(workload_id,attempt_id)
);
CREATE TABLE compose_volume_items (
    workload_id  TEXT NOT NULL,
    attempt_id   TEXT NOT NULL,
    logical_name TEXT NOT NULL CHECK(logical_name<>''),
    actual_name  TEXT NOT NULL CHECK(actual_name<>''),
    role         TEXT NOT NULL CHECK(role IN ('managed','external')),
    instance     TEXT NOT NULL DEFAULT '',
    PRIMARY KEY(workload_id,attempt_id,logical_name),
    FOREIGN KEY(workload_id,attempt_id) REFERENCES compose_volume_attempts(workload_id,attempt_id) ON DELETE CASCADE
);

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

CREATE VIEW docker_successful_volume_declarations AS
SELECT d.*,i.actual_name AS name FROM docker_successful_volume_deploys d
JOIN compose_volume_items i ON i.workload_id=d.workload_id AND i.attempt_id=d.task_id
WHERE i.role='managed';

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

CREATE TABLE compose_deployed_mounts (
    workload_id TEXT NOT NULL,
    server_id TEXT NOT NULL,
    endpoint TEXT NOT NULL,
    engine_id TEXT NOT NULL,
    container_id TEXT NOT NULL,
    destination TEXT NOT NULL,
    name TEXT NOT NULL,
    read_only INTEGER NOT NULL CHECK(read_only IN (0,1)),
    PRIMARY KEY(workload_id,server_id,endpoint,engine_id,container_id,destination),
    FOREIGN KEY(workload_id,server_id,endpoint,engine_id,container_id)
        REFERENCES compose_deployed_containers(workload_id,server_id,endpoint,engine_id,container_id)
        ON DELETE CASCADE
) WITHOUT ROWID;
CREATE TABLE compose_engine_history (
    server_id TEXT NOT NULL REFERENCES servers(id) ON DELETE CASCADE,
    endpoint  TEXT NOT NULL CHECK(endpoint <> ''),
    engine_id TEXT NOT NULL CHECK(engine_id <> ''),
    PRIMARY KEY (server_id, endpoint, engine_id)
) WITHOUT ROWID;

CREATE TRIGGER compose_engine_history_workload_insert AFTER INSERT ON workloads
WHEN NEW.type = 'docker_compose' AND NEW.compose_endpoint <> '' AND NEW.compose_engine_id <> ''
BEGIN
    INSERT OR IGNORE INTO compose_engine_history(server_id, endpoint, engine_id)
    VALUES (NEW.server_id, NEW.compose_endpoint, NEW.compose_engine_id);
END;

CREATE TRIGGER compose_engine_history_workload_update AFTER UPDATE OF compose_endpoint, compose_engine_id ON workloads
WHEN NEW.type = 'docker_compose' AND NEW.compose_endpoint <> '' AND NEW.compose_engine_id <> ''
BEGIN
    INSERT OR IGNORE INTO compose_engine_history(server_id, endpoint, engine_id)
    VALUES (NEW.server_id, NEW.compose_endpoint, NEW.compose_engine_id);
END;

CREATE TRIGGER compose_engine_history_origin_insert AFTER INSERT ON compose_volume_origins
WHEN NEW.endpoint <> '' AND NEW.engine_id <> ''
BEGIN
    INSERT OR IGNORE INTO compose_engine_history(server_id, endpoint, engine_id)
    SELECT server_id, NEW.endpoint, NEW.engine_id FROM workloads WHERE id = NEW.workload_id;
END;

CREATE TRIGGER compose_engine_history_origin_update AFTER UPDATE OF endpoint, engine_id ON compose_volume_origins
WHEN NEW.endpoint <> '' AND NEW.engine_id <> ''
BEGIN
    INSERT OR IGNORE INTO compose_engine_history(server_id, endpoint, engine_id)
    SELECT server_id, NEW.endpoint, NEW.engine_id FROM workloads WHERE id = NEW.workload_id;
END;

CREATE TRIGGER compose_engine_history_attempt_insert AFTER INSERT ON compose_volume_attempts
WHEN NEW.endpoint <> '' AND NEW.engine_id <> ''
BEGIN
    INSERT OR IGNORE INTO compose_engine_history(server_id, endpoint, engine_id)
    SELECT server_id, NEW.endpoint, NEW.engine_id FROM workloads WHERE id = NEW.workload_id;
END;
