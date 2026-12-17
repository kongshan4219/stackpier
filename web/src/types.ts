export interface Deletion {
  operation_id: string;
  status: "running" | "interrupted" | "failed";
  phase: "precheck" | "uninstall" | "cleanup";
  completed: number;
  total: number;
  items: { workload_id: string; result: string; reason?: string }[];
  reason?: string;
}

export interface Server {
  deletion?: Deletion;
  id: string;
  name: string;
  host: string;
  port: number;
  username: string;
  auth_type: "password" | "private_key";
  use_sudo: boolean;
  managed_root: string;
  monitor_enabled: boolean;
  monitor_interval_sec: number;
  status: string;
  last_error: string;
  last_seen_at: string | null;
  host_key_fingerprint: string;
  os_info: string;
  arch: string;
  cpu_cores: number;
  memory_total_bytes: number;
  capabilities: { sudo: boolean; systemd: boolean; docker_compose: boolean };
  created_at: string;
  updated_at: string;
}

export interface Metric {
  id: number;
  server_id: string;
  collected_at: string;
  cpu_percent: number;
  load_1: number;
  load_5: number;
  load_15: number;
  mem_used_bytes: number;
  mem_total_bytes: number;
  disk_used_bytes: number;
  disk_total_bytes: number;
  disks: Array<{
    device: string;
    mount_point: string;
    fs_type: string;
    used_bytes: number;
    total_bytes: number;
    avail_bytes: number;
    used_percent: number;
  }> | null;
  net_rx_bytes_per_sec: number;
  net_tx_bytes_per_sec: number;
  uptime_sec: number;
}

export interface Volume {
  id: string;
  server_id: string;
  endpoint: string;
  engine_id: string;
  name: string;
  state: string;
  state_at: string;
  managed: boolean;
  external: boolean;
  last_checked_at?: string;
  last_checked_state?: string;
  last_delete_result?: string;
  last_delete_at?: string;
  mounts: Array<{
    workload_id: string;
    workload_slug: string;
    workload_name: string;
    project_name: string;
    container_id: string;
    name: string;
    destination: string;
    read_only: boolean;
    first_seen_at: string;
    last_seen_at: string;
    current: boolean;
  }> | null;
}

export interface Artifact {
  id: string;
  name: string;
  version: string;
  filename: string;
  sha256: string;
  size_bytes: number;
  created_at: string;
}

export type WorkloadType = "binary" | "systemd_service" | "docker_compose" | "systemd_timer";
export type MappingKind = "file" | "directory";

export interface DataMappings {
  file?: string[];
  directory?: string[];
}

export interface Workload {
  id: string;
  server_id: string;
  slug: string;
  name: string;
  description: string;
  type: WorkloadType;
  data_mappings?: DataMappings;
  desired_state: string;
  observed_state: string;
  config_revision: number;
  deployed_revision: number;
  has_pending_changes: boolean;
  last_synced_at: string | null;
  created_at: string;
  updated_at: string;
}

export interface MappingTargetReference {
  workload_id: string;
  workload_slug: string;
  workload_name: string;
  raw_mapping: string;
  active: boolean;
  detached: boolean;
  updated_at: string;
}

export interface MappingTarget {
  id: string;
  server_id: string;
  target_path: string;
  kind: MappingKind;
  reference_state: string;
  sync_state: string;
  first_seen_at: string;
  last_synced_at?: string | null;
  last_delete_result?: string;
  last_delete_at?: string | null;
  references: MappingTargetReference[] | null;
}

export interface MappingResult {
  target_path: string;
  kind: MappingKind;
  raw_mapping: string;
  result: string;
  updated_at: string;
}

interface TaskPayload {
  workload_slug?: string;
  workload_name?: string;
  config_revision?: number;
  artifact_id?: string;
  certificate_id?: string;
  certificate_name?: string;
  server_name?: string;
  directory?: string;
  trigger?: string;
  version_id?: string | null;
}

export interface CertificateSyncTaskDetail {
  target_id: string;
  certificate_id: string;
  certificate_name: string;
  server_id: string;
  server_name: string;
  directory: string;
  trigger: string;
  publication_id?: string;
  version_id: string | null;
  before_version_id: string | null;
  verified_version_id: string | null;
  retry_of: string | null;
  stage: string;
  result: string;
  reason: string | null;
  notification_state: string;
}

export interface Task {
  backup_batch_id?: string;
  backup_item_id?: string;
  template_name?: string;
  target_version?: number;
  error_details?: { service?: string; timer_shutdown?: "disabled" | "unconfirmed"; stage?: string; reason?: string; version?: number; path?: string };
  certificate_sync?: CertificateSyncTaskDetail;
  id: string;
  task_id?: string;
  action: string;
  status: string;
  server_id: string;
  workload_id: string | null;
  payload_json: TaskPayload | null;
  payload?: TaskPayload | null;
  output: string;
  error_code: string;
  error_message: string;
  sync_failure_stage?: string;
  mapping_results?: MappingResult[];
  created_at: string;
  started_at: string | null;
  finished_at: string | null;
}
