import {
  Activity, ArrowDown, ArrowDownLeft, ArrowDownToLine, ArrowLeft, ArrowRight,
  ArrowUp, ArrowUpRight, Box, ChartNoAxesCombined, Check, ChevronsUpDown, ChevronDown,
  ChevronLeft, ChevronRight, Circle, CircleAlert, CircleCheck, ClipboardList, Clock3,
  Cloud, CodeXml, Copy, Cpu, Database, Download, Ellipsis, ExternalLink, Eye, EyeOff,
  FileArchive, FileText, Globe, HardDrive, KeyRound, Layers3, LayoutDashboard, Link2, ListTodo,
  LoaderCircle, LockKeyhole, LogIn, LogOut, Maximize, MemoryStick, Menu, Minimize, Monitor, Moon, Network, Package, PanelLeft,
  Pause, Pencil, Play, PlugZap, Plus, Radio, RefreshCw, Replace, Search, Server, Settings, ShieldCheck,
  SquareTerminal, Sun, Terminal, Trash2, Upload, UploadCloud, Wifi, WifiOff, X, Zap,
} from "lucide-react";
import type { LucideIcon } from "lucide-react";
import { useLayoutEffect, useRef, type ReactNode, type RefObject } from "react";
import { ApiError } from "./api";

const icons: Record<string, LucideIcon> = {
  activity: Activity, "arrow-down": ArrowDown, "arrow-left": ArrowLeft,
  "arrow-right": ArrowRight, "arrow-up": ArrowUp, "arrow-up-right": ArrowUpRight,
  "arrow-down-left": ArrowDownLeft, "arrow-down-to-line": ArrowDownToLine,
  box: Box, chart: ChartNoAxesCombined, check: Check, "chevron-down": ChevronDown,
  "chevron-left": ChevronLeft, "chevron-right": ChevronRight, "chevrons-up-down": ChevronsUpDown,
  circle: Circle, "circle-alert": CircleAlert, "circle-check": CircleCheck, clock: Clock3,
  "clipboard-list": ClipboardList, cloud: Cloud, code: CodeXml, copy: Copy, cpu: Cpu,
  dashboard: LayoutDashboard, database: Database, download: Download, ellipsis: Ellipsis,
  "external-link": ExternalLink, eye: Eye, "eye-off": EyeOff, "file-archive": FileArchive,
  "file-text": FileText, globe: Globe, "hard-drive": HardDrive, key: KeyRound, layers: Layers3, link: Link2,
  loader: LoaderCircle, lock: LockKeyhole, "log-in": LogIn, "log-out": LogOut, memory: MemoryStick,
  panel: PanelLeft, menu: Menu, monitor: Monitor, moon: Moon, network: Network, package: Package, pause: Pause, pencil: Pencil,
  maximize: Maximize, minimize: Minimize, play: Play, plug: PlugZap, plus: Plus, radio: Radio,
  refresh: RefreshCw, replace: Replace, search: Search,
  server: Server, settings: Settings, shield: ShieldCheck, sun: Sun, terminal: Terminal, "square-terminal": SquareTerminal,
  tasks: ListTodo, trash: Trash2, upload: Upload, "upload-cloud": UploadCloud,
  wifi: Wifi, "wifi-off": WifiOff, x: X, zap: Zap,
};

export function useModal(trigger?: RefObject<HTMLElement | null>) {
  const ref = useRef<HTMLDialogElement>(null);
  useLayoutEffect(() => {
    const dialog = ref.current!;
    // An async preview can temporarily disable (and blur) its trigger.
    if (document.activeElement === document.body) trigger?.current?.focus({ preventScroll: true });
    dialog.showModal();
    // Close before React detaches the dialog so the browser restores focus.
    return () => dialog.close();
  }, [trigger]);
  return ref;
}

export function Icon({ name, size = 18 }: { name: string; size?: number }) {
  const Glyph = icons[name] ?? Circle;
  return <Glyph size={size} strokeWidth={1.8} aria-hidden="true" />;
}

const states: Record<string, [label: string, tone: string]> = {
  root_required: ["需要迁移至 root SSH", "amber"], online: ["在线", "green"], offline: ["离线", "red"], unknown: ["待探测", "neutral"],
  running: ["运行中", "green"], stopped: ["已停止", "neutral"], failed: ["失败", "red"],
  enabled: ["已启用", "green"], disabled: ["已停用", "neutral"],
  deploying: ["部署中", "blue"], removing: ["卸载中", "blue"],
  server_offline: ["服务器离线", "red"], pending: ["排队中", "amber"],
  succeeded: ["成功", "green"], in_use: ["使用中", "blue"], unused: ["未使用", "neutral"],
  uninstalled: ["已卸载", "neutral"], absent: ["已不存在", "neutral"], connected: ["已连接", "green"],
  referenced: ["已引用", "blue"], unreferenced: ["未引用", "neutral"], detached: ["已脱离", "amber"],
  configured_only: ["仅配置", "neutral"], synced: ["已同步", "green"],
  confirmed: ["已确认", "green"], not_started: ["未开始", "neutral"],
  deleted: ["已删除", "neutral"], conflict: ["冲突拒绝", "amber"],
  ready: ["就绪", "green"], unavailable: ["不可用", "red"], available: ["可用", "green"],
  quarantined: ["已隔离", "amber"], deleting: ["删除中", "amber"], staging: ["暂存中", "blue"],
  needs_review: ["待核实", "amber"], queued: ["排队中", "amber"], waiting: ["等待中", "neutral"],
  cancelled: ["已取消", "neutral"], partial: ["部分成功", "amber"], skipped: ["已跳过", "neutral"],
  uploading: ["上传中", "blue"], sent: ["已发送", "green"], passed: ["已通过", "green"], unverified: ["未验证", "neutral"],
  syncing: ["同步中", "blue"], unchanged: ["无变化", "green"], rolled_back: ["已回滚", "amber"], superseded: ["已替代", "neutral"],
};

