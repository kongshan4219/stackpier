-- Existing records (even seemingly untouched drafts) have no verified history.
CREATE TABLE compose_volume_origins (
    workload_id TEXT NOT NULL PRIMARY KEY REFERENCES workloads(id) ON DELETE CASCADE,
    endpoint    TEXT NOT NULL,
    engine_id   TEXT NOT NULL,
    complete    INTEGER NOT NULL CHECK(complete IN (0,1)),
    CHECK(complete=0 OR (endpoint<>'' AND engine_id<>''))
);
INSERT INTO compose_volume_origins(workload_id,endpoint,engine_id,complete)
SELECT id,compose_endpoint,compose_engine_id,0 FROM workloads WHERE type='docker_compose';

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

-- 010 ignores unknown migration versions. Fence its writes, including a worker
-- claiming a task that was queued by a different binary. The marker lives only
-- on the new writer's physical connection and does not survive closing it.
CREATE VIEW compose_legacy_writer AS
SELECT 1 WHERE NOT EXISTS (SELECT 1 FROM pragma_table_list
    WHERE schema='temp' AND type='table' AND name='stackpier_writer_011');

CREATE TRIGGER compose_workload_insert_011 BEFORE INSERT ON workloads
WHEN NEW.type='docker_compose' AND EXISTS(SELECT 1 FROM compose_legacy_writer)
BEGIN SELECT RAISE(ABORT,'Compose workloads require a migration 011 writer'); END;
CREATE TRIGGER compose_workload_update_011 BEFORE UPDATE ON workloads
WHEN (OLD.type='docker_compose' OR NEW.type='docker_compose') AND EXISTS(SELECT 1 FROM compose_legacy_writer)
BEGIN SELECT RAISE(ABORT,'Compose workloads require a migration 011 writer'); END;
CREATE TRIGGER compose_workload_delete_011 BEFORE DELETE ON workloads
WHEN OLD.type='docker_compose' AND EXISTS(SELECT 1 FROM compose_legacy_writer)
BEGIN SELECT RAISE(ABORT,'Compose workloads require a migration 011 writer'); END;

CREATE TRIGGER compose_task_insert_011 BEFORE INSERT ON tasks
WHEN EXISTS(SELECT 1 FROM workloads WHERE id=NEW.workload_id AND type='docker_compose')
 AND EXISTS(SELECT 1 FROM compose_legacy_writer)
BEGIN SELECT RAISE(ABORT,'Compose tasks require a migration 011 writer'); END;
CREATE TRIGGER compose_task_claim_011 BEFORE UPDATE OF status ON tasks
WHEN NEW.status='running' AND EXISTS(SELECT 1 FROM workloads WHERE id=NEW.workload_id AND type='docker_compose')
 AND EXISTS(SELECT 1 FROM compose_legacy_writer)
BEGIN SELECT RAISE(ABORT,'Compose tasks require a migration 011 writer'); END;
