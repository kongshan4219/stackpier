import { ApiError, type Envelope } from "./api";

export type UpdatePhase =
  | "downloading"
  | "backing_up"
  | "installing"
  | "verifying"
  | "rolling_back"
  | "succeeded"
  | "failed"
  | "rolled_back"
  | "recovery_required";

export type UpdateOperation = {
  kind?: "restore" | "update";
  status: UpdatePhase;
  previous_version: string;
  version: string;
  updated_at: string;
  message: string;
  backup: string;
};

export type LocalUpdateStatus = {
  current_version: string;
  enabled: boolean;
  self_update: boolean;
  reason: string;
  operation: UpdateOperation | null;
};

export type ReleaseInfo = {
  version: string;
  published_at: string;
  notes: string;
  url: string;
  newer: boolean;
  installable: boolean;
};

export type LocalBackupSnapshot = {
  id: string;
  version: string;
  created_at: string;
  size_bytes: number;
  has_templates: boolean;
  can_delete: boolean;
  can_restore: boolean;
  reason: string;
  backup_impact: { used: boolean; requires_reconciliation: boolean };
};

const versionPattern = /^v(0|[1-9][0-9]{0,8})\.(0|[1-9][0-9]{0,8})\.(0|[1-9][0-9]{0,8})(-pre)?$/;
const backupIdPattern = /^[a-f0-9]{32}$/;
const latestVersion = "v0.12.0";
const preV060RestoreReason = "v0.6.0 起采用 UUID 模板目录，不能回滚到此前版本，仅支持查看或删除。";
const backupDirPrefix = "/opt/stackpier-server/backups/";
const releaseBaseUrl = "https://github.com/kongshan4219/stackpier/releases/tag/";

const localReleaseNotes = [
  "### 核心更新（本地合成样例）",
  "",
  "**本发行说明仅用于交互原型演练，不连接 GitHub 或真实更新服务。**",
  "",
  "- 增强管理端自更新与本机快照回滚的状态核验流程。",
  "- 优化跨版本升级提示，明确 `v0.6.0` 起 UUID 模板目录的回滚边界。",
  "- 细化重启等待、自动重连和人工恢复的错误说明。",
  "",
  "#### 升级前检查清单",
  "",
  "- [x] 确认当前无进行中的部署或备份批次",
  "- [x] 核对本机 `config.json` 与备份目录可用空间",
  "- [ ] 升级完成后重新加载控制台并核对版本",
  "",
  "> 工作负载备份位于「备份管理」，与「系统更新 → 本机备份」相互独立。",
  "",
  "```sh",
  "# 原型示例命令（不会在本机执行）",
  "stackpier version",
  "```",
  "",
  "| 模块 | 变更摘要 | 影响范围 |",
  "| --- | --- | --- |",
  "| 管理端 | 更新流程状态展示 | 系统更新 |",
  "| 本机快照 | 回滚条件检查与保护说明 | 平台数据与模板 |",
  "| 更新日志 | 本地 GFM 渲染 | 控制台 |",
  "",
  `查看示例标签说明：[StackPier ${latestVersion}](${releaseBaseUrl}${latestVersion})`,
].join("\n");

type Outcome = "succeeded" | "failed" | "rolled_back" | "recovery_required";

type ActiveOperation = {
  kind: "update" | "restore";
  version: string;
  previousVersion: string;
  startedAt: number;
  backupId: string;
  backupPath: string;
  outcome: Outcome;
  status: UpdatePhase;
  updatedAt: string;
  message: string;
  backup: string;
  finalized: boolean;
  backupCreated: boolean;
  lostReceipt: boolean;
};

type ParsedVersion = { major: number; minor: number; patch: number; pre: boolean };

function parseVersion(value: string): ParsedVersion | null {
  const match = versionPattern.exec(value);
  if (!match) return null;
  return {
    major: Number(match[1]),
    minor: Number(match[2]),
    patch: Number(match[3]),
    pre: Boolean(match[4]),
  };
}

function isNewer(current: string, target: string): boolean {
  const left = parseVersion(current);
  const right = parseVersion(target);
  if (!right) return false;
  if (!left) return true;
  if (left.major !== right.major) return right.major > left.major;
  if (left.minor !== right.minor) return right.minor > left.minor;
  if (left.patch !== right.patch) return right.patch > left.patch;
  return left.pre && !right.pre;
}

