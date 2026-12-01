CREATE TABLE IF NOT EXISTS artifacts (
    id           TEXT PRIMARY KEY,
    name         TEXT NOT NULL,
    version      TEXT NOT NULL,
    filename     TEXT NOT NULL,
    sha256       TEXT NOT NULL,
    size_bytes   INTEGER NOT NULL,
    storage_path TEXT NOT NULL,
    created_at   TEXT NOT NULL
);

CREATE INDEX IF NOT EXISTS artifacts_sha256_idx ON artifacts(sha256);

CREATE TABLE IF NOT EXISTS artifact_pending_deletes (
    sha256     TEXT PRIMARY KEY,
    created_at TEXT NOT NULL
);
