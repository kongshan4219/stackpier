CREATE TABLE IF NOT EXISTS workloads (
    id                TEXT PRIMARY KEY,
    server_id         TEXT NOT NULL REFERENCES servers(id) ON DELETE RESTRICT,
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
    UNIQUE(server_id, slug)
);

CREATE INDEX IF NOT EXISTS idx_workloads_server_id ON workloads(server_id);
CREATE INDEX IF NOT EXISTS idx_workloads_type ON workloads(type);

CREATE TABLE IF NOT EXISTS workload_artifact_refs (
    workload_id TEXT PRIMARY KEY REFERENCES workloads(id) ON DELETE CASCADE,
    artifact_id TEXT NOT NULL REFERENCES artifacts(id) ON DELETE RESTRICT
);

CREATE INDEX IF NOT EXISTS idx_workload_artifact_refs_artifact ON workload_artifact_refs(artifact_id);