export function Badge({ value, label }: { value: string; label?: string }) {
  const [text, tone] = states[value] ?? [value || "—", "neutral"];
  return <span className="badge" data-tone={tone}><span aria-hidden="true" />{label ?? text}</span>;
}

export function SearchField({ label, placeholder, value, onChange }: {
  label: string; placeholder: string; value: string; onChange: (text: string) => void;
}) {
  return <label className="search-field">
    <Icon name="search" size={16} />
    <input type="search" aria-label={label} placeholder={placeholder} value={value} onChange={event => onChange(event.target.value)} />
  </label>;
}

export function FilterToggle({ label, active, onChange }: { label: string; active: boolean; onChange: (value: boolean) => void }) {
  return <button type="button" className="button filter-toggle" aria-pressed={active} onClick={() => onChange(!active)}>
    <Icon name={active ? "check" : "plus"} size={15} />{label}
  </button>;
}

export function Empty({ title, description, children }: {
  title: string;
  description?: string;
  children?: ReactNode;
}) {
  return <div className="empty-state">
    <span className="empty-icon"><Icon name="layers" size={21} /></span>
    <strong>{title}</strong>
    {description && <p>{description}</p>}
    {children}
  </div>;
}

const errorLabels: Record<string, string> = {
  UNAUTHORIZED: "访问密钥无效或已失效，请重新输入。",
  NOT_FOUND: "未找到这项资源，它可能已被移除。",
  SSH_AUTH_FAILED: "SSH 认证失败，请核对目标服务器的账号和凭据。",
  SSH_HOSTKEY_MISMATCH: "SSH 主机指纹与已信任的指纹不符，请先核实目标服务器身份。",
  REMOTE_PERMISSION_DENIED: "远端权限不足，请核对 SSH 账号的路径访问权限及 sudo 配置。",
  SSH_CONNECT_FAILED: "无法连接目标服务器。",
  SSH_TIMEOUT: "SSH 请求超时。",
  ARTIFACT_IN_USE: "该成品仍被工作负载或任务引用。",
  SERVER_HAS_WORKLOADS: "该服务器仍关联工作负载。",
  PAYLOAD_TOO_LARGE: "文件或请求超出后端大小限制。",
  RATE_LIMITED: "Cloudflare 请求频率受限，请稍后重试。",
  CLOUDFLARE_API_FAILED: "Cloudflare API 请求失败，请核对凭据权限或稍后重试。",
};

const mappingErrors: Record<string, string> = {
  certificate_snapshot_invalid: "证书快照与当前实例不兼容，或无法核实密钥和文件，已阻止恢复。",
  backup_generation_unsupported: "已使用业务备份，不能手动回滚到不支持业务备份的版本。",
  backup_in_use: "其他操作正在使用这份备份。请等待操作完成后再试。",
  backup_protected: "这份备份已受保护，请先核对保护范围。",
  insufficient_space: "可用空间不足，请检查暂存空间和保留容量。",
  mount_changed: "挂载身份已变化，请先核实设备和挂载点。",
  store_unavailable: "备份库不可用，请检查目录、权限和挂载状态。",
  reconciliation_required: "请先在存储设置核对备份索引。",
  revision_changed: "配置已更新，请刷新后重试。",
  method_changed: "备份方法已变化，请重新核对执行权限。",
  request_mismatch: "请求与原受理内容不一致，请核对操作记录。",
  restore_consumed: "本次恢复已完成，不能重复导入。",
  result_unknown: "结果尚未核实，请先查询原操作。",
  source_unverified: "无法核实实际发布配置，请检查来源实例。",
  snapshot_missing: "目标版本快照缺失，请选择兼容版本。",
  unsafe_target: "恢复目标不安全，请检查目标目录和文件归属。",
  format_mismatch: "备份格式与恢复定义不匹配。",
  namespace_residuals_exist: "此服务器上的工作负载标识已有路径占用或历史映射残留。请核对下列路径和服务器存储中的映射目标。确认数据归属后，由管理员处理残留，使工作目录路径不存在。空目录和符号链接（含断链）也算占用。",
  mapping_target_occupied: "目标路径仍被容器或卷使用。",
  mapping_target_in_use: "当前工作负载配置仍引用此路径。",
  mapping_target_not_deletable: "该目标当前不具备远端删除条件，请核对同步状态和最近删除回执。",
  mapping_target_path_conflict: "目标路径与有效映射或部署文件重叠。",
  mapping_target_check_unconfirmed: "无法确认目标路径的占用情况。",
  restart_unsupported: "当前运行模式不支持在线重启服务，请仅保存后在主机手动重启。",
  config_readonly: "当前环境不支持在线修改配置文件。",
  sync_targets_exist: "存在关联的服务器证书同步关系，请先解除关系后再继续。",
  acme_challenge_active: "该记录正在用于证书 DNS 验证，禁止编辑或删除。",
  record_changed: "该 DNS 记录已被其他操作更新，请刷新列表后重试。",
  record_conflict: "DNS 记录与现有解析冲突或已存在重复记录。",
  unsupported_record_type: "该记录类型仅支持只读展示，禁止编辑或删除。",
  not_proxiable: "该记录不允许开启 Cloudflare 代理。",
  type_immutable: "不支持修改已有 DNS 记录的类型。",
  system_busy: "系统正在执行更新或恢复，暂时禁止修改 DNS 记录。",
  provider_rejected: "Cloudflare 拒绝了该记录参数，请核对名称、内容或字段配置。",
  credential_denied: "Cloudflare 凭据已停用或缺少所需 Zone / DNS 权限。",
};

