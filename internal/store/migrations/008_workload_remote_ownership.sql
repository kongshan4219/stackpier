ALTER TABLE workloads ADD COLUMN remote_touched INTEGER NOT NULL DEFAULT 0;
-- Older running/failed deploys did not record how far remote execution got.
UPDATE workloads SET remote_touched=1 WHERE id IN (
    SELECT workload_id FROM tasks WHERE action='deploy' AND status IN ('running','failed')
);

ALTER TABLE workload_env_history RENAME TO previous_env_history;
CREATE TABLE workload_env_history (
    server_id TEXT NOT NULL REFERENCES servers(id) ON DELETE CASCADE,
    slug TEXT NOT NULL,
    workload_id TEXT NOT NULL,
    revision INTEGER NOT NULL,
    sealed_values BLOB NOT NULL,
    PRIMARY KEY (workload_id, revision)
);
CREATE INDEX workload_env_namespace ON workload_env_history(server_id, slug);
INSERT INTO workload_env_history
SELECT w.server_id, w.slug, h.workload_id, h.revision, h.sealed_values
FROM previous_env_history h JOIN workloads w ON w.id=h.workload_id;
DROP TABLE previous_env_history;
