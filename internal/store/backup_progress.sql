ALTER TABLE backup_attempts ADD COLUMN progress_json TEXT NOT NULL DEFAULT 'null';
ALTER TABLE backup_batches ADD COLUMN progress_json TEXT NOT NULL DEFAULT '[]';
