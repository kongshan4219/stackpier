CREATE TABLE IF NOT EXISTS metric_samples (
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

CREATE INDEX IF NOT EXISTS idx_metric_samples_server_time
    ON metric_samples(server_id, collected_at DESC);
