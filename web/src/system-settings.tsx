import { useDraftGuard } from "./draft-guard";
import { useNotify } from "./notifications";
import { useCallback, useEffect, useMemo, useRef, useState } from "react";
import { ApiError, jsonBody, type Api } from "./api";
import { Dialog } from "./projects";
import { useQuery } from "./query";
import { Badge, ErrorNotice, formatDate, formatSize, Icon } from "./ui";
import "./system-settings.css";

const endpoint = "/system/settings";

type BackupDestination = {
  id: string;
  kind: "mount" | "directory" | "sync";
  path: string;
  expected_device?: string;
  mount_point?: string;
  min_free_bytes: number;
};

type BackupWebhook = {
  id: string;
  url: string;
  allowed_cidrs: string[];
  credential_file?: string;
};

type BackupLimits = {
  fetch_concurrency: number;
  destination_concurrency: number;
  min_free_bytes: number;
  max_item_bytes: number;
  max_entries: number;
  export_timeout_sec: number;
  archive_timeout_sec?: number;
  no_progress_timeout_sec: number;
};

type DiskInspectInfo = {
  path: string;
  exists: boolean;
  mount_point: string;
  device: string;
  filesystem: string;
  filesystem_type?: string;
  free_bytes: number;
  total_bytes: number;
  physical_disk: string;
  error?: string;
};

type BackupPathInspection = {
  storage_mode: "single" | "dual";
  primary: DiskInspectInfo;
  independent?: DiskInspectInfo;
  same_physical_disk: "yes" | "no" | "unknown" | "n/a";
  warnings: string[];
};

type EditableSettings = {
  listen_addr: string;
  artifact_dir: string;
  max_artifact_size_bytes: number;
  monitor_default_interval_sec: number;
  monitor_retention_days: number;
  deploy_timeout_sec: number;
  compose_wait_timeout_sec: number;
  probe_timeout_sec: number;
  task_max_concurrency: number;
  task_output_max_bytes: number;
  workload_backup_dir: string;
  backup_independent_dir: string;
  backup_independent_mount_point: string;
  backup_independent_expected_device: string;
  backup_independent_min_free_bytes: number;
  backup_destinations: BackupDestination[];
  backup_webhooks: BackupWebhook[];
  backup_limits: BackupLimits;
};

type ConfigOperation = {
  action: "apply_config" | "restart";
  status: "restarting" | "succeeded" | "rolled_back" | "failed";
  updated_at: string;
  message: string;
};

export type SettingsPayload = {
  config_path: string;
  mode: "managed" | "standalone";
  can_write: boolean;
  can_restart: boolean;
  readonly_reason?: string;
  revision: string;
  restart_required: boolean;
  pending_fields: string[];
  master_key_configured: boolean;
  master_key_changed_pending: boolean;
  readonly: {
    data_dir: string;
    data_dir_resolved: string;
    db_path: string;
    db_path_resolved: string;
    artifact_dir_resolved: string;
  };
  settings: EditableSettings;
  backup_storage_inspection?: BackupPathInspection;
  defaults: {
    min_max_artifact_size_bytes: number;
    min_monitor_interval_sec: number;
    min_monitor_retention_days: number;
    min_probe_timeout_sec: number;
    min_task_max_concurrency: number;
    min_task_output_max_bytes: number;
    min_master_key_length: number;
    backup_limits: BackupLimits;
  };
  last_operation: ConfigOperation | null;
};

type WebhookDraft = {
  id: string;
  url: string;
  allowed_cidrs_text: string;
  credential_file: string;
};

type SettingsDraft = Omit<EditableSettings, "backup_webhooks"> & {
  backup_webhooks: WebhookDraft[];
};

type Props = { api: Api; refresh: number; readOnly?: boolean };

const fieldNames: Record<string, string> = {
  listen_addr: "监听地址",
  data_dir: "数据目录",
  db_path: "数据库路径",
  artifact_dir: "项目模板目录",
  master_key: "访问密钥",
  max_artifact_size_bytes: "模板上传大小上限",
  monitor_default_interval_sec: "默认监控间隔",
  monitor_retention_days: "监控保留天数",
  deploy_timeout_sec: "全局部署超时",
  compose_wait_timeout_sec: "Compose 就绪超时",
  probe_timeout_sec: "SSH 探测超时",
  task_max_concurrency: "任务最大并发数",
  task_output_max_bytes: "任务输出保留上限",
  workload_backup_dir: "主备份目录",
  backup_independent_dir: "独立备份目录",
  backup_independent_mount_point: "独立盘挂载点",
  backup_independent_expected_device: "独立盘预期设备",
  backup_independent_min_free_bytes: "独立盘最低保留空间",
  backup_limits: "备份限制",
  backup_destinations: "副本目的地",
  backup_webhooks: "Webhook 通知",
};

const opStatusLabels: Record<ConfigOperation["status"], [string, string]> = {
  restarting: ["正在重启并验证", "deploying"],
  succeeded: ["配置已生效", "succeeded"],
  rolled_back: ["验证失败已自动回滚", "pending"],
  failed: ["重启验证失败", "failed"],
};

function toDraft(src: EditableSettings): SettingsDraft {
  return {
    ...src,
    backup_independent_dir: src.backup_independent_dir ?? "",
    backup_independent_mount_point: src.backup_independent_mount_point ?? "",
    backup_independent_expected_device: src.backup_independent_expected_device ?? "",
    backup_independent_min_free_bytes: src.backup_independent_min_free_bytes ?? 0,
    backup_limits: { ...src.backup_limits },
    backup_destinations: (src.backup_destinations ?? []).map(d => ({
      id: d.id,
      kind: d.kind,
      path: d.path,
      expected_device: d.expected_device ?? "",
      mount_point: d.mount_point ?? "",
      min_free_bytes: d.min_free_bytes,
    })),
    backup_webhooks: (src.backup_webhooks ?? []).map(h => ({
      id: h.id,
      url: h.url,
      allowed_cidrs_text: (h.allowed_cidrs ?? []).join(", "),
      credential_file: h.credential_file ?? "",
    })),
  };
}

function toPayload(draft: SettingsDraft): EditableSettings {
  return {
    listen_addr: draft.listen_addr.trim(),
    artifact_dir: draft.artifact_dir.trim(),
    max_artifact_size_bytes: draft.max_artifact_size_bytes,
    monitor_default_interval_sec: draft.monitor_default_interval_sec,
    monitor_retention_days: draft.monitor_retention_days,
    deploy_timeout_sec: draft.deploy_timeout_sec,
    compose_wait_timeout_sec: draft.compose_wait_timeout_sec,
    probe_timeout_sec: draft.probe_timeout_sec,
    task_max_concurrency: draft.task_max_concurrency,
    task_output_max_bytes: draft.task_output_max_bytes,
    workload_backup_dir: draft.workload_backup_dir.trim(),
    backup_independent_dir: (draft.backup_independent_dir ?? "").trim(),
    backup_independent_mount_point: (draft.backup_independent_mount_point ?? "").trim(),
    backup_independent_expected_device: (draft.backup_independent_expected_device ?? "").trim(),
    backup_independent_min_free_bytes: draft.backup_independent_min_free_bytes ?? 0,
    backup_limits: { ...draft.backup_limits },
    backup_destinations: draft.backup_destinations.map(d => {
      const base: BackupDestination = {
        id: d.id.trim(),
        kind: d.kind,
        path: d.path.trim(),
        min_free_bytes: d.min_free_bytes,
      };
      if (d.kind === "mount" || d.expected_device?.trim() || d.mount_point?.trim()) {
        base.expected_device = d.expected_device?.trim() || "";
        base.mount_point = d.mount_point?.trim() || "";
      }
      return base;
    }),
    backup_webhooks: draft.backup_webhooks.map(h => {
      const item: BackupWebhook = {
        id: h.id.trim(),
        url: h.url.trim(),
        allowed_cidrs: h.allowed_cidrs_text
          .split(/[\s,，]+/)
          .map(s => s.trim())
          .filter(Boolean),
      };
      if (h.credential_file.trim()) {
        item.credential_file = h.credential_file.trim();
      }
      return item;
    }),
  };
}

const categories = ["服务与安全", "监控探测", "部署任务", "存储路径", "业务备份", "通知"] as const;
type Category = typeof categories[number];

const categoryOf: Record<keyof EditableSettings, Category> = {
  listen_addr: "服务与安全",
  monitor_default_interval_sec: "监控探测",
  monitor_retention_days: "监控探测",
  probe_timeout_sec: "监控探测",
  max_artifact_size_bytes: "部署任务",
  deploy_timeout_sec: "部署任务",
  compose_wait_timeout_sec: "部署任务",
  task_max_concurrency: "部署任务",
  task_output_max_bytes: "部署任务",
  artifact_dir: "存储路径",
  workload_backup_dir: "存储路径",
  backup_independent_dir: "存储路径",
  backup_independent_mount_point: "存储路径",
  backup_independent_expected_device: "存储路径",
  backup_independent_min_free_bytes: "存储路径",
  backup_limits: "业务备份",
  backup_destinations: "业务备份",
  backup_webhooks: "通知",
};

