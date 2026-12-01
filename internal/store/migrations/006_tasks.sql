CREATE TABLE IF NOT EXISTS tasks (
    id            TEXT PRIMARY KEY,
    server_id     TEXT NOT NULL REFERENCES servers(id) ON DELETE CASCADE,
    workload_id   TEXT REFERENCES workloads(id) ON DELETE SET NULL,
    action        TEXT NOT NULL CHECK(action IN ('deploy','start','stop','restart','remove','trigger')),
    status        TEXT NOT NULL CHECK(status IN ('pending','running','succeeded','failed')),
    payload_json  TEXT NOT NULL DEFAULT '{}',
    output        TEXT NOT NULL DEFAULT '',
    error_code    TEXT NOT NULL DEFAULT '',
    error_message TEXT NOT NULL DEFAULT '',
    started_at    TEXT,
    finished_at   TEXT,
    created_at    TEXT NOT NULL
);

CREATE UNIQUE INDEX IF NOT EXISTS idx_tasks_active_workload
    ON tasks(workload_id)
    WHERE workload_id IS NOT NULL AND status IN ('pending', 'running');

CREATE INDEX IF NOT EXISTS idx_tasks_workload_created ON tasks(workload_id, created_at DESC);
CREATE INDEX IF NOT EXISTS idx_tasks_server_created ON tasks(server_id, created_at DESC);
CREATE INDEX IF NOT EXISTS idx_tasks_status_created ON tasks(status, created_at ASC);

CREATE TABLE IF NOT EXISTS task_executions (
    task_id     TEXT PRIMARY KEY REFERENCES tasks(id) ON DELETE CASCADE,
    workload_id TEXT NOT NULL,
    artifact_id TEXT REFERENCES artifacts(id) ON DELETE RESTRICT,
    input_json  TEXT NOT NULL,
    created_at  TEXT NOT NULL
);

CREATE INDEX IF NOT EXISTS idx_task_executions_artifact ON task_executions(artifact_id);