function isPreV060(version: string): boolean {
  return /^v0\.[0-5]\./.test(version);
}

function isPlainObject(value: unknown): value is Record<string, unknown> {
  return typeof value === "object" && value !== null && !Array.isArray(value);
}

function assertOnlyVersionField(body: unknown): string {
  if (!isPlainObject(body)) {
    throw new ApiError(400, "VALIDATION_ERROR", "请求体必须是 JSON 对象。");
  }
  const keys = Object.keys(body);
  if (keys.length !== 1 || keys[0] !== "version" || typeof body.version !== "string") {
    throw new ApiError(400, "VALIDATION_ERROR", "请求仅接受 version 字符串字段。");
  }
  return body.version;
}

function isTerminal(status: UpdatePhase): boolean {
  return status === "succeeded" || status === "failed" || status === "rolled_back" || status === "recovery_required";
}

function toSnapshotId(serial: number): string {
  return ("9f00" + serial.toString(16).padStart(28, "0")).slice(0, 32);
}

function makeDefaultBackups(baseTime: number): LocalBackupSnapshot[] {
  const at = (hoursAgo: number) => new Date(baseTime - hoursAgo * 3_600_000).toISOString();
  return [
    {
      id: "a1b2c3d4e5f60718293a4b5c6d7e8f01",
      version: "v0.11.19",
      created_at: at(6),
      size_bytes: 54_821_376,
      has_templates: true,
      can_delete: true,
      can_restore: true,
      reason: "",
      backup_impact: { used: true, requires_reconciliation: true },
    },
    {
      id: "b2c3d4e5f60718293a4b5c6d7e8f0202",
      version: "v0.11.18",
      created_at: at(30),
      size_bytes: 49_283_072,
      has_templates: false,
      can_delete: true,
      can_restore: true,
      reason: "",
      backup_impact: { used: false, requires_reconciliation: false },
    },
    {
      id: "c3d4e5f60718293a4b5c6d7e8f030303",
      version: "v0.10.2",
      created_at: at(96),
      size_bytes: 38_797_312,
      has_templates: false,
      can_delete: true,
      can_restore: false,
      reason: "certificate_snapshot_invalid",
      backup_impact: { used: true, requires_reconciliation: false },
    },
    {
      id: "d4e5f60718293a4b5c6d7e8f04040404",
      version: "v0.9.4",
      created_at: at(168),
      size_bytes: 41_943_040,
      has_templates: true,
      can_delete: true,
      can_restore: false,
      reason: "backup_generation_unsupported",
      backup_impact: { used: true, requires_reconciliation: false },
    },
    {
      id: "e5f60718293a4b5c6d7e8f0505050505",
      version: "v0.5.9",
      created_at: at(480),
      size_bytes: 29_360_128,
      has_templates: true,
      can_delete: true,
      can_restore: false,
      reason: preV060RestoreReason,
      backup_impact: { used: false, requires_reconciliation: false },
    },
    {
      id: "f60718293a4b5c6d7e8f060606060606",
      version: "v0.11.16",
      created_at: at(240),
      size_bytes: 44_040_192,
      has_templates: true,
      can_delete: false,
      can_restore: false,
      reason: "受保护的基线快照，暂不允许回滚或删除。",
      backup_impact: { used: true, requires_reconciliation: false },
    },
  ];
}

function makeLegacyBackups(baseTime: number): LocalBackupSnapshot[] {
  const at = (hoursAgo: number) => new Date(baseTime - hoursAgo * 3_600_000).toISOString();
  return [
    {
      id: "11112222333344445555666677770001",
      version: "v0.5.7",
      created_at: at(24),
      size_bytes: 26_214_400,
      has_templates: true,
      can_delete: true,
      can_restore: true,
      reason: "",
      backup_impact: { used: false, requires_reconciliation: false },
    },
    {
      id: "11112222333344445555666677770002",
      version: "v0.5.5",
      created_at: at(120),
      size_bytes: 22_020_096,
      has_templates: false,
      can_delete: true,
      can_restore: false,
      reason: "快照缺少完整性校验记录，仅支持查看或删除。",
      backup_impact: { used: false, requires_reconciliation: false },
    },
  ];
}