function listChangedKeys(base: EditableSettings, next: EditableSettings) {
  const normBase = toPayload(toDraft(base));
  const changed: (keyof EditableSettings)[] = [];
  for (const key of Object.keys(categoryOf) as (keyof EditableSettings)[]) {
    if (JSON.stringify(normBase[key]) !== JSON.stringify(next[key])) {
      changed.push(key);
    }
  }
  return changed;
}

function generateRandomHexKey(): string {
  const bytes = new Uint8Array(32);
  crypto.getRandomValues(bytes);
  return Array.from(bytes, b => b.toString(16).padStart(2, "0")).join("");
}

function parseIntInput(value: string, fallback: number): number {
  if (!value.trim()) return 0;
  const n = Number(value);
  return Number.isFinite(n) ? Math.trunc(n) : fallback;
}

const byteUnits = [
  { label: "B", factor: 1 },
  { label: "KiB", factor: 1024 },
  { label: "MiB", factor: 1024 ** 2 },
  { label: "GiB", factor: 1024 ** 3 },
  { label: "TiB", factor: 1024 ** 4 },
] as const;

type ByteUnitLabel = (typeof byteUnits)[number]["label"];

function splitByteSize(bytes: number, defaultUnit: ByteUnitLabel): { amount: string; unit: ByteUnitLabel } {
  if (!Number.isFinite(bytes) || bytes <= 0) {
    return { amount: bytes === 0 ? "0" : "", unit: defaultUnit };
  }
  for (let i = byteUnits.length - 1; i >= 0; i--) {
    const u = byteUnits[i];
    if (bytes % u.factor === 0) {
      return { amount: String(bytes / u.factor), unit: u.label };
    }
  }
  return { amount: String(bytes), unit: "B" };
}

function unitFactor(unit: ByteUnitLabel): number {
  return byteUnits.find(u => u.label === unit)?.factor ?? 1;
}

function ByteSizeInput({ id, label, value, disabled, defaultUnit = "MiB", onChange }: {
  id: string;
  label: string;
  value: number;
  disabled: boolean;
  defaultUnit?: ByteUnitLabel;
  onChange: (bytes: number) => void;
}) {
  const [unit, setUnit] = useState<ByteUnitLabel>(() => splitByteSize(value, defaultUnit).unit);
  const [text, setText] = useState<string>(() => splitByteSize(value, defaultUnit).amount);
  const lastEmitted = useRef<number>(value);

  useEffect(() => {
    if (value !== lastEmitted.current) {
      const next = splitByteSize(value, defaultUnit);
      setUnit(next.unit);
      setText(next.amount);
      lastEmitted.current = value;
    }
  }, [value, defaultUnit]);

  function emit(rawText: string, nextUnit: ByteUnitLabel) {
    const trimmed = rawText.trim();
    if (!trimmed) {
      lastEmitted.current = 0;
      onChange(0);
      return;
    }
    const num = Number(trimmed);
    if (!Number.isFinite(num) || num <= 0) {
      lastEmitted.current = 0;
      onChange(0);
      return;
    }
    const bytes = Math.round(num * unitFactor(nextUnit));
    const safeBytes = Number.isSafeInteger(bytes) ? bytes : Number.MAX_SAFE_INTEGER;
    lastEmitted.current = safeBytes;
    onChange(safeBytes);
  }

  return <div className="settings-size-input">
    <input
      id={id}
      type="number"
      min={0}
      step="any"
      value={text}
      disabled={disabled}
      onChange={e => {
        const nextText = e.target.value;
        setText(nextText);
        emit(nextText, unit);
      }}
    />
    <select
      aria-label={label + "单位"}
      value={unit}
      disabled={disabled}
      onChange={e => {
        const nextUnit = e.target.value as ByteUnitLabel;
        setUnit(nextUnit);
        emit(text, nextUnit);
      }}
    >
      {byteUnits.map(u => <option key={u.label} value={u.label}>{u.label}</option>)}
    </select>
  </div>;
}

function fieldErrorOf(err: unknown, field: string): string | undefined {
  if (!(err instanceof ApiError) || err.code !== "VALIDATION_ERROR") return undefined;
  const f = err.details?.field;
  if (typeof f !== "string") return undefined;
  if (f === field) return err.message;
  return undefined;
}

