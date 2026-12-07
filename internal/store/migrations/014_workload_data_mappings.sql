-- M5: Workload data mappings, persistent mapping target history, and task sync results.
-- Existing workloads default to '{}' with no synthetic mapping target records created.
ALTER TABLE workloads ADD COLUMN data_mappings_json TEXT NOT NULL DEFAULT '{}';

ALTER TABLE tasks ADD COLUMN sync_failure_stage TEXT NOT NULL DEFAULT ''
    CHECK(sync_failure_stage IN ('', 'prepare', 'sync', 'deploy_workload'));

CREATE TABLE workload_mapping_targets (
    id                 TEXT PRIMARY KEY,
    server_id          TEXT NOT NULL REFERENCES servers(id) ON DELETE CASCADE,
    target_path        TEXT NOT NULL CHECK(target_path <> ''),
    kind               TEXT NOT NULL CHECK(kind IN ('file', 'directory')),
    workload_slug      TEXT NOT NULL CHECK(workload_slug <> ''),
    sync_state         TEXT NOT NULL DEFAULT 'configured_only' CHECK(sync_state IN ('configured_only', 'synced', 'unknown')),
    first_seen_at      TEXT NOT NULL,
    last_synced_at     TEXT,
    last_delete_result TEXT NOT NULL DEFAULT '' CHECK(last_delete_result IN ('', 'deleted', 'absent', 'conflict', 'unknown', 'failed')),
    last_delete_at     TEXT,
    UNIQUE(server_id, target_path)
);

CREATE INDEX idx_workload_mapping_targets_server_slug
    ON workload_mapping_targets(server_id, workload_slug);

-- workload_id is intentionally not a cascading foreign key so mapping target
-- reference history survives workload removal and ?force_local=true deletion.
CREATE TABLE workload_mapping_refs (
    target_id     TEXT NOT NULL REFERENCES workload_mapping_targets(id) ON DELETE CASCADE,
    workload_id   TEXT NOT NULL CHECK(workload_id <> ''),
    workload_slug TEXT NOT NULL CHECK(workload_slug <> ''),
    workload_name TEXT NOT NULL DEFAULT '',
    raw_mapping   TEXT NOT NULL CHECK(raw_mapping <> ''),
    active        INTEGER NOT NULL DEFAULT 1 CHECK(active IN (0, 1)),
    detached      INTEGER NOT NULL DEFAULT 0 CHECK(detached IN (0, 1)),
    updated_at    TEXT NOT NULL,
    PRIMARY KEY (target_id, workload_id)
);

CREATE INDEX idx_workload_mapping_refs_workload
    ON workload_mapping_refs(workload_id);

CREATE TABLE task_mapping_results (
    task_id     TEXT NOT NULL REFERENCES tasks(id) ON DELETE CASCADE,
    seq         INTEGER NOT NULL CHECK(seq >= 0),
    target_path TEXT NOT NULL CHECK(target_path <> ''),
    kind        TEXT NOT NULL CHECK(kind IN ('file', 'directory')),
    raw_mapping TEXT NOT NULL CHECK(raw_mapping <> ''),
    result      TEXT NOT NULL CHECK(result IN ('confirmed', 'unknown', 'not_started')),
    updated_at  TEXT NOT NULL,
    PRIMARY KEY (task_id, target_path)
);

CREATE INDEX idx_task_mapping_results_task_seq
    ON task_mapping_results(task_id, seq ASC);

-- Legacy writer downgrade protection: older binaries ignore unknown schema_migrations
-- entries and would bypass diff-based safe uninstall, same-slug residual rejection,
-- and mapping history constraints. Require connection-local temp.stackpier_writer_014.
CREATE VIEW mapping_legacy_writer AS
SELECT 1 WHERE NOT EXISTS (
    SELECT 1 FROM pragma_table_list
    WHERE schema = 'temp' AND type = 'table' AND name = 'stackpier_writer_014'
);

CREATE TRIGGER mapping_workload_insert_014 BEFORE INSERT ON workloads
WHEN EXISTS(SELECT 1 FROM mapping_legacy_writer) AND (
    NEW.data_mappings_json NOT IN ('', '{}')
    OR EXISTS(
        SELECT 1 FROM workload_mapping_targets t
        WHERE t.server_id = NEW.server_id AND t.workload_slug = NEW.slug
    )
)
BEGIN
    SELECT RAISE(ABORT, 'Workload data mappings and residual namespace protection require a migration 014 writer');
END;

CREATE TRIGGER mapping_workload_update_014 BEFORE UPDATE ON workloads
WHEN EXISTS(SELECT 1 FROM mapping_legacy_writer) AND (
    OLD.data_mappings_json NOT IN ('', '{}')
    OR NEW.data_mappings_json NOT IN ('', '{}')
    OR EXISTS(SELECT 1 FROM workload_mapping_refs r WHERE r.workload_id = OLD.id)
    OR EXISTS(
        SELECT 1 FROM workload_mapping_targets t
        WHERE t.server_id = OLD.server_id AND t.workload_slug = OLD.slug
    )
    OR EXISTS(
        SELECT 1 FROM workload_mapping_targets t
        WHERE t.server_id = NEW.server_id AND t.workload_slug = NEW.slug
    )
)
BEGIN
    SELECT RAISE(ABORT, 'Workload data mappings require a migration 014 writer');
END;

