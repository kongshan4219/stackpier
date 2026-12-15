CREATE TABLE backup_plans(
 id TEXT PRIMARY KEY,revision INTEGER NOT NULL,name TEXT NOT NULL,
 enabled INTEGER NOT NULL,plan_json TEXT NOT NULL,cursor TEXT NOT NULL,
 next_at TEXT NOT NULL DEFAULT '',deleted_at TEXT,created_at TEXT NOT NULL
);
CREATE TABLE backup_members(
 plan_id TEXT NOT NULL,member_id TEXT NOT NULL,workload_id TEXT NOT NULL,member_json TEXT NOT NULL,
 PRIMARY KEY(plan_id,member_id), UNIQUE(plan_id,workload_id)
);
CREATE TABLE backup_rules(
 plan_id TEXT NOT NULL,rule_id TEXT NOT NULL,rule_json TEXT NOT NULL,PRIMARY KEY(plan_id,rule_id)
);
CREATE TABLE backup_triggers(
 plan_id TEXT NOT NULL, scheduled_at TEXT NOT NULL,status TEXT NOT NULL, batch_id TEXT,from_at TEXT,
 PRIMARY KEY(plan_id,scheduled_at)
);
CREATE TABLE backup_batches(
 id TEXT PRIMARY KEY,plan_id TEXT,plan_revision INTEGER NOT NULL,trigger TEXT NOT NULL,
 scheduled_at TEXT,origin_id TEXT,status TEXT NOT NULL,cancelled INTEGER NOT NULL DEFAULT 0,
 snapshot_json TEXT NOT NULL,created_at TEXT NOT NULL,started_at TEXT,finished_at TEXT,summary_json TEXT NOT NULL DEFAULT '{}'
);
CREATE UNIQUE INDEX backup_plan_active ON backup_batches(plan_id) WHERE status IN ('queued','running','needs_review');
CREATE INDEX backup_batch_time ON backup_batches(created_at DESC,id DESC);
CREATE TABLE backup_items(
 id TEXT PRIMARY KEY,batch_id TEXT NOT NULL,member_id TEXT NOT NULL,workload_id TEXT NOT NULL,server_id TEXT NOT NULL,
 status TEXT NOT NULL,reason TEXT NOT NULL DEFAULT '',blocked_by TEXT NOT NULL DEFAULT '',backup_id TEXT,source_json TEXT NOT NULL,
 UNIQUE(batch_id,member_id)
);
CREATE INDEX backup_item_source ON backup_items(workload_id,server_id);
CREATE TABLE backup_attempts(
 id TEXT PRIMARY KEY,item_id TEXT NOT NULL,seq INTEGER NOT NULL,task_id TEXT UNIQUE,
 stage TEXT NOT NULL DEFAULT 'prepared', bytes_done INTEGER NOT NULL DEFAULT 0,bytes_total INTEGER,reason TEXT NOT NULL DEFAULT '',
 created_at TEXT NOT NULL,updated_at TEXT NOT NULL,run_json TEXT NOT NULL,retry_at TEXT NOT NULL DEFAULT '',
 reconcile_count INTEGER NOT NULL DEFAULT 0,UNIQUE(item_id,seq)
);
CREATE TABLE backup_requests(
 request_key TEXT PRIMARY KEY,action TEXT NOT NULL,digest TEXT NOT NULL,created_at TEXT NOT NULL,
 status INTEGER NOT NULL DEFAULT 0,result_json TEXT NOT NULL DEFAULT '{}'
);
CREATE TABLE backup_notifications(
 event_id TEXT NOT NULL,destination_id TEXT NOT NULL,body TEXT NOT NULL,status TEXT NOT NULL,tries INTEGER NOT NULL DEFAULT 0,
 next_at TEXT NOT NULL DEFAULT '',reason TEXT NOT NULL DEFAULT '',PRIMARY KEY(event_id,destination_id)
);
CREATE TABLE backup_abandonments(
 operation_id TEXT PRIMARY KEY,workload_id TEXT NOT NULL,server_id TEXT NOT NULL
);