export function SystemSettingsPage({ api, refresh, readOnly, backupOnly }: Props & {backupOnly?: boolean}) {
  const query = useQuery(useCallback(async (signal: AbortSignal) =>
    (await api<SettingsPayload>(endpoint, { signal })).data, [api]), refresh);
  const server = query.data;
  const pageRef = useRef<HTMLDivElement>(null);
  const [category, setCategory] = useState<Category>(backupOnly ? "存储路径" : "服务与安全");
  const [showRecord, setShowRecord] = useState(false);
  const [draft, setDraft] = useState<SettingsDraft>();
  const [base, setBase] = useState<{ revision: string; settings: EditableSettings }>();
  const [submitting, setSubmitting] = useState(false);
  const [error, setError] = useState<unknown>();
  const notify = useNotify();
  const [confirmSave, setConfirmSave] = useState<{ restart: boolean }>();
  const [confirmRestart, setConfirmRestart] = useState(false);
  const [keyModal, setKeyModal] = useState(false);
  const [restartingWait, setRestartingWait] = useState<{ listenChanged?: boolean; keyChanged?: boolean }>();
  const [inspecting, setInspecting] = useState(false);
  const [inspectResult, setInspectResult] = useState<BackupPathInspection>();
  const [inspectError, setInspectError] = useState<unknown>();

  const normalizedDraft = useMemo(() => (draft ? toPayload(draft) : undefined), [draft]);
  const changedKeys = useMemo(() => base && normalizedDraft ? listChangedKeys(base.settings, normalizedDraft) : [], [base, normalizedDraft]);
  const dirty = changedKeys.length > 0;
  const conflict = !!(server && base && dirty && base.revision !== server.revision);
  const overlap = server && base ? changedKeys.filter(key => listChangedKeys(base.settings, server.settings).includes(key)) : [];
  // Preserve the exact last accepted server baseline while a draft is dirty.
  useEffect(() => {
    if (!server || submitting || (draft && dirty)) return;
    if (!base || base.revision !== server.revision) {
      setDraft(toDraft(server.settings));
      setBase({ revision: server.revision, settings: server.settings });
    }
  }, [server, base, draft, dirty, submitting]);
  useDraftGuard(dirty, "系统设置", submitting);
  const changedCategories = new Set(changedKeys.map(key => categoryOf[key]));
  const highRiskChanges = changedKeys.filter(k => k === "listen_addr" || k === "artifact_dir" || k === "workload_backup_dir" || k === "backup_independent_dir");

  const op = server?.last_operation;
  const record = op && (opStatusLabels[op.status] ?? [op.status, "unknown"]);
  const isRestarting = op?.status === "restarting" || Boolean(restartingWait);
  const editable = Boolean(server?.can_write && !readOnly && !isRestarting && !submitting);
  const canRestart = Boolean(server?.can_restart && !readOnly && !isRestarting);

  useEffect(() => {
    if (!error) return;
    const target = pageRef.current?.querySelector<HTMLElement>('[data-invalid="true"] :is(input, select, textarea)');
    target?.focus();
    if (target) target.scrollIntoView?.({ block: "center" });
    else pageRef.current?.scrollIntoView?.({ block: "start" });
  }, [error]);

  // Poll GET /system/settings while service restart is in progress. Never resubmit writes.
  useEffect(() => {
    if (!isRestarting || query.loading) return;
    const timer = window.setTimeout(query.reload, 1500);
    return () => window.clearTimeout(timer);
  }, [isRestarting, query.loading, query.reload]);

  useEffect(() => {
    if (!restartingWait || !server) return;
    if (server.last_operation && server.last_operation.status !== "restarting") {
      setRestartingWait(undefined);
      if (!dirty) {
        setDraft(toDraft(server.settings));
        setBase({ revision: server.revision, settings: server.settings });
      }
      if (server.last_operation.status === "succeeded") {
        notify({ tone: "green", title: "服务重启成功", detail: server.last_operation.message || "新配置已生效。" });
      } else if (server.last_operation.status === "rolled_back") {
        notify({ tone: "amber", title: "新配置已回滚", detail: server.last_operation.message || "新配置启动验证失败，已自动回滚原配置。", persistent: true });
      }
    }
  }, [restartingWait, server, notify, dirty]);

  function updateDraft<K extends keyof SettingsDraft>(key: K, value: SettingsDraft[K]) {
    setDraft(prev => (prev ? { ...prev, [key]: value } : prev));
    setError(undefined);
  }

  function updateLimit<K extends keyof BackupLimits>(key: K, value: number) {
    setDraft(prev => (prev ? { ...prev, backup_limits: { ...prev.backup_limits, [key]: value } } : prev));
    setError(undefined);
  }

  function handleSaveRequest(restart: boolean) {
    if (!server || !normalizedDraft || !editable || conflict || submitting) return;
    setError(undefined);
    if (highRiskChanges.length || restart) {
      setConfirmSave({ restart });
      return;
    }
    void submitSave(false);
  }

  async function submitSave(restart: boolean) {
    if (!server || !base || !normalizedDraft || conflict || submitting) return;
    const listenChanged = server.settings.listen_addr !== normalizedDraft.listen_addr;
    setSubmitting(true);
    setError(undefined);
    try {
      const { data } = await api<SettingsPayload>(endpoint, {
        method: "PUT",
        ...jsonBody({
          revision: base.revision,
          restart,
          settings: normalizedDraft,
        }),
      });
      query.replace(data);
      setDraft(toDraft(data.settings));
      setBase({ revision: data.revision, settings: data.settings });
      if (restart) {
        setRestartingWait({ listenChanged });
        notify({
          title: "重启请求已受理", tone: "blue", persistent: listenChanged,
          detail: listenChanged
            ? "已保存配置并触发服务重启。监听地址已变更，如通过反向代理访问请同步更新上游地址。"
            : "已保存配置并触发服务重启，正在等待服务恢复并完成健康检查…",
        });
      } else {
        notify({
          title: "设置已保存", tone: "green",
          detail: data.can_restart
            ? "配置已写入 config.json。点击上方「立即重启服务生效」可使更改立即生效。"
            : "配置已写入 config.json，请在主机手动重启 StackPier 服务使其生效。",
        });
      }
    } catch (e) {
      setError(e);
      if (e instanceof ApiError && e.status === 409 && e.details?.reason === "revision_changed") query.reload();
      if (e instanceof ApiError && e.code === "VALIDATION_ERROR" && typeof e.details?.field === "string") {
        const field = e.details.field.split(/[.\[]/)[0];
        if (Object.hasOwn(categoryOf, field)) setCategory(categoryOf[field as keyof EditableSettings]);
      }
    } finally {
      setConfirmSave(undefined);
      setSubmitting(false);
    }
  }

  async function submitRestartOnly() {
    if (!server || !canRestart || submitting) return;
    setSubmitting(true);
    setError(undefined);
    try {
      const { data } = await api<SettingsPayload>(endpoint + "/restart", { method: "POST" });
      query.replace(data);
      setRestartingWait({
        listenChanged: server.pending_fields.includes("listen_addr"),
        keyChanged: server.master_key_changed_pending,
      });
      notify({ title: "重启请求已受理", tone: "blue", detail: "正在自动重连并核实服务状态…" });
    } catch (e) {
      setError(e);
    } finally {
      setConfirmRestart(false);
      setSubmitting(false);
    }
  }

  async function inspectPaths() {
    if (!draft || inspecting) return;
    setInspecting(true);
    setInspectError(undefined);
    try {
      const { data } = await api<BackupPathInspection>("/backup-storage/inspect-paths", {
        method: "POST",
        ...jsonBody({
          workload_backup_dir: draft.workload_backup_dir.trim(),
          backup_independent_dir: (draft.backup_independent_dir ?? "").trim(),
        }),
      });
      setInspectResult(data);
    } catch (e) {
      setInspectError(e);
    } finally {
      setInspecting(false);
    }
  }

  function discardChanges() {
    if (!server) return;
    setDraft(toDraft(server.settings));
    setBase({ revision: server.revision, settings: server.settings });
    setError(undefined);
  }

  function reviewLatest() {
    if (!server || !draft || !conflict || submitting) return;
    if (overlap.length && !window.confirm("以下设置同时被其他会话修改：" + overlap.map(key => fieldNames[key]).join("、") + "。确认保留本地值（包含整组配置）并在再次保存时覆盖远端值？取消可继续核对；放弃更改可采用远端配置。")) return;
    // Rebase only locally changed top-level settings; preserve unrelated external changes.
    const next = { ...toDraft(server.settings), ...Object.fromEntries(changedKeys.map(key => [key, draft[key]])) };
    setDraft(next);
    setBase({ revision: server.revision, settings: server.settings });
    setError(undefined);
    setConfirmSave(undefined);
  }

  function addDestination() {
    setDraft(prev => prev ? {
      ...prev,
      backup_destinations: [
        ...prev.backup_destinations,
        { id: "", kind: "directory", path: "", expected_device: "", mount_point: "", min_free_bytes: 1073741824 },
      ],
    } : prev);
  }

  function updateDestination(index: number, patch: Partial<BackupDestination>) {
    setDraft(prev => prev ? {
      ...prev,
      backup_destinations: prev.backup_destinations.map((item, i) => (i === index ? { ...item, ...patch } : item)),
    } : prev);
    setError(undefined);
  }

  function removeDestination(index: number) {
    setDraft(prev => prev ? {
      ...prev,
      backup_destinations: prev.backup_destinations.filter((_, i) => i !== index),
    } : prev);
    setError(undefined);
  }

  function addWebhook() {
    setDraft(prev => prev ? {
      ...prev,
      backup_webhooks: [
        ...prev.backup_webhooks,
        { id: "", url: "https://", allowed_cidrs_text: "", credential_file: "" },
      ],
    } : prev);
  }

  function updateWebhook(index: number, patch: Partial<WebhookDraft>) {
    setDraft(prev => prev ? {
      ...prev,
      backup_webhooks: prev.backup_webhooks.map((item, i) => (i === index ? { ...item, ...patch } : item)),
    } : prev);
    setError(undefined);
  }

  function removeWebhook(index: number) {
    setDraft(prev => prev ? {
      ...prev,
      backup_webhooks: prev.backup_webhooks.filter((_, i) => i !== index),
    } : prev);
    setError(undefined);
  }

  if (query.loading && !server) {
    return <div className="settings-page"><p className="muted" role="status">正在读取系统配置…</p></div>;
  }

  if (!server || !draft) {
    return <div className="settings-page">
      <ErrorNotice error={query.error} />
      <div><button type="button" className="button" onClick={query.reload}><Icon name="refresh" size={15} />重新读取</button></div>
    </div>;
  }

  const mode = readOnly ? "只读演示" : server.mode === "managed"
    ? (server.can_restart ? "托管安装 · 支持在线重启" : "托管安装 · 需升级更新服务")
    : (server.can_write ? "独立运行 · 需手动重启" : "独立运行 · 文件只读");
  const pendingLabels = server.pending_fields.map(f => fieldNames[f] ?? f).join("、");

  return <div className="settings-page" ref={pageRef}>
    {conflict && <div className="project-warning" role="alert">
      <strong>外部修订已变化，尚未保存的草稿已保留。</strong>
      <p>请核对最新修订后再保存。相同设置可能已被其他会话修改；按最新修订核对时会保留当前已修改项，并采用其他项的最新值。</p>
      <p>同时变更的设置：{overlap.map(key => fieldNames[key]).join("、") || "无"}</p>
      <p>当前草稿仍为原修订；核对后不会自动保存，需再次点击保存。</p>
      <button type="button" className="button" disabled={submitting} onClick={reviewLatest}>按最新修订核对草稿</button>
    </div>}
    <div className="settings-summary">
      <div>
        {backupOnly && <a href="#/backups/storage">← 返回存储状态</a>}
        <h1>{backupOnly ? "系统设置 · 备份" : "系统设置"}</h1>
        <code className="settings-path">{server.config_path}</code>
      </div>
      <div className="settings-mode">
        <strong data-pending={server.restart_required || isRestarting}>
          {isRestarting ? "服务重启中" : server.restart_required ? "配置待重启" : "运行配置与磁盘一致"}
        </strong>
        <span>{mode}</span>
      </div>
    </div>
    <nav hidden={backupOnly} className="settings-tabs" aria-label="设置分类">
      {categories.map(name => <button type="button" key={name} aria-pressed={category === name}
        data-changed={changedCategories.has(name)} aria-description={changedCategories.has(name) ? "有未保存的更改" : undefined}
        onClick={() => setCategory(name)}>{name}</button>)}
    </nav>

    {isRestarting ? <div className="settings-banner" data-tone="blue" role="status" aria-live="polite">
      <div className="settings-banner-main">
        <Icon name="loader" size={16} />
        <span>{query.error ? "服务正在重启中，管理端短暂断开，正在自动重连…" : op?.message || "正在重启服务并校验配置…"}</span>
      </div>
      {restartingWait?.keyChanged && <span>新密钥生效后可能需要重新验证会话。</span>}
    </div> : server.readonly_reason ? <div className="settings-banner" data-tone="amber">
      <div className="settings-banner-main"><Icon name="circle-alert" size={16} /><span>{server.readonly_reason}</span></div>
    </div> : server.restart_required ? <div className="settings-banner" data-tone="amber">
      <div className="settings-banner-main">
        <Icon name="clock" size={16} />
        <span>已保存但尚未重启生效：{pendingLabels || "配置已变更"}。{!server.can_restart && "请在主机手动重启 StackPier 服务。"}</span>
      </div>
      {canRestart && <button type="button" className="button primary" disabled={submitting} onClick={() => setConfirmRestart(true)}>
        <Icon name="refresh" size={15} />立即重启服务生效
      </button>}
    </div> : null}


    {!isRestarting && <ErrorNotice error={error ?? query.error} />}

    {/* 1. 服务与访问安全 */}
    <section className="panel" hidden={category !== "服务与安全"}>
      <div className="panel-header">
        <div>
          <h2><Icon name="shield" size={20} />服务访问</h2>
        </div>
      </div>
      <div className="settings-fields">
        <div className="settings-field-row" data-invalid={Boolean(fieldErrorOf(error, "listen_addr"))}>
          <label className="settings-field-label" htmlFor="setting-listen-addr">
            监听地址 <span className="settings-risk">高风险</span>
          </label>
          <input id="setting-listen-addr" className="mono" type="text" value={draft.listen_addr} disabled={!editable}
            placeholder="127.0.0.1:8080" onChange={e => updateDraft("listen_addr", e.target.value)} />
          <span className="settings-hint">HTTP 服务的主机与端口，重启后生效。</span>
          {changedKeys.includes("listen_addr") && <span className="settings-warning">若通过反向代理访问，请同步更新上游地址。{server.mode === "managed" && "托管安装要求固定端口（1–65535）。"}</span>}
          {fieldErrorOf(error, "listen_addr") && <span className="settings-field-error">{fieldErrorOf(error, "listen_addr")}</span>}
        </div>

        <div className="settings-field-row">
          <div className="settings-field-label">
            主访问密钥
            <Badge value={server.master_key_configured ? "enabled" : "failed"} label={server.master_key_configured ? "已配置" : "未配置"} />
            {server.master_key_changed_pending && <Badge value="pending" label="新密钥待重启生效" />}
          </div>
          <div className="settings-key-row">
            <button type="button" className="button" disabled={!editable || submitting || import.meta.env.MODE === "prototype"} onClick={() => setKeyModal(true)}>
              <Icon name="key" size={15} />更换访问密钥
            </button>
          </div>
          <span className="settings-hint">用于控制台与 API 鉴权。密钥不显示明文，需单独更换。</span>
        </div>
      </div>
    </section>

    {/* 2. 监控与探测 */}
    <section className="panel" hidden={category !== "监控探测"}>
      <div className="panel-header">
        <div>
          <h2><Icon name="activity" size={20} />监控与探测</h2>
        </div>
      </div>
      <div className="settings-fields">
        <div className="settings-field-row" data-invalid={Boolean(fieldErrorOf(error, "monitor_default_interval_sec"))}>
          <label className="settings-field-label" htmlFor="setting-monitor-interval">默认监控采样间隔</label>
          <div className="settings-number">
            <input id="setting-monitor-interval" type="number" aria-describedby="setting-monitor-interval-unit" min={server.defaults.min_monitor_interval_sec} step={1}
              value={draft.monitor_default_interval_sec} disabled={!editable}
              onChange={e => updateDraft("monitor_default_interval_sec", parseIntInput(e.target.value, draft.monitor_default_interval_sec))} />
            <span className="settings-unit" id="setting-monitor-interval-unit">秒（≥ {server.defaults.min_monitor_interval_sec}）</span>
          </div>
          <span className="settings-hint">新建服务器未显式指定间隔时沿用的默认采集周期。</span>
          {fieldErrorOf(error, "monitor_default_interval_sec") && <span className="settings-field-error">{fieldErrorOf(error, "monitor_default_interval_sec")}</span>}
        </div>

        <div className="settings-field-row" data-invalid={Boolean(fieldErrorOf(error, "monitor_retention_days"))}>
          <label className="settings-field-label" htmlFor="setting-monitor-retention">监控历史保留天数</label>
          <div className="settings-number">
            <input id="setting-monitor-retention" type="number" aria-describedby="setting-monitor-retention-unit" min={server.defaults.min_monitor_retention_days} step={1}
              value={draft.monitor_retention_days} disabled={!editable}
              onChange={e => updateDraft("monitor_retention_days", parseIntInput(e.target.value, draft.monitor_retention_days))} />
            <span className="settings-unit" id="setting-monitor-retention-unit">天（≥ {server.defaults.min_monitor_retention_days}）</span>
          </div>
          <span className="settings-hint">超过此天数的历史监控采样记录将被定期清理。</span>
          {fieldErrorOf(error, "monitor_retention_days") && <span className="settings-field-error">{fieldErrorOf(error, "monitor_retention_days")}</span>}
        </div>

        <div className="settings-field-row" data-invalid={Boolean(fieldErrorOf(error, "probe_timeout_sec"))}>
          <label className="settings-field-label" htmlFor="setting-probe-timeout">SSH 探测与采样超时</label>
          <div className="settings-number">
            <input id="setting-probe-timeout" type="number" aria-describedby="setting-probe-timeout-unit" min={server.defaults.min_probe_timeout_sec} step={1}
              value={draft.probe_timeout_sec} disabled={!editable}
              onChange={e => updateDraft("probe_timeout_sec", parseIntInput(e.target.value, draft.probe_timeout_sec))} />
            <span className="settings-unit" id="setting-probe-timeout-unit">秒（≥ {server.defaults.min_probe_timeout_sec}）</span>
          </div>
          <span className="settings-hint">单次服务器探测和指标采样的超时上限（同步探测同时受 10 秒硬上限约束）。</span>
          {fieldErrorOf(error, "probe_timeout_sec") && <span className="settings-field-error">{fieldErrorOf(error, "probe_timeout_sec")}</span>}
        </div>
      </div>
    </section>

    {/* 3. 部署与任务执行 */}
    <section className="panel" hidden={category !== "部署任务"}>
      <div className="panel-header">
        <div>
          <h2><Icon name="square-terminal" size={20} />部署与任务执行</h2>
        </div>
      </div>
      <div className="settings-fields">
        <div className="settings-field-row" data-invalid={Boolean(fieldErrorOf(error, "max_artifact_size_bytes"))}>
          <label className="settings-field-label" htmlFor="setting-max-artifact">
            <span>单次模板上传大小上限</span>
            <span className="settings-unit">最小 {formatSize(server.defaults.min_max_artifact_size_bytes)} · {draft.max_artifact_size_bytes.toLocaleString("zh-CN")} 字节</span>
          </label>
          <ByteSizeInput id="setting-max-artifact" label="单次模板上传大小上限" value={draft.max_artifact_size_bytes}
            disabled={!editable} defaultUnit="GiB" onChange={bytes => updateDraft("max_artifact_size_bytes", bytes)} />
          <span className="settings-hint">限制通过 Web 单次上传项目模板目录的文件总字节数（不限制主机本地扫描）。</span>
          {fieldErrorOf(error, "max_artifact_size_bytes") && <span className="settings-field-error">{fieldErrorOf(error, "max_artifact_size_bytes")}</span>}
        </div>

        <div className="settings-field-row" data-invalid={Boolean(fieldErrorOf(error, "deploy_timeout_sec"))}>
          <label className="settings-field-label" htmlFor="setting-deploy-timeout">全局部署超时</label>
          <div className="settings-number">
            <input id="setting-deploy-timeout" type="number" aria-describedby="setting-deploy-timeout-unit" min={1} step={1}
              value={draft.deploy_timeout_sec} disabled={!editable}
              onChange={e => updateDraft("deploy_timeout_sec", parseIntInput(e.target.value, draft.deploy_timeout_sec))} />
            <span className="settings-unit" id="setting-deploy-timeout-unit">秒（≥ 1）</span>
          </div>
          <span className="settings-hint">含文件传输、镜像构建与拉取的总执行时限。</span>
          {fieldErrorOf(error, "deploy_timeout_sec") && <span className="settings-field-error">{fieldErrorOf(error, "deploy_timeout_sec")}</span>}
        </div>

        <div className="settings-field-row" data-invalid={Boolean(fieldErrorOf(error, "compose_wait_timeout_sec"))}>
          <label className="settings-field-label" htmlFor="setting-compose-wait">Compose 就绪等待超时</label>
          <div className="settings-number">
            <input id="setting-compose-wait" type="number" aria-describedby="setting-compose-wait-unit" min={1} step={1}
              value={draft.compose_wait_timeout_sec} disabled={!editable}
              onChange={e => updateDraft("compose_wait_timeout_sec", parseIntInput(e.target.value, draft.compose_wait_timeout_sec))} />
            <span className="settings-unit" id="setting-compose-wait-unit">秒（≥ 1）</span>
          </div>
          <span className="settings-hint">期望运行的 Docker Compose 部署在启动后的就绪等待时间。</span>
          {fieldErrorOf(error, "compose_wait_timeout_sec") && <span className="settings-field-error">{fieldErrorOf(error, "compose_wait_timeout_sec")}</span>}
        </div>

        <div className="settings-field-row" data-invalid={Boolean(fieldErrorOf(error, "task_max_concurrency"))}>
          <label className="settings-field-label" htmlFor="setting-task-concurrency">任务与证书最大并发数</label>
          <div className="settings-number">
            <input id="setting-task-concurrency" type="number" aria-describedby="setting-task-concurrency-unit" min={server.defaults.min_task_max_concurrency} step={1}
              value={draft.task_max_concurrency} disabled={!editable}
              onChange={e => updateDraft("task_max_concurrency", parseIntInput(e.target.value, draft.task_max_concurrency))} />
            <span className="settings-unit" id="setting-task-concurrency-unit">个（≥ {server.defaults.min_task_max_concurrency}）</span>
          </div>
          <span className="settings-hint">同时执行的后台工作负载任务与证书检查并发上限。</span>
          {fieldErrorOf(error, "task_max_concurrency") && <span className="settings-field-error">{fieldErrorOf(error, "task_max_concurrency")}</span>}
        </div>

        <div className="settings-field-row" data-invalid={Boolean(fieldErrorOf(error, "task_output_max_bytes"))}>
          <label className="settings-field-label" htmlFor="setting-task-output">
            <span>任务输出尾部保留上限</span>
            <span className="settings-unit">{draft.task_output_max_bytes.toLocaleString("zh-CN")} 字节</span>
          </label>
          <ByteSizeInput id="setting-task-output" label="任务输出尾部保留上限" value={draft.task_output_max_bytes}
            disabled={!editable} defaultUnit="KiB" onChange={bytes => updateDraft("task_output_max_bytes", bytes)} />
          <span className="settings-hint">单个任务日志在数据库保留的最大尾部字节数（最小 {formatSize(server.defaults.min_task_output_max_bytes)}）。</span>
          {fieldErrorOf(error, "task_output_max_bytes") && <span className="settings-field-error">{fieldErrorOf(error, "task_output_max_bytes")}</span>}
        </div>
      </div>
    </section>

    {/* 4. 存储路径 */}
    <section className="panel" hidden={category !== "存储路径"}>
      <div className="panel-header">
        <div>
          <h2><Icon name="database" size={20} />存储路径</h2>
        </div>
      </div>
      <div className="settings-fields">
        {!backupOnly && <>
        <div className="settings-field-row">
          <span className="settings-field-label"><span>数据目录</span><span className="settings-unit">只读</span></span>
          <div className="settings-readonly-box">
            <code>{server.readonly.data_dir}</code>
            <small>实际路径：{server.readonly.data_dir_resolved}</small>
          </div>
        </div>

        <div className="settings-field-row">
          <span className="settings-field-label"><span>SQLite 数据库</span><span className="settings-unit">只读</span></span>
          <div className="settings-readonly-box">
            <code>{server.readonly.db_path}</code>
            <small>实际路径：{server.readonly.db_path_resolved}</small>
          </div>
        </div>

        <div className="settings-field-row" data-invalid={Boolean(fieldErrorOf(error, "artifact_dir"))}>
          <label className="settings-field-label" htmlFor="setting-artifact-dir">
            <span>项目模板存储目录 <span className="settings-risk">高风险</span></span>
            <span className="settings-unit">支持相对路径（相对 config.json）</span>
          </label>
          <input id="setting-artifact-dir" className="mono" type="text" value={draft.artifact_dir} disabled={!editable}
            onChange={e => updateDraft("artifact_dir", e.target.value)} />
          <span className="settings-hint">当前解析路径：<code>{server.readonly.artifact_dir_resolved}</code></span>
          {changedKeys.includes("artifact_dir") && <span className="settings-warning">修改目录不会自动搬迁已有项目模板，也不能与数据、数据库、备份或证书私密目录重叠。</span>}
          {fieldErrorOf(error, "artifact_dir") && <span className="settings-field-error">{fieldErrorOf(error, "artifact_dir")}</span>}
        </div>

        </>}
        <div className="settings-field-row" data-invalid={Boolean(fieldErrorOf(error, "workload_backup_dir"))}>
          <label className="settings-field-label" htmlFor="setting-backup-dir">
            <span>主备份目录（必填，历史归档） <span className="settings-risk">高风险</span></span>
            <span className="settings-unit">必须为绝对路径</span>
          </label>
          <input id="setting-backup-dir" className="mono" type="text" value={draft.workload_backup_dir} disabled={!editable}
            onChange={e => updateDraft("workload_backup_dir", e.target.value)} />
          {server.backup_storage_inspection?.primary && <span className="settings-hint">
            挂载点：{server.backup_storage_inspection.primary.mount_point || "未知"} · 可用空间：{formatSize(server.backup_storage_inspection.primary.free_bytes)} · 物理盘：{server.backup_storage_inspection.primary.physical_disk || "unknown"}
          </span>}
          {changedKeys.includes("workload_backup_dir") && <span className="settings-warning">修改路径不会自动迁移历史业务备份，需确保目标目录存在、归属正确，重启后请在「备份管理 → 存储设置」核对索引。</span>}
          {fieldErrorOf(error, "workload_backup_dir") && <span className="settings-field-error">{fieldErrorOf(error, "workload_backup_dir")}</span>}
        </div>

        <div className="settings-field-row" data-invalid={Boolean(fieldErrorOf(error, "backup_independent_dir"))}>
          <label className="settings-field-label" htmlFor="setting-indep-backup-dir">
            <span>独立备份目录（可选，仅留最新有效恢复点）</span>
            <span className="settings-unit">留空 = 单盘模式</span>
          </label>
          <input id="setting-indep-backup-dir" className="mono" type="text" value={draft.backup_independent_dir ?? ""} placeholder="留空表示单盘模式，如 /data-backup/stackpier" disabled={!editable}
            onChange={e => updateDraft("backup_independent_dir", e.target.value)} />
          {!(draft.backup_independent_dir ?? "").trim()
            ? <span className="settings-hint">当前为空：进入单盘模式，直接在主备份目录生成归档，跳过跨盘复制。</span>
            : (inspectResult?.independent ?? server.backup_storage_inspection?.independent) && <span className="settings-hint">
              挂载点：{(inspectResult?.independent ?? server.backup_storage_inspection?.independent)?.mount_point || "未知"} · 可用空间：{formatSize((inspectResult?.independent ?? server.backup_storage_inspection?.independent)?.free_bytes)} · 物理盘：{(inspectResult?.independent ?? server.backup_storage_inspection?.independent)?.physical_disk || "unknown"}
            </span>}
          {fieldErrorOf(error, "backup_independent_dir") && <span className="settings-field-error">{fieldErrorOf(error, "backup_independent_dir")}</span>}
        </div>

        <div className="settings-field-row">
          <div className="settings-field-label">
            <span>备份路径与物理盘检测</span>
            <span className="settings-unit">基于当前输入实时探测，不保存配置</span>
          </div>
          <div className="settings-key-row">
            <button type="button" className="button" disabled={inspecting} onClick={() => void inspectPaths()}>
              <Icon name="hard-drive" size={15} />{inspecting ? "正在检测…" : "检测路径与物理盘"}
            </button>
          </div>
          <ErrorNotice error={inspectError} />
          {(() => {
            const activeInspect = inspectResult ?? server.backup_storage_inspection;
            if (!activeInspect) return null;
            return <div className="settings-readonly-box" aria-live="polite">
              <span>模式：{activeInspect.storage_mode === "dual" ? "双盘模式" : "单盘模式"} · 物理盘关系：{activeInspect.same_physical_disk === "yes" ? "同一物理盘" : activeInspect.same_physical_disk === "no" ? "不同物理盘" : activeInspect.same_physical_disk === "unknown" ? "unknown（无法确定）" : "n/a"}</span>
              <small>主盘：{activeInspect.primary.path} · 挂载 {activeInspect.primary.mount_point || "未知"} · 可用 {formatSize(activeInspect.primary.free_bytes)} · 物理盘 {activeInspect.primary.physical_disk || "unknown"}{activeInspect.primary.error ? ` · 错误：${activeInspect.primary.error}` : ""}</small>
              {activeInspect.independent && <small>独立盘：{activeInspect.independent.path} · 挂载 {activeInspect.independent.mount_point || "未知"} · 可用 {formatSize(activeInspect.independent.free_bytes)} · 物理盘 {activeInspect.independent.physical_disk || "unknown"}{activeInspect.independent.error ? ` · 错误：${activeInspect.independent.error}` : ""}</small>}
              {activeInspect.same_physical_disk === "yes" && (
                <span className="settings-warning">主备份目录与独立备份目录位于同一物理盘，可能影响机械硬盘归档性能（不禁止保存）。</span>
              )}
              {activeInspect.same_physical_disk === "unknown" && (
                <span className="settings-hint">未能识别两目录是否位于同一物理盘，请结合服务器挂载拓扑人工核实。</span>
              )}
              {activeInspect.warnings?.filter(w => w !== "same_physical_disk").map(w => (
                <span key={w} className="settings-warning">{w}</span>
              ))}
            </div>;
          })()}
        </div>
      </div>
    </section>

    {backupOnly && <p className="settings-warning">修改目录不会自动搬迁历史数据。如需迁移，请返回存储设置预览并校验。</p>}

    {/* 5. 业务备份限制 */}
    <section className="panel" hidden={category !== "业务备份"}>
      <div className="panel-header">
        <div>
          <h2><Icon name="file-archive" size={20} />业务备份限制</h2>
        </div>
      </div>
      <div className="settings-fields">
        <div className="settings-field-row" data-invalid={Boolean(fieldErrorOf(error, "backup_limits.fetch_concurrency"))}>
          <label className="settings-field-label" htmlFor="setting-bl-fetch">并发拉取数</label>
          <div className="settings-number">
            <input id="setting-bl-fetch" type="number" aria-describedby="setting-bl-fetch-unit" min={1} step={1} value={draft.backup_limits.fetch_concurrency} disabled={!editable}
              onChange={e => updateLimit("fetch_concurrency", parseIntInput(e.target.value, draft.backup_limits.fetch_concurrency))} />
            <span className="settings-unit" id="setting-bl-fetch-unit">≥ 1</span>
          </div>
          {fieldErrorOf(error, "backup_limits.fetch_concurrency") && <span className="settings-field-error">{fieldErrorOf(error, "backup_limits.fetch_concurrency")}</span>}
        </div>

        <div className="settings-field-row" data-invalid={Boolean(fieldErrorOf(error, "backup_limits.destination_concurrency"))}>
          <label className="settings-field-label" htmlFor="setting-bl-dest">目的地并发复制数</label>
          <div className="settings-number">
            <input id="setting-bl-dest" type="number" aria-describedby="setting-bl-dest-unit" min={1} step={1} value={draft.backup_limits.destination_concurrency} disabled={!editable}
              onChange={e => updateLimit("destination_concurrency", parseIntInput(e.target.value, draft.backup_limits.destination_concurrency))} />
            <span className="settings-unit" id="setting-bl-dest-unit">≥ 1</span>
          </div>
          {fieldErrorOf(error, "backup_limits.destination_concurrency") && <span className="settings-field-error">{fieldErrorOf(error, "backup_limits.destination_concurrency")}</span>}
        </div>

        <div className="settings-field-row" data-invalid={Boolean(fieldErrorOf(error, "backup_limits.min_free_bytes"))}>
          <label className="settings-field-label" htmlFor="setting-bl-minfree">
            <span>主库最低保留空间</span><span className="settings-unit">{draft.backup_limits.min_free_bytes.toLocaleString("zh-CN")} 字节</span>
          </label>
          <ByteSizeInput id="setting-bl-minfree" label="主库最低保留空间" value={draft.backup_limits.min_free_bytes}
            disabled={!editable} defaultUnit="GiB" onChange={bytes => updateLimit("min_free_bytes", bytes)} />
          {fieldErrorOf(error, "backup_limits.min_free_bytes") && <span className="settings-field-error">{fieldErrorOf(error, "backup_limits.min_free_bytes")}</span>}
        </div>

        <div className="settings-field-row" data-invalid={Boolean(fieldErrorOf(error, "backup_limits.max_item_bytes"))}>
          <label className="settings-field-label" htmlFor="setting-bl-maxitem">
            <span>单项归档大小上限</span><span className="settings-unit">{draft.backup_limits.max_item_bytes.toLocaleString("zh-CN")} 字节</span>
          </label>
          <ByteSizeInput id="setting-bl-maxitem" label="单项归档大小上限" value={draft.backup_limits.max_item_bytes}
            disabled={!editable} defaultUnit="GiB" onChange={bytes => updateLimit("max_item_bytes", bytes)} />
          {fieldErrorOf(error, "backup_limits.max_item_bytes") && <span className="settings-field-error">{fieldErrorOf(error, "backup_limits.max_item_bytes")}</span>}
        </div>

        <div className="settings-field-row" data-invalid={Boolean(fieldErrorOf(error, "backup_limits.max_entries"))}>
          <label className="settings-field-label" htmlFor="setting-bl-entries">归档最大条目数</label>
          <div className="settings-number">
            <input id="setting-bl-entries" type="number" aria-describedby="setting-bl-entries-unit" min={1} step={1000} value={draft.backup_limits.max_entries} disabled={!editable}
              onChange={e => updateLimit("max_entries", parseIntInput(e.target.value, draft.backup_limits.max_entries))} />
            <span className="settings-unit" id="setting-bl-entries-unit">≥ 1</span>
          </div>
          {fieldErrorOf(error, "backup_limits.max_entries") && <span className="settings-field-error">{fieldErrorOf(error, "backup_limits.max_entries")}</span>}
        </div>

        <div className="settings-field-row" data-invalid={Boolean(fieldErrorOf(error, "backup_limits.export_timeout_sec"))}>
          <label className="settings-field-label" htmlFor="setting-bl-export">备份导出超时</label>
          <div className="settings-number">
            <input id="setting-bl-export" type="number" aria-describedby="setting-bl-export-unit" min={1} step={60} value={draft.backup_limits.export_timeout_sec} disabled={!editable}
              onChange={e => updateLimit("export_timeout_sec", parseIntInput(e.target.value, draft.backup_limits.export_timeout_sec))} />
            <span className="settings-unit" id="setting-bl-export-unit">秒（≥ 1）</span>
          </div>
          {fieldErrorOf(error, "backup_limits.export_timeout_sec") && <span className="settings-field-error">{fieldErrorOf(error, "backup_limits.export_timeout_sec")}</span>}
        </div>

        <div className="settings-field-row" data-invalid={Boolean(fieldErrorOf(error, "backup_limits.archive_timeout_sec"))}>
          <label className="settings-field-label" htmlFor="setting-bl-archive">归档与复制超时</label>
          <div className="settings-number">
            <input id="setting-bl-archive" type="number" aria-describedby="setting-bl-archive-unit" min={1} step={60} value={draft.backup_limits.archive_timeout_sec ?? 3600} disabled={!editable}
              onChange={e => updateLimit("archive_timeout_sec", parseIntInput(e.target.value, draft.backup_limits.archive_timeout_sec ?? 3600))} />
            <span className="settings-unit" id="setting-bl-archive-unit">秒（≥ 1）</span>
          </div>
          {fieldErrorOf(error, "backup_limits.archive_timeout_sec") && <span className="settings-field-error">{fieldErrorOf(error, "backup_limits.archive_timeout_sec")}</span>}
        </div>

        <div className="settings-field-row" data-invalid={Boolean(fieldErrorOf(error, "backup_limits.no_progress_timeout_sec"))}>
          <label className="settings-field-label" htmlFor="setting-bl-noprogress">无进度超时</label>
          <div className="settings-number">
            <input id="setting-bl-noprogress" type="number" aria-describedby="setting-bl-noprogress-unit" min={1} step={10} value={draft.backup_limits.no_progress_timeout_sec} disabled={!editable}
              onChange={e => updateLimit("no_progress_timeout_sec", parseIntInput(e.target.value, draft.backup_limits.no_progress_timeout_sec))} />
            <span className="settings-unit" id="setting-bl-noprogress-unit">秒（≥ 1）</span>
          </div>
          {fieldErrorOf(error, "backup_limits.no_progress_timeout_sec") && <span className="settings-field-error">{fieldErrorOf(error, "backup_limits.no_progress_timeout_sec")}</span>}
        </div>
      </div>
    </section>

    {/* 6. 备份副本目的地 */}
    <section className="panel" hidden={category !== "业务备份"}>
      <div className="panel-header">
        <div>
          <h2><Icon name="hard-drive" size={20} />备份副本目的地</h2>
          <p>登记额外的挂载盘、本地目录或同步目录作为业务备份副本目的地。</p>
        </div>
        <button type="button" className="button" disabled={!editable} onClick={addDestination}>
          <Icon name="plus" size={15} />添加目的地
        </button>
      </div>
      <div className="panel-body settings-collection">
        {draft.backup_destinations.length === 0 && <p className="settings-empty-inline">尚未配置副本目的地。</p>}
        {draft.backup_destinations.map((dest, index) => {
          const p = `backup_destinations[${index}]`;
          return <div className="settings-item" key={index}>
            <div className="settings-item-header">
              <strong>目的地 #{index + 1}{dest.id ? ` · ${dest.id}` : ""}</strong>
              <button type="button" className="button ghost" disabled={!editable} onClick={() => removeDestination(index)}>
                <Icon name="trash" size={15} />移除
              </button>
            </div>
            <div className="form-grid">
              <div className="settings-field-row" data-invalid={Boolean(fieldErrorOf(error, `${p}.id`))}>
                <label className="settings-field-label" htmlFor={`dest-id-${index}`}><span>目的地 ID</span></label>
                <input id={`dest-id-${index}`} className="mono" type="text" placeholder="usb-disk-1" value={dest.id} disabled={!editable}
                  onChange={e => updateDestination(index, { id: e.target.value })} />
                {fieldErrorOf(error, `${p}.id`) && <span className="settings-field-error">{fieldErrorOf(error, `${p}.id`)}</span>}
              </div>

              <div className="settings-field-row" data-invalid={Boolean(fieldErrorOf(error, `${p}.kind`))}>
                <label className="settings-field-label" htmlFor={`dest-kind-${index}`}><span>类型</span></label>
                <select id={`dest-kind-${index}`} value={dest.kind} disabled={!editable}
                  onChange={e => updateDestination(index, { kind: e.target.value as BackupDestination["kind"] })}>
                  <option value="directory">本地目录（directory）</option>
                  <option value="mount">挂载盘（mount）</option>
                  <option value="sync">同步目录（sync）</option>
                </select>
                {fieldErrorOf(error, `${p}.kind`) && <span className="settings-field-error">{fieldErrorOf(error, `${p}.kind`)}</span>}
              </div>

              <div className="settings-field-row full" data-invalid={Boolean(fieldErrorOf(error, `${p}.path`))}>
                <label className="settings-field-label" htmlFor={`dest-path-${index}`}><span>目标路径（绝对路径）</span></label>
                <input id={`dest-path-${index}`} className="mono" type="text" placeholder="/mnt/backup/stackpier" value={dest.path} disabled={!editable}
                  onChange={e => updateDestination(index, { path: e.target.value })} />
                {fieldErrorOf(error, `${p}.path`) && <span className="settings-field-error">{fieldErrorOf(error, `${p}.path`)}</span>}
              </div>

              <div className="settings-field-row" data-invalid={Boolean(fieldErrorOf(error, `${p}.min_free_bytes`))}>
                <label className="settings-field-label" htmlFor={`dest-minfree-${index}`}>
                  <span>最低保留空间</span><span className="settings-unit">{dest.min_free_bytes.toLocaleString("zh-CN")} 字节</span>
                </label>
                <ByteSizeInput id={`dest-minfree-${index}`} label={`目的地 #${index + 1} 最低保留空间`} value={dest.min_free_bytes}
                  disabled={!editable} defaultUnit="GiB" onChange={bytes => updateDestination(index, { min_free_bytes: bytes })} />
                {fieldErrorOf(error, `${p}.min_free_bytes`) && <span className="settings-field-error">{fieldErrorOf(error, `${p}.min_free_bytes`)}</span>}
              </div>

              {dest.kind === "mount" && <>
                <div className="settings-field-row" data-invalid={Boolean(fieldErrorOf(error, `${p}.expected_device`))}>
                  <label className="settings-field-label" htmlFor={`dest-dev-${index}`}><span>预期设备标识</span></label>
                  <input id={`dest-dev-${index}`} className="mono" type="text" placeholder="/dev/sdb1 或 UUID" value={dest.expected_device ?? ""} disabled={!editable}
                    onChange={e => updateDestination(index, { expected_device: e.target.value })} />
                  {fieldErrorOf(error, `${p}.expected_device`) && <span className="settings-field-error">{fieldErrorOf(error, `${p}.expected_device`)}</span>}
                </div>
                <div className="settings-field-row full" data-invalid={Boolean(fieldErrorOf(error, `${p}.mount_point`))}>
                  <label className="settings-field-label" htmlFor={`dest-mount-${index}`}><span>挂载点（必须包含目标路径）</span></label>
                  <input id={`dest-mount-${index}`} className="mono" type="text" placeholder="/mnt/backup" value={dest.mount_point ?? ""} disabled={!editable}
                    onChange={e => updateDestination(index, { mount_point: e.target.value })} />
                  {fieldErrorOf(error, `${p}.mount_point`) && <span className="settings-field-error">{fieldErrorOf(error, `${p}.mount_point`)}</span>}
                </div>
              </>}
            </div>
          </div>;
        })}
      </div>
    </section>

    {/* 7. HTTPS Webhook 通知 */}
    <section className="panel" hidden={category !== "通知"}>
      <div className="panel-header">
        <div>
          <h2><Icon name="radio" size={20} />HTTPS Webhook 通知</h2>
          <p>供「备份管理」与「证书管理」按 ID 共用的 HTTPS 通知目标。</p>
        </div>
        <button type="button" className="button" disabled={!editable} onClick={addWebhook}>
          <Icon name="plus" size={15} />添加 Webhook
        </button>
      </div>
      <div className="panel-body settings-collection">
        {draft.backup_webhooks.length === 0 && <p className="settings-empty-inline">尚未配置 Webhook 通知目标。</p>}
        {draft.backup_webhooks.map((hook, index) => {
          const p = `backup_webhooks[${index}]`;
          return <div className="settings-item" key={index}>
            <div className="settings-item-header">
              <strong>Webhook #{index + 1}{hook.id ? ` · ${hook.id}` : ""}</strong>
              <button type="button" className="button ghost" disabled={!editable} onClick={() => removeWebhook(index)}>
                <Icon name="trash" size={15} />移除
              </button>
            </div>
            <div className="form-grid">
              <div className="settings-field-row" data-invalid={Boolean(fieldErrorOf(error, `${p}.id`))}>
                <label className="settings-field-label" htmlFor={`hook-id-${index}`}><span>Webhook ID</span></label>
                <input id={`hook-id-${index}`} className="mono" type="text" placeholder="ops-alert" value={hook.id} disabled={!editable}
                  onChange={e => updateWebhook(index, { id: e.target.value })} />
                {fieldErrorOf(error, `${p}.id`) && <span className="settings-field-error">{fieldErrorOf(error, `${p}.id`)}</span>}
              </div>

              <div className="settings-field-row" data-invalid={Boolean(fieldErrorOf(error, `${p}.credential_file`))}>
                <label className="settings-field-label" htmlFor={`hook-cred-${index}`}><span>凭据文件路径（可选）</span></label>
                <input id={`hook-cred-${index}`} className="mono" type="text" placeholder="/etc/stackpier/webhook.token" value={hook.credential_file} disabled={!editable}
                  onChange={e => updateWebhook(index, { credential_file: e.target.value })} />
                {fieldErrorOf(error, `${p}.credential_file`) && <span className="settings-field-error">{fieldErrorOf(error, `${p}.credential_file`)}</span>}
              </div>

              <div className="settings-field-row full" data-invalid={Boolean(fieldErrorOf(error, `${p}.url`))}>
                <label className="settings-field-label" htmlFor={`hook-url-${index}`}><span>HTTPS 地址</span></label>
                <input id={`hook-url-${index}`} className="mono" type="url" placeholder="https://hooks.example.com/notify" value={hook.url} disabled={!editable}
                  onChange={e => updateWebhook(index, { url: e.target.value })} />
                {fieldErrorOf(error, `${p}.url`) && <span className="settings-field-error">{fieldErrorOf(error, `${p}.url`)}</span>}
              </div>

              <div className="settings-field-row full" data-invalid={Boolean(fieldErrorOf(error, `${p}.allowed_cidrs`))}>
                <label className="settings-field-label" htmlFor={`hook-cidrs-${index}`}><span>允许解析的目标网段（CIDR，逗号或换行分隔）</span></label>
                <input id={`hook-cidrs-${index}`} className="mono" type="text" placeholder="198.51.100.0/24, 203.0.113.0/24" value={hook.allowed_cidrs_text} disabled={!editable}
                  onChange={e => updateWebhook(index, { allowed_cidrs_text: e.target.value })} />
                {fieldErrorOf(error, `${p}.allowed_cidrs`) && <span className="settings-field-error">{fieldErrorOf(error, `${p}.allowed_cidrs`)}</span>}
              </div>
            </div>
          </div>;
        })}
      </div>
    </section>

    {op && record && op.status !== "restarting" && <div className="settings-record" aria-live="polite">
      <span>最近操作　{formatDate(op.updated_at)}　·　{record[0]}</span>
      <button type="button" className="button ghost" onClick={() => setShowRecord(true)}>查看应用记录</button>
      {showRecord && <Dialog title="最近配置应用记录" busy={false} close={() => setShowRecord(false)}>
        <div className="dialog-body">
          <Badge value={record[1]} label={record[0]} />
          <p>{formatDate(op.updated_at)}</p>
          <p>{op.message}</p>
        </div>
      </Dialog>}
    </div>}

    {/* 浮动保存操作栏 */}
    {backupOnly && !dirty && <div className="dialog-actions">
      <a className="button" href="#/backups/storage">返回</a>
      {server.can_write && !readOnly && <button type="button" className="button primary" disabled>保存设置</button>}
    </div>}
    {dirty && server.can_write && !readOnly && !isRestarting && <div className="settings-sticky-bar" role="region" aria-label="保存系统设置">
      <p role="status">已修改 {changedKeys.length} 项</p>
      <div className="settings-summary-actions">
        <button type="button" className="button ghost" disabled={submitting} onClick={discardChanges}>放弃更改</button>
        <button type="button" className={canRestart ? "button" : "button primary"} disabled={submitting || conflict}
          onClick={() => handleSaveRequest(false)}>
          {submitting ? "正在保存…" : "保存设置"}
        </button>
        {canRestart && <button type="button" className="button primary" disabled={submitting || conflict}
          onClick={() => handleSaveRequest(true)}>
          <Icon name="refresh" size={15} />{submitting ? "正在提交…" : "保存并重启"}
        </button>}
      </div>
    </div>}

    {/* 高风险保存或重启确认弹窗 */}
    {confirmSave && <Dialog title={confirmSave.restart ? "保存配置并重启服务" : "确认保存高风险配置"}
      close={() => setConfirmSave(undefined)} busy={submitting}>
      <div className="dialog-body">
        <p>本次将修改以下设置并写入 <code>config.json</code>：</p>
        <ul className="settings-confirm-list">
          {changedKeys.map(key => {
            const before = server.settings[key];
            const after = normalizedDraft?.[key];
            return <li key={key}><strong>{fieldNames[key]}</strong>
              {typeof before !== "object" && typeof after !== "object" && <span>　{before} → {after}</span>}
            </li>;
          })}
        </ul>
        {highRiskChanges.includes("listen_addr") && <p className="settings-warning">监听地址已变更：若通过反向代理访问，重启后需同步更新上游地址，否则控制台可能暂时失联。</p>}
        {highRiskChanges.includes("artifact_dir") && <p className="settings-warning">项目模板目录已变更：系统不会自动搬迁已有模板文件，请确保主机目录权限与数据已准备就绪。</p>}
        {highRiskChanges.includes("workload_backup_dir") && <p className="settings-warning">业务备份主库目录已变更：系统不会自动迁移历史备份，重启后请在「备份管理 → 存储设置」核对索引。</p>}
        {confirmSave.restart && <p className="muted">保存后将立即重启 StackPier 管理端（已部署的工作负载不受影响）。如果新配置 30 秒内未通过健康与鉴权检查，本机更新服务会自动恢复原配置并重新拉起服务。</p>}
      </div>
      <footer className="dialog-actions">
        <button type="button" className="button" disabled={submitting} onClick={() => setConfirmSave(undefined)}>取消</button>
        <button type="button" className="button primary" disabled={submitting || conflict} onClick={() => void submitSave(confirmSave.restart)}>
          {submitting ? "正在提交…" : confirmSave.restart ? "确认保存并重启" : "确认保存"}
        </button>
      </footer>
    </Dialog>}

    {/* 仅重启确认弹窗 */}
    {confirmRestart && <Dialog title="立即重启 StackPier 服务" close={() => setConfirmRestart(false)} busy={submitting}>
      <div className="dialog-body">
        <p>重启将加载当前磁盘 <code>config.json</code> 中的已保存设置，控制台会短暂断开约数秒，已部署的工作负载继续运行。</p>
        {pendingLabels && <p>待生效项：<strong>{pendingLabels}</strong></p>}
        {server.master_key_changed_pending && <p className="settings-warning">访问密钥即将生效，重启完成后请使用新密钥重新验证会话。</p>}
        <p className="muted">重启前须等待当前部署、备份、证书或服务器删除任务完成。</p>
      </div>
      <footer className="dialog-actions">
        <button type="button" className="button" disabled={submitting} onClick={() => setConfirmRestart(false)}>取消</button>
        <button type="button" className="button primary" disabled={submitting} onClick={() => void submitRestartOnly()}>
          {submitting ? "正在提交…" : "确认重启"}
        </button>
      </footer>
    </Dialog>}

    {/* 独立更换访问密钥弹窗 */}
    {keyModal && <MasterKeyDialog
      api={api}
      revision={server.revision}
      canRestart={canRestart}
      minLength={server.defaults.min_master_key_length}
      close={() => setKeyModal(false)}
      onSaved={(data, restart) => {
        query.replace(data);
        setKeyModal(false);
        if (restart) {
          setRestartingWait({ keyChanged: true });
          notify({ title: "新访问密钥已保存，重启请求已受理", tone: "blue", detail: "服务恢复后请使用新密钥重新验证控制台。", persistent: true });
        } else {
          notify({
            title: "新访问密钥已保存", tone: "green",
            detail: data.can_restart
              ? "新访问密钥已写入 config.json，重启服务后将生效。"
              : "新访问密钥已写入 config.json，请在主机手动重启服务后使用新密钥登录。",
          });
        }
      }}
    />}
  </div>;
}

function MasterKeyDialog({ api, revision, canRestart, minLength, close, onSaved }: {
  api: Api;
  revision: string;
  canRestart: boolean;
  minLength: number;
  close: () => void;
  onSaved: (data: SettingsPayload, restart: boolean) => void;
}) {
  const [newKey, setNewKey] = useState("");
  const [visible, setVisible] = useState(false);
  const [backedUp, setBackedUp] = useState(false);
  const [restart, setRestart] = useState(false);
  const [copied, setCopied] = useState("");
  const [submitting, setSubmitting] = useState(false);
  const [error, setError] = useState<unknown>();

  async function copyKey() {
    if (!newKey.trim()) return;
    try {
      await navigator.clipboard.writeText(newKey.trim());
      setCopied("已复制到剪贴板");
    } catch {
      setCopied("无法自动复制，请手动选中并保存新密钥。");
    }
  }

  function generate() {
    const generated = generateRandomHexKey();
    setNewKey(generated);
    setVisible(true);
    setCopied("");
    setError(undefined);
  }

  async function submit() {
    const trimmed = newKey.trim();
    if (Array.from(trimmed).length < minLength) {
      setError(new Error(`新访问密钥至少需要 ${minLength} 个字符。`));
      return;
    }
    if (/\s/.test(trimmed)) {
      setError(new Error("访问密钥不能包含空白字符。"));
      return;
    }
    setSubmitting(true);
    setError(undefined);
    try {
      const { data } = await api<SettingsPayload>(endpoint + "/master-key", {
        method: "POST",
        ...jsonBody({ revision, new_master_key: trimmed, restart }),
      });
      onSaved(data, restart);
    } catch (e) {
      setError(e);
    } finally {
      setSubmitting(false);
    }
  }

  return <Dialog title="更换访问密钥" close={close} busy={submitting}>
    <div className="dialog-body">
      <p>更换后会更新 <code>config.json</code> 中的 <code>master_key</code>。重启生效时，旧密钥将立即失效，当前浏览器会话需要重新输入新密钥。</p>
      <div className="settings-field-row">
        <label className="settings-field-label" htmlFor="new-master-key">
          <span>新访问密钥</span>
          <span className="settings-unit">至少 {minLength} 个非空白字符</span>
        </label>
        <div className="settings-key-input">
          <input id="new-master-key" type={visible ? "text" : "password"} autoComplete="off" spellCheck={false}
            placeholder="输入新访问密钥或点击下方生成" value={newKey} disabled={submitting}
            onChange={e => { setNewKey(e.target.value); setCopied(""); setError(undefined); }} />
          <button type="button" className="icon-button" aria-label={visible ? "隐藏新密钥" : "显示新密钥"}
            onClick={() => setVisible(v => !v)}><Icon name={visible ? "eye-off" : "eye"} size={16} /></button>
        </div>
        <div className="settings-key-tools">
          <button type="button" className="button" disabled={submitting} onClick={generate}>
            <Icon name="zap" size={14} />生成 64 位随机密钥
          </button>
          <button type="button" className="button" disabled={submitting || !newKey.trim()} onClick={() => void copyKey()}>
            <Icon name="copy" size={14} />复制新密钥
          </button>
          {copied && <span className="settings-status-note" role="status">{copied}</span>}
        </div>
      </div>

      {canRestart && <label className="settings-check">
        <input type="checkbox" checked={restart} disabled={submitting} onChange={e => setRestart(e.target.checked)} />
        <span>保存后立即重启服务使新密钥生效（若验证失败会自动回滚旧密钥）</span>
      </label>}

      <label className="settings-check">
        <input type="checkbox" checked={backedUp} disabled={submitting} onChange={e => setBackedUp(e.target.checked)} />
        <span>我已妥善记录新的访问密钥，了解提交后界面不再回显明文。</span>
      </label>

      <ErrorNotice error={error} />
    </div>
    <footer className="dialog-actions">
      <button type="button" className="button" disabled={submitting} onClick={close}>取消</button>
      <button type="button" className="button primary" disabled={submitting || !backedUp || !newKey.trim()}
        onClick={() => void submit()}>
        {submitting ? "正在提交…" : restart ? "确认更换并重启" : "确认保存新密钥"}
      </button>
    </footer>
  </Dialog>;
}
