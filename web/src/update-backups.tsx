import { useCallback, useState } from "react";
import { type Api } from "./api";
import { Dialog } from "./projects";
import { useQuery } from "./query";
import { ErrorNotice, formatSize, Icon } from "./ui";

const path = "/system/update/backups";
type Backup = {
  id: string; version: string; created_at: string; size_bytes: number; has_templates: boolean;
  can_delete: boolean; can_restore: boolean; reason: string;
  backup_impact?: { used: boolean; requires_reconciliation: boolean };
};

type Props = {
  api: Api; refresh: string; version: string; disabled: boolean; readOnly?: boolean;
  restore: (endpoint: string, version: string) => Promise<void>;
  onDelete: () => void;
};

function timestamp(backup: Backup) {
  return new Date(backup.created_at).toLocaleString("zh-CN", { hour12: false });
}

export function BackupPanel(props: Props) {
  const [open, setOpen] = useState(false);
  if (open) return <BackupList {...props} />;
  return <section className="panel">
    <div className="panel-header backup-header">
      <div><h2>本机备份</h2><p className="muted">v0.6.0 起采用 UUID 目录，不能回滚到此前版本。旧备份可查看或删除。</p></div>
      <button className="button" disabled={props.disabled} onClick={() => setOpen(true)}>
        <Icon name="file-archive" size={15} />查看备份
      </button>
    </div>
  </section>;
}

function BackupList({ api, refresh, version, disabled, readOnly, restore, onDelete }: Props) {
  const query = useQuery(useCallback(async (signal: AbortSignal) =>
    (await api<Backup[]>(path, { signal })).data, [api]), refresh);
  const [choice, setChoice] = useState<{ backup: Backup; action: "restore" | "delete" }>();
  const [pending, setPending] = useState(false);
  const [error, setError] = useState<unknown>();
  const [notice, setNotice] = useState("");
  const items = query.data;
  const blocked = disabled || pending || query.loading;
  const locked = blocked || readOnly || !!query.error;
  const restoring = choice?.action === "restore";

  async function submit() {
    if (!choice || locked || !items?.includes(choice.backup)) return;
    const target = path + "/" + encodeURIComponent(choice.backup.id);
    setPending(true);
    setError(undefined);
    setNotice("");
    try {
      if (restoring) {
        await restore(target + "/restore", choice.backup.version);
      } else {
        await api(target, { method: "DELETE" });
        setNotice("已删除 " + timestamp(choice.backup) + " 的备份。");
        onDelete();
        query.reload();
      }
    } catch (e) {
      setError(e);
      query.reload();
    } finally {
      setPending(false);
      setChoice(undefined);
    }
  }

  return <section className="panel">
    <div className="panel-header backup-header">
      <div><h2>本机备份</h2>
        <p className="muted">{items && items.length > 0 && !query.error &&
          items.length + " 份 · " + formatSize(items.reduce((sum, item) => sum + item.size_bytes, 0)) + " · "}需手动清理</p>
      </div>
      <button className="button" disabled={blocked} onClick={() => {
        setNotice(""); setError(undefined); query.reload();
      }}><Icon name="refresh" size={15} />刷新备份</button>
    </div>
    {!!(error || query.error || notice || !items?.length) && <div className="panel-body">
      <ErrorNotice error={error ?? query.error} />
      {notice && <p role="status">{notice}</p>}
      {!query.error && !items?.length && <p className="muted" role="status">
        {query.loading ? "正在读取备份…" : "暂无本机备份。"}
      </p>}
    </div>}
    {!query.error && items?.map(backup => <div className="backup-row" key={backup.id}>
      <div>
        <div className="update-version"><strong>{backup.version}</strong>
          <time dateTime={backup.created_at}>{timestamp(backup)}</time></div>
        <div className="muted">{formatSize(backup.size_bytes)} · {backup.has_templates ? "含模板副本" : "仅平台快照"}</div>
        {backup.reason && <div className="backup-reason">{backup.reason === "backup_generation_unsupported"
          ? "已使用业务备份，不能手动回滚到不支持业务备份的版本。" : backup.reason === "certificate_snapshot_invalid"
            ? "证书快照与当前实例不兼容，或无法核实密钥和文件，已阻止恢复。" : backup.reason}</div>}
      </div>
      <div className="backup-actions">
        <button className="button" disabled={locked || !backup.can_restore}
          onClick={() => setChoice({ backup, action: "restore" })}>回滚</button>
        <button className="button danger" disabled={locked || !backup.can_delete}
          onClick={() => setChoice({ backup, action: "delete" })}>删除</button>
      </div>
    </div>)}
    {choice && <Dialog title={restoring ? "回滚管理端" : "删除备份"} close={() => setChoice(undefined)} busy={pending}>
      <div className="dialog-body">
        <strong className="update-version">
          {restoring && <>{version}<Icon name="arrow-right" size={15} /></>}
          {choice.backup.version} · {timestamp(choice.backup)}
        </strong>
        {restoring ? <>
          <p>将覆盖备份时间之后的平台数据。管理端会先备份当前状态，再短暂重启。验证失败时自动恢复。</p>
          <p className="muted">保留当前配置、主密钥和项目模板，远端工作负载继续运行。</p>
          {choice.backup.backup_impact?.requires_reconciliation && <p className="project-warning">业务备份库会保留。回滚后请先核对索引和待处理的远端操作，再恢复计划。</p>}
        </> : <p>将永久删除这份备份{choice.backup.has_templates && "及其中的模板副本"}（{formatSize(choice.backup.size_bytes)}）。此操作无法撤销，不影响当前程序、模板和其他备份。</p>}
      </div>
      <footer className="dialog-actions">
        <button className="button" disabled={pending} onClick={() => setChoice(undefined)}>取消</button>
        <button className="button danger" disabled={locked || !items?.includes(choice.backup)} onClick={submit}>
          {pending ? "正在提交…" : restoring ? "确认回滚" : "确认删除"}
        </button>
      </footer>
    </Dialog>}
  </section>;
}