export function ErrorNotice({ error }: { error: unknown }) {
  if (!error) return null;
  const message = error instanceof Error ? error.message : "请求失败，请重试。";
  const reason = error instanceof ApiError ? error.details?.reason : undefined;
  const detail = error instanceof ApiError ? (typeof reason === "string" ? mappingErrors[reason] : undefined) ?? errorLabels[error.code] : undefined;
  const paths = error instanceof ApiError && Array.isArray(error.details?.paths)
    ? error.details.paths.filter((path): path is string => typeof path === "string") : [];
  return <div className="error-notice" role="alert">
    <Icon name="circle-alert" size={17} />
    <div>{detail ?? message}
      {detail && error instanceof ApiError && error.code !== "UNAUTHORIZED" && message !== detail && <small>{message}</small>}
      {error instanceof ApiError && typeof error.details?.path === "string" && <small>{error.details.path}</small>}
      {paths.length > 0 && <ul aria-label="相关路径">{paths.map((path, index) => <li key={index}><code>{path}</code></li>)}</ul>}
    </div>
  </div>;
}

const dateFormat = new Intl.DateTimeFormat("zh-CN", {
  month: "2-digit", day: "2-digit", hour: "2-digit", minute: "2-digit", hour12: false,
});

export function formatDate(value?: string | null): string {
  if (!value) return "—";
  const date = new Date(value);
  return Number.isNaN(date.getTime()) ? "—" : dateFormat.format(date);
}

export function hostAddress(server: { host: string; port: number }) {
  const { host, port } = server;
  return `${host.includes(":") && !host.startsWith("[") ? `[${host}]` : host}:${port}`;
}

export function formatSize(bytes?: number | null): string {
  if (bytes == null || !Number.isFinite(bytes) || bytes < 0) return "—";
  const units = ["B", "KiB", "MiB", "GiB", "TiB", "PiB"];
  let value = bytes;
  let unit = 0;
  while (value >= 1024 && unit < units.length - 1) {
    value /= 1024;
    unit++;
  }
  return value.toLocaleString("zh-CN", { maximumFractionDigits: unit ? 1 : 0 }) + " " + units[unit];
}

export function TimerShutdown({ result }: { result: string }) {
  return result === "disabled" ? <p>已核实定时计划已停用。</p>
    : <p role="alert" className="project-warning">无法确认定时器已停用，仍可能触发。请尽快检查目标机。</p>;
}

export const actionLabels: Record<string, string> = {
  backup: "备份",
  certificate_sync: "证书同步",
  deploy: "部署", start: "启动", stop: "停止", restart: "重启", remove: "卸载", trigger: "立即触发",
};

export const workloadLabels: Record<string, string> = {
  binary: "二进制程序", systemd_service: "systemd 服务", docker_compose: "Docker Compose", systemd_timer: "定时任务",
};

export const mappingKindLabels: Record<string, string> = {
  file: "文件", directory: "目录",
};

export const mappingDeleteResultLabels: Record<string, string> = {
  deleted: "已删除", absent: "现场确认已不存在", conflict: "冲突拒绝", unknown: "回执不明", failed: "删除失败",
};

export const mappingResultLabels: Record<string, string> = {
  confirmed: "已确认", unknown: "结果不明", not_started: "未开始",
};

export const syncFailureStageLabels: Record<string, string> = {
  publish: "发布服务",
  prepare: "准备与校验（prepare）",
  sync: "同步文件/目录（sync）",
  deploy_workload: "部署工作负载（deploy_workload）",
};
