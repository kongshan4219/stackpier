-- An empty identity preserves the distinction between untouched drafts and
-- legacy deployments whose Engine cannot be established from their revision.
ALTER TABLE workloads ADD COLUMN compose_endpoint TEXT NOT NULL DEFAULT '';
ALTER TABLE workloads ADD COLUMN compose_engine_id TEXT NOT NULL DEFAULT '';
