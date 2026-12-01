ALTER TABLE workloads ADD COLUMN sync_generation INTEGER NOT NULL DEFAULT 0;

CREATE TABLE workload_env_history (
    workload_id TEXT NOT NULL REFERENCES workloads(id) ON DELETE CASCADE,
    revision INTEGER NOT NULL,
    sealed_values BLOB NOT NULL,
    PRIMARY KEY (workload_id, revision)
);
