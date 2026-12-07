-- Persist server-scoped Compose Engine bindings across removal of the last
-- bind-only Compose workload, and record deployed binary config_files paths so
-- historical mapping target deletion cannot remove active deployment artifacts.

ALTER TABLE workloads ADD COLUMN deployed_config_paths_json TEXT;

-- Backfill deployed binary config_files paths only when spec_json matches the
-- currently deployed revision; workloads with pending edits stay NULL (fail-closed).
UPDATE workloads
SET deployed_config_paths_json = COALESCE(
    (
        SELECT json_group_array(json_extract(je.value, '$.path'))
        FROM json_each(workloads.spec_json, '$.config_files') AS je
        WHERE json_type(je.value, '$.path') = 'text'
          AND json_extract(je.value, '$.path') <> ''
    ),
    '[]'
)
WHERE type = 'binary'
  AND deployed_revision > 0
  AND config_revision = deployed_revision
  AND json_valid(spec_json)
  AND (
      json_type(spec_json, '$.config_files') IS NULL
      OR (
          json_type(spec_json, '$.config_files') = 'array'
          AND NOT EXISTS (
              SELECT 1
              FROM json_each(workloads.spec_json, '$.config_files') AS bad
              WHERE json_type(bad.value, '$.path') <> 'text'
                 OR json_extract(bad.value, '$.path') = ''
          )
      )
  );

CREATE TABLE compose_engine_history (
    server_id TEXT NOT NULL REFERENCES servers(id) ON DELETE CASCADE,
    endpoint  TEXT NOT NULL CHECK(endpoint <> ''),
    engine_id TEXT NOT NULL CHECK(engine_id <> ''),
    PRIMARY KEY (server_id, endpoint, engine_id)
) WITHOUT ROWID;

INSERT OR IGNORE INTO compose_engine_history (server_id, endpoint, engine_id)
SELECT server_id, compose_endpoint, compose_engine_id
FROM workloads
WHERE type = 'docker_compose'
  AND compose_endpoint <> ''
  AND compose_engine_id <> '';

INSERT OR IGNORE INTO compose_engine_history (server_id, endpoint, engine_id)
SELECT w.server_id, o.endpoint, o.engine_id
FROM compose_volume_origins o
JOIN workloads w ON w.id = o.workload_id
WHERE o.endpoint <> '' AND o.engine_id <> '';

INSERT OR IGNORE INTO compose_engine_history (server_id, endpoint, engine_id)
SELECT w.server_id, a.endpoint, a.engine_id
FROM compose_volume_attempts a
JOIN workloads w ON w.id = a.workload_id
WHERE a.endpoint <> '' AND a.engine_id <> '';

INSERT OR IGNORE INTO compose_engine_history (server_id, endpoint, engine_id)
SELECT server_id, endpoint, engine_id
FROM docker_volumes
WHERE endpoint <> '' AND engine_id <> '';

INSERT OR IGNORE INTO compose_engine_history (server_id, endpoint, engine_id)
SELECT server_id, endpoint, engine_id
FROM docker_volume_roles
WHERE endpoint <> '' AND engine_id <> '';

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

-- If an older writer updates a binary workload's deployed_revision without updating
-- deployed_config_paths_json, invalidate the column to NULL so deletion fails closed.
CREATE TRIGGER binary_deployed_config_paths_invalidate_015
AFTER UPDATE OF deployed_revision ON workloads
WHEN NEW.type = 'binary'
  AND NEW.deployed_revision <> OLD.deployed_revision
  AND NEW.deployed_config_paths_json IS OLD.deployed_config_paths_json
BEGIN
    UPDATE workloads SET deployed_config_paths_json = NULL WHERE id = NEW.id;
END;

-- Fence pre-014 legacy writers from altering/deleting compose_engine_history or dropping
-- a server that still retains Compose Engine evidence. Additive inserts via triggers stay
-- allowed so older Compose writers cannot silently omit Engine evidence.
CREATE TRIGGER compose_engine_history_update_015 BEFORE UPDATE ON compose_engine_history
WHEN EXISTS(SELECT 1 FROM mapping_legacy_writer)
BEGIN
    SELECT RAISE(ABORT, 'Compose engine history requires a migration 014 writer');
END;

CREATE TRIGGER compose_engine_history_delete_015 BEFORE DELETE ON compose_engine_history
WHEN EXISTS(SELECT 1 FROM mapping_legacy_writer)
BEGIN
    SELECT RAISE(ABORT, 'Compose engine history requires a migration 014 writer');
END;

CREATE TRIGGER compose_engine_history_server_delete_015 BEFORE DELETE ON servers
WHEN EXISTS(SELECT 1 FROM mapping_legacy_writer)
 AND EXISTS(SELECT 1 FROM compose_engine_history WHERE server_id = OLD.id)
BEGIN
    SELECT RAISE(ABORT, 'Server deletion with Compose engine history requires a migration 012/014 writer');
END;