function makeIncompatibleBackups(baseTime: number): LocalBackupSnapshot[] {
  const at = (hoursAgo: number) => new Date(baseTime - hoursAgo * 3_600_000).toISOString();
  return [
    {
      id: "c3d4e5f60718293a4b5c6d7e8f030303",
      version: "v0.10.2",
      created_at: at(48),
      size_bytes: 38_797_312,
      has_templates: false,
      can_delete: true,
      can_restore: false,
      reason: "certificate_snapshot_invalid",
      backup_impact: { used: true, requires_reconciliation: false },
    },
    {
      id: "d4e5f60718293a4b5c6d7e8f04040404",
      version: "v0.9.4",
      created_at: at(120),
      size_bytes: 41_943_040,
      has_templates: true,
      can_delete: true,
      can_restore: false,
      reason: "backup_generation_unsupported",
      backup_impact: { used: true, requires_reconciliation: false },
    },
    {
      id: "e5f60718293a4b5c6d7e8f0505050505",
      version: "v0.5.6",
      created_at: at(360),
      size_bytes: 27_262_976,
      has_templates: true,
      can_delete: true,
      can_restore: false,
      reason: preV060RestoreReason,
      backup_impact: { used: false, requires_reconciliation: false },
    },
  ];
}

export function createSystemUpdate(scene: string) {
  const baseTime = Date.now();
  const publishedAt = new Date(baseTime - 2 * 3_600_000).toISOString();
  let lastTimestamp = 0;
  let backupSerial = 1;
  let partialLatestFailed = false;

  const enabled = scene !== "update-unavailable";
  const selfUpdate = enabled;
  let currentVersion =
    scene === "empty" ? latestVersion :
    scene === "legacy" || scene === "update-incompatible" ? "v0.5.8" :
    "v0.11.20";
  const baseReason =
    scene === "update-unavailable" ? "本机更新服务不可用，请管理员检查服务状态或运行新版安装脚本启用。" :
    scene === "legacy" ? "当前为 v0.5.x 旧版模板目录结构，升级到 v0.6.0 及以上后不可回滚到此前版本。" :
    scene === "update-incompatible" ? "检测到跨存储版本差异且发行资产校验未通过，暂时无法自动升级。" :
    "";

  const backups: LocalBackupSnapshot[] =
    scene === "empty" ? [] :
    scene === "legacy" ? makeLegacyBackups(baseTime) :
    scene === "update-incompatible" ? makeIncompatibleBackups(baseTime) :
    makeDefaultBackups(baseTime);

  const releaseInstallable = scene !== "update-incompatible";
  let activeOp: ActiveOperation | null = null;

  function nextUpdatedAt(now = Date.now()): string {
    const next = Math.max(now, lastTimestamp + 1);
    lastTimestamp = next;
    return new Date(next).toISOString();
  }

  function resolveOutcome(): Outcome {
    if (scene === "failed") return "failed";
    if (scene === "update-rollback") return "rolled_back";
    if (scene === "update-recovery") return "recovery_required";
    return "succeeded";
  }

  function ensureSafetySnapshot(op: ActiveOperation, now: number) {
    if (op.backupCreated) return;
    op.backupCreated = true;
    const preV060Locked = isPreV060(op.previousVersion) && !isPreV060(op.version) && op.outcome === "succeeded";
    backups.unshift({
      id: op.backupId,
      version: op.previousVersion,
      created_at: new Date(now).toISOString(),
      size_bytes: op.kind === "update" ? 56_623_104 : 52_428_800,
      has_templates: op.kind === "update",
      can_delete: true,
      can_restore: !preV060Locked && !isPreV060(op.previousVersion),
      reason: preV060Locked ? preV060RestoreReason : "",
      backup_impact: { used: true, requires_reconciliation: false },
    });
  }

  function setPhase(op: ActiveOperation, status: UpdatePhase, message: string, now: number, backup = op.backup) {
    if (op.status !== status || op.message !== message || op.backup !== backup) {
      op.status = status;
      op.message = message;
      op.backup = backup;
      op.updatedAt = nextUpdatedAt(now);
    }
  }

  function finalize(op: ActiveOperation, now: number) {
    if (op.finalized) return;
    op.finalized = true;
    if (op.outcome === "succeeded") {
      const crossedToV060 = isPreV060(op.previousVersion) && !isPreV060(op.version);
      currentVersion = op.version;
      if (crossedToV060) {
        for (const item of backups) {
          if (isPreV060(item.version) && item.can_restore) {
            item.can_restore = false;
            item.reason = preV060RestoreReason;
          }
        }
      }
      ensureSafetySnapshot(op, now);
      setPhase(
        op,
        "succeeded",
        op.kind === "restore"
          ? `已成功回滚至 ${op.version} 并通过服务校验。操作前状态已保存在本机快照中。`
          : `已成功升级至 ${op.version}，程序与更新服务均通过模拟验证。请重新加载控制台。`,
        now,
        op.backupPath,
      );
      return;
    }
    if (op.outcome === "failed") {
      setPhase(
        op,
        "failed",
        op.kind === "restore"
          ? `回滚至 ${op.version} 校验失败，当前仍运行 ${op.previousVersion}，请检查快照兼容性。`
          : `升级至 ${op.version} 失败，目标验证未通过，当前仍保持 ${op.previousVersion}。`,
        now,
        op.backupPath,
      );
      return;
    }
    if (op.outcome === "rolled_back") {
      ensureSafetySnapshot(op, now);
      setPhase(
        op,
        "rolled_back",
        op.kind === "restore"
          ? `目标快照 ${op.version} 验证失败，已自动恢复到操作前版本 ${op.previousVersion}。`
          : `新版 ${op.version} 验证失败，已自动回滚至 ${op.previousVersion} 并保留操作前快照。`,
        now,
        op.backupPath,
      );
      return;
    }
    ensureSafetySnapshot(op, now);
    setPhase(
      op,
      "recovery_required",
      op.kind === "restore"
        ? `回滚至 ${op.version} 时发生异常且自动恢复未完成，请人工核查服务状态和快照 ${op.backupPath}。`
        : `升级至 ${op.version} 后服务验证失败且自动回滚中断，请人工检查服务日志与备份目录 ${op.backupPath}。`,
      now,
      op.backupPath,
    );
  }

  function advanceOperation(): { disconnected: boolean; operation: UpdateOperation | null } {
    if (!activeOp) return { disconnected: false, operation: null };
    const op = activeOp;
    const now = Date.now();
    const elapsed = Math.max(0, now - op.startedAt);

    if (op.finalized) {
      return { disconnected: false, operation: toOperation(op) };
    }

    if (op.lostReceipt && elapsed < 1200) {
      return { disconnected: true, operation: toOperation(op) };
    }

    const needsRollbackPhase = op.outcome === "rolled_back" || op.outcome === "recovery_required";

    if (op.kind === "update") {
      if (elapsed < 1200) {
        setPhase(op, "downloading", `正在校验并下载 ${op.version} 本地发行样例…`, now, "");
      } else if (elapsed < 2700) {
        setPhase(op, "backing_up", "正在备份当前程序、服务配置、平台数据与项目模板…", now, "");
      } else if (elapsed < 4200) {
        setPhase(op, "installing", "正在安装新版程序、更新服务和 systemd 配置…", now, op.backupPath);
      } else if (elapsed < 5700) {
        setPhase(op, "verifying", "管理端正在重启，等待重新连接并验证服务…", now, op.backupPath);
        return { disconnected: true, operation: toOperation(op) };
      } else if (elapsed < 7200) {
        setPhase(op, "verifying", "管理端已重新连接，正在验证新版程序与服务状态…", now, op.backupPath);
      } else if (needsRollbackPhase && elapsed < 8700) {
        setPhase(op, "rolling_back", `新版 ${op.version} 健康检查未通过，正在自动回滚到升级前版本 ${op.previousVersion}…`, now, op.backupPath);
      } else {
        finalize(op, now);
      }
    } else {
      if (elapsed < 1200) {
        setPhase(op, "backing_up", "正在备份当前状态，准备回滚…", now, "");
      } else if (elapsed < 2700) {
        setPhase(op, "installing", `正在恢复目标快照 ${op.version} 并重启服务…`, now, op.backupPath);
      } else if (elapsed < 4200) {
        setPhase(op, "verifying", "管理端正在重启，等待重新连接并验证服务…", now, op.backupPath);
        return { disconnected: true, operation: toOperation(op) };
      } else if (elapsed < 5700) {
        setPhase(op, "verifying", "管理端已重新连接，正在验证回滚后的服务状态…", now, op.backupPath);
      } else if (needsRollbackPhase && elapsed < 7200) {
        setPhase(op, "rolling_back", `目标快照 ${op.version} 验证失败，正在恢复操作前状态 ${op.previousVersion}…`, now, op.backupPath);
      } else {
        finalize(op, now);
      }
    }

    return { disconnected: false, operation: toOperation(op) };
  }

  function toOperation(op: ActiveOperation): UpdateOperation {
    return {
      kind: op.kind,
      status: op.status,
      previous_version: op.previousVersion,
      version: op.version,
      updated_at: op.updatedAt,
      message: op.message,
      backup: op.backup,
    };
  }

  function assertNotBusyOrBlocked() {
    if (!activeOp) return;
    if (!isTerminal(activeOp.status)) {
      throw new ApiError(409, "CONFLICT", "有更新或回滚操作正在执行，请等待完成。");
    }
    if (activeOp.status === "recovery_required") {
      throw new ApiError(409, "CONFLICT", "当前处于需要人工恢复状态，已阻止新的更新或备份操作。");
    }
  }

  function assertEnabled(requireSelfUpdate = false) {
    if (!enabled || (requireSelfUpdate && !selfUpdate)) {
      throw new ApiError(503, "UPDATE_UNAVAILABLE", "本机更新服务不可用，请管理员检查安装状态。");
    }
  }

  function handle(pathname: string, method: string, body: unknown, searchParams: URLSearchParams): Envelope<unknown> {
    const segments = pathname.split("/");
    // ["", "system", "update", sub?, id?, action?]
    const sub = segments[3] ?? "";
    const id = segments[4] ?? "";
    const action = segments[5] ?? "";
    const extra = segments.length > 6;
    const unsupported = new ApiError(501, "NOT_SIMULATED", "原型未模拟此操作，未连接真实服务。");

    if (extra) throw unsupported;

    // GET /system/update
    if (!sub && method === "GET") {
      const { disconnected, operation } = advanceOperation();
      if (disconnected) {
        throw new Error("管理端正在重启，连接暂时断开。");
      }
      const status: LocalUpdateStatus = {
        current_version: currentVersion,
        enabled,
        self_update: selfUpdate,
        reason: baseReason,
        operation,
      };
      return { data: status };
    }

    // GET /system/update/latest
    if (sub === "latest" && !id && method === "GET") {
      if (scene === "partial" && !partialLatestFailed) {
        partialLatestFailed = true;
        throw new ApiError(502, "UPDATE_CHECK_FAILED", "无法从发行源读取最新正式版，请点击「检查更新」重试。");
      }
      const release: ReleaseInfo = {
        version: latestVersion,
        published_at: publishedAt,
        notes: localReleaseNotes,
        url: releaseBaseUrl + latestVersion,
        newer: isNewer(currentVersion, latestVersion),
        installable: releaseInstallable,
      };
      return { data: release };
    }

    // POST /system/update
    if (!sub && method === "POST") {
      if (searchParams.size > 0) {
        throw new ApiError(400, "VALIDATION_ERROR", "升级请求不接受查询参数。");
      }
      const version = assertOnlyVersionField(body);
      if (!versionPattern.test(version) || version.endsWith("-pre")) {
        throw new ApiError(400, "VALIDATION_ERROR", "目标版本号格式无效，仅接受正式版 vX.Y.Z。");
      }
      assertEnabled(true);
      advanceOperation();
      assertNotBusyOrBlocked();
      if (!isNewer(currentVersion, version)) {
        throw new ApiError(409, "CONFLICT", "只能升级到更高的正式版。");
      }
      if (version !== latestVersion || !releaseInstallable) {
        throw new ApiError(409, "CONFLICT", "发行版本或安装包不兼容或已变化，请重新检查更新。");
      }
      const now = Date.now();
      const backupId = toSnapshotId(++backupSerial);
      activeOp = {
        kind: "update",
        version,
        previousVersion: currentVersion,
        startedAt: now,
        backupId,
        backupPath: backupDirPrefix + backupId,
        outcome: resolveOutcome(),
        status: "downloading",
        updatedAt: nextUpdatedAt(now),
        message: `正在校验并下载 ${version} 本地发行样例…`,
        backup: "",
        finalized: false,
        backupCreated: false,
        lostReceipt: scene === "review",
      };
      if (scene === "review") {
        throw new Error("提交回执丢失，连接已在服务重启前断开。");
      }
      return { data: toOperation(activeOp) };
    }

    // /system/update/backups
    if (sub === "backups") {
      if (searchParams.size > 0) {
        throw new ApiError(400, "VALIDATION_ERROR", "本机备份接口不接受查询参数。");
      }

      // GET /system/update/backups
      if (!id && method === "GET") {
        assertEnabled(false);
        return { data: backups };
      }

      // DELETE /system/update/backups/{id}
      if (id && !action && method === "DELETE") {
        if (!backupIdPattern.test(id)) {
          throw new ApiError(400, "VALIDATION_ERROR", "本机备份 ID 格式无效。");
        }
        assertEnabled(false);
        advanceOperation();
        assertNotBusyOrBlocked();
        const index = backups.findIndex((item) => item.id === id);
        if (index < 0) {
          throw new ApiError(404, "NOT_FOUND", "备份不存在或已变化，请刷新列表。");
        }
        if (!backups[index].can_delete) {
          throw new ApiError(409, "CONFLICT", backups[index].reason || "该备份受保护，无法删除。");
        }
        backups.splice(index, 1);
        return { data: { id } };
      }

      // POST /system/update/backups/{id}/restore
      if (id && action === "restore" && method === "POST") {
        if (!backupIdPattern.test(id)) {
          throw new ApiError(400, "VALIDATION_ERROR", "本机备份 ID 格式无效。");
        }
        const version = assertOnlyVersionField(body);
        if (!versionPattern.test(version)) {
          throw new ApiError(400, "VALIDATION_ERROR", "目标快照版本号格式无效。");
        }
        assertEnabled(false);
        advanceOperation();
        assertNotBusyOrBlocked();
        const snapshot = backups.find((item) => item.id === id);
        if (!snapshot) {
          throw new ApiError(404, "NOT_FOUND", "备份不存在或已变化，请刷新列表。");
        }
        if (snapshot.version !== version) {
          throw new ApiError(409, "CONFLICT", "目标快照版本与请求不一致，请刷新列表后重试。");
        }
        if (!snapshot.can_restore) {
          if (snapshot.reason === "backup_generation_unsupported") {
            throw new ApiError(409, "CONFLICT", "已使用业务备份，不能手动回滚到不支持业务备份的版本。", { reason: snapshot.reason });
          }
          if (snapshot.reason === "certificate_snapshot_invalid") {
            throw new ApiError(409, "CONFLICT", "证书快照与当前实例不兼容，或无法核实密钥和文件，已阻止恢复。", { reason: snapshot.reason });
          }
          throw new ApiError(409, "CONFLICT", snapshot.reason || "该备份不满足回滚条件。");
        }
        const now = Date.now();
        const backupId = toSnapshotId(++backupSerial);
        activeOp = {
          kind: "restore",
          version: snapshot.version,
          previousVersion: currentVersion,
          startedAt: now,
          backupId,
          backupPath: backupDirPrefix + backupId,
          outcome: resolveOutcome(),
          status: "backing_up",
          updatedAt: nextUpdatedAt(now),
          message: "正在备份当前状态，准备回滚…",
          backup: "",
          finalized: false,
          backupCreated: false,
          lostReceipt: scene === "review",
        };
        if (scene === "review") {
          throw new Error("提交回执丢失，连接已在服务重启前断开。");
        }
        return { data: toOperation(activeOp) };
      }
    }

    throw unsupported;
  }

  return { handle };
}
