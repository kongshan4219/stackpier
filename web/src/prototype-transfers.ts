import type { ImportBody, Session } from "./backup-import";
import type { BackupRecord } from "./backup-records";
import { conflict, type Operations } from "./prototype-operations";

export function createTransfers(records: BackupRecord[], ops: Operations) {
  const sessions = new Map<string, Session>();
  async function imports(id: string, action: string, index: string, method: string, body: ImportBody, options: RequestInit) {
    if (method === "POST" && id === "preview") {
      return ops.preview("import", body, { template_id: body.template_id, version: body.version,
        entry_count: body.entries.length, size_bytes: body.entries.reduce((n, e) => n + e.size, 0) });
    }
    if (method === "POST" && !id) {
      ops.confirm("import", body);
      const import_id = "import-" + (sessions.size + 1);
      const session: Session = { import_id, status: "uploading", expires_at: new Date(Date.now() + 86400000).toISOString(),
        template_id: body.template_id, version: body.version, source: body.source, data_at: body.data_at,
        entries: body.entries.map((entry, index) => ({ ...entry, index, received: entry.type === "directory", declared_sha256: entry.sha256 })) };
      sessions.set(import_id, session);
      return session;
    }
    const session = sessions.get(id);
    if (!session) conflict("当前原型没有此导入会话。");
    if (method === "GET") return session;
    if (session.status !== "uploading" || Date.parse(session.expires_at) <= Date.now()) conflict("此会话已关闭。");
    if (method === "DELETE") { session.status = "cancelled"; return {}; }
    if (method === "PUT" && action === "files") {
      const entry = session.entries[Number(index)];
      if (!entry || entry.type !== "file" || !(options.body instanceof Blob) || entry.size !== options.body.size)
        conflict("文件与导入清单不匹配。");
      // The shared import dialog hashes the selection. Never retain the file or its contents.
      await new Promise(resolve => setTimeout(resolve, 800));
      options.signal?.throwIfAborted();
      entry.received = true;
      return entry;
    }
    if (method !== "POST" || action !== "commit" || session.entries.some(e => !e.received)) conflict("请先传完全部文件。");
    session.status = "verifying";
    const recordId = "record-" + id;
    const size = session.entries.reduce((n, entry) => n + entry.size, 0);
    return ops.start("import", 2000, { id, result: recordId, size, finish() {
      session.status = "succeeded";
      records.unshift({ id: recordId, source_kind: "import", template_id: session.template_id!, template_name: session.template_id,
        version: session.version!, status: "available", saved_at: new Date().toISOString(), data_at: session.data_at,
        size_bytes: size, revision: 1, protected: false, source_verified: false, entry_count: session.entries.length,
        manifest_digest: "sample-" + id, objects: [{ id: "object-" + id, kind: "original", storage_tier: "primary",
          store_id: "primary", status: "available", size_bytes: size, digest: "sample-" + id, backup_ids: [recordId] }] });
    } });
  }

  function archive(id: string) {
    const members = records.filter(r => r.objects?.some(o => o.id === id));
    const object = members[0]?.objects?.find(o => o.id === id);
    if (!object) conflict("归档已不可用。");
    return { ...object, members: members.map(r => ({ ...r, backup_id: r.id, archive_size: object.size_bytes })) };
  }

  function download(group: string, id: string, action: string, body: { object_id?: string; mode?: string; confirm_token?: string }) {
    const bundle = group === "backup-objects";
    const record = records.find(r => r.id === id);
    if (bundle) archive(id);
    else if (!record || record.status !== "available" || !record.objects?.some(o => o.id === body.object_id))
      conflict("此备份没有可下载的文件。");
    const type = bundle ? "整组归档" : body.mode === "archive_member" ? "归档成员" : "业务文件";
    const sample = "StackPier 原型样例 · " + type + "\n仅用于演示下载，不包含实际备份数据，不能用于恢复。\n";
    const key = group + "/" + id;
    if (action === "download-preview") return ops.preview(key, body, { download_filename: "StackPier-原型-" + type + ".txt",
      download_format: "raw", download_size_bytes: new TextEncoder().encode(sample).length, object_id: body.object_id ?? id });
    ops.confirm(key, body);
    return { sample };
  }
  return { imports, archive, download };
}
