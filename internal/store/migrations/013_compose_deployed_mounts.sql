-- Freeze the mount tuples sampled at enrollment. Inventory refreshes (and
-- failed updates) may update mount history, but cannot issue control receipts.
-- Do not backfill from 012: its mount history has no publishing task ID.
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