CREATE TRIGGER mapping_workload_delete_014 BEFORE DELETE ON workloads
WHEN EXISTS(SELECT 1 FROM mapping_legacy_writer) AND (
    OLD.data_mappings_json NOT IN ('', '{}')
    OR EXISTS(SELECT 1 FROM workload_mapping_refs r WHERE r.workload_id = OLD.id)
    OR EXISTS(
        SELECT 1 FROM workload_mapping_targets t
        WHERE t.server_id = OLD.server_id AND t.workload_slug = OLD.slug
    )
)
BEGIN
    SELECT RAISE(ABORT, 'Workload data mappings require a migration 014 writer');
END;

CREATE TRIGGER mapping_task_insert_014 BEFORE INSERT ON tasks
WHEN EXISTS(SELECT 1 FROM mapping_legacy_writer) AND (
    NEW.sync_failure_stage <> ''
    OR EXISTS(
        SELECT 1 FROM workloads w
        WHERE w.id = NEW.workload_id AND (
            w.data_mappings_json NOT IN ('', '{}')
            OR EXISTS(SELECT 1 FROM workload_mapping_refs r WHERE r.workload_id = w.id)
            OR EXISTS(SELECT 1 FROM workload_mapping_targets t WHERE t.server_id = w.server_id AND t.workload_slug = w.slug)
        )
    )
)
BEGIN
    SELECT RAISE(ABORT, 'Tasks for mapped workloads require a migration 014 writer');
END;

CREATE TRIGGER mapping_task_update_014 BEFORE UPDATE ON tasks
WHEN EXISTS(SELECT 1 FROM mapping_legacy_writer) AND (
    OLD.sync_failure_stage <> ''
    OR NEW.sync_failure_stage <> ''
    OR EXISTS(SELECT 1 FROM task_mapping_results mr WHERE mr.task_id = OLD.id)
    OR EXISTS(
        SELECT 1 FROM workloads w
        WHERE w.id IN (OLD.workload_id, NEW.workload_id) AND (
            w.data_mappings_json NOT IN ('', '{}')
            OR EXISTS(SELECT 1 FROM workload_mapping_refs r WHERE r.workload_id = w.id)
            OR EXISTS(SELECT 1 FROM workload_mapping_targets t WHERE t.server_id = w.server_id AND t.workload_slug = w.slug)
        )
    )
)
BEGIN
    SELECT RAISE(ABORT, 'Tasks for mapped workloads require a migration 014 writer');
END;

CREATE TRIGGER mapping_targets_insert_014 BEFORE INSERT ON workload_mapping_targets
WHEN EXISTS(SELECT 1 FROM mapping_legacy_writer)
BEGIN
    SELECT RAISE(ABORT, 'Mapping targets require a migration 014 writer');
END;

CREATE TRIGGER mapping_targets_update_014 BEFORE UPDATE ON workload_mapping_targets
WHEN EXISTS(SELECT 1 FROM mapping_legacy_writer)
BEGIN
    SELECT RAISE(ABORT, 'Mapping targets require a migration 014 writer');
END;

CREATE TRIGGER mapping_targets_delete_014 BEFORE DELETE ON workload_mapping_targets
WHEN EXISTS(SELECT 1 FROM mapping_legacy_writer)
BEGIN
    SELECT RAISE(ABORT, 'Mapping targets require a migration 014 writer');
END;

CREATE TRIGGER mapping_refs_insert_014 BEFORE INSERT ON workload_mapping_refs
WHEN EXISTS(SELECT 1 FROM mapping_legacy_writer)
BEGIN
    SELECT RAISE(ABORT, 'Mapping refs require a migration 014 writer');
END;

CREATE TRIGGER mapping_refs_update_014 BEFORE UPDATE ON workload_mapping_refs
WHEN EXISTS(SELECT 1 FROM mapping_legacy_writer)
BEGIN
    SELECT RAISE(ABORT, 'Mapping refs require a migration 014 writer');
END;

CREATE TRIGGER mapping_refs_delete_014 BEFORE DELETE ON workload_mapping_refs
WHEN EXISTS(SELECT 1 FROM mapping_legacy_writer)
BEGIN
    SELECT RAISE(ABORT, 'Mapping refs require a migration 014 writer');
END;

CREATE TRIGGER task_mapping_results_insert_014 BEFORE INSERT ON task_mapping_results
WHEN EXISTS(SELECT 1 FROM mapping_legacy_writer)
BEGIN
    SELECT RAISE(ABORT, 'Task mapping results require a migration 014 writer');
END;

CREATE TRIGGER task_mapping_results_update_014 BEFORE UPDATE ON task_mapping_results
WHEN EXISTS(SELECT 1 FROM mapping_legacy_writer)
BEGIN
    SELECT RAISE(ABORT, 'Task mapping results require a migration 014 writer');
END;

CREATE TRIGGER task_mapping_results_delete_014 BEFORE DELETE ON task_mapping_results
WHEN EXISTS(SELECT 1 FROM mapping_legacy_writer)
BEGIN
    SELECT RAISE(ABORT, 'Task mapping results require a migration 014 writer');
END;

CREATE TRIGGER mapping_server_delete_014 BEFORE DELETE ON servers
WHEN EXISTS(SELECT 1 FROM mapping_legacy_writer)
 AND EXISTS(SELECT 1 FROM workload_mapping_targets WHERE server_id = OLD.id)
BEGIN
    SELECT RAISE(ABORT, 'Server deletion with mapping history requires a migration 014 writer');
END;
