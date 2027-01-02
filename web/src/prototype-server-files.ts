import { ApiError } from "./api";
import type { ProjectWorkload } from "./instance-editor";
import type { Server } from "./types";

type FileKind = "file" | "directory" | "link" | "special";

type FileNode = {
  name: string;
  kind: FileKind;
  mode: string;
  uid: number;
  gid: number;
  mtime: string;
  version: string;
  text?: string;
  target?: string;
  denied?: "all" | "write";
  risk?: string;
  conflictOnce?: boolean;
};

type FileEntry = {
  name: string;
  kind: FileKind;
  mode: string;
  size: number;
  uid: number;
  gid: number;
  mtime: string;
  target?: string;
  version: string;
  risk: string;
};

type FileRequest = {
  action?: string;
  workload_id?: string;
  path?: string;
  destination?: string;
  offset?: number;
  version?: string;
  size?: number;
  mode?: string;
  uid?: number;
  gid?: number;
  operation_id?: string;
};

type FileOp = {
  id: string;
  serverId: string;
  action: string;
  path: string;
  destination?: string;
  version?: string;
  mode?: string;
  uid?: number;
  gid?: number;
  overwrite: boolean;
  risk: string;
  status: "pending" | "completed";
  transferred: number;
};

const encoder = new TextEncoder();
const decoder = new TextDecoder("utf-8", { fatal: false });
const maxUploadBytes = 1024 * 1024;
const pageLimit = 50;

const now = () => new Date().toISOString();
const byteSize = (text?: string) => (text ? encoder.encode(text).byteLength : 0);

async function readBlobBytes(blob: Blob): Promise<Uint8Array> {
  if (typeof blob.arrayBuffer === "function") {
    return new Uint8Array(await blob.arrayBuffer());
  }
  return new Promise<Uint8Array>((resolve, reject) => {
    const reader = new FileReader();
    reader.onload = () => resolve(new Uint8Array(reader.result as ArrayBuffer));
    reader.onerror = () => reject(reader.error ?? new Error("无法读取上传内容。"));
    reader.readAsArrayBuffer(blob);
  });
}

function normalizePath(raw: unknown): string {
  if (typeof raw !== "string" || !raw.startsWith("/")) {
    throw new ApiError(400, "VALIDATION_ERROR", "路径必须是以 / 开头的绝对路径。");
  }
  const parts = raw.split("/");
  const out: string[] = [];
  for (const part of parts) {
    if (!part || part === ".") continue;
    if (part === "..") throw new ApiError(400, "VALIDATION_ERROR", "路径不能包含 .. 目录段。");
    out.push(part);
  }
  return "/" + out.join("/");
}

function parentPath(path: string): string {
  const index = path.lastIndexOf("/");
  return index <= 0 ? "/" : path.slice(0, index);
}

function baseName(path: string): string {
  if (path === "/") return "/";
  return path.slice(path.lastIndexOf("/") + 1);
}

function joinPath(dir: string, name: string): string {
  return (dir === "/" ? "" : dir) + "/" + name;
}

function isInside(path: string, ancestor: string): boolean {
  if (ancestor === "/") return path !== "/";
  return path.startsWith(ancestor + "/");
}

function bumpVersion(version: string): string {
  const match = /^v(\d+)$/.exec(version);
  return "v" + (match ? Number(match[1]) + 1 : 2);
}

function starterContent(w: ProjectWorkload): { name: string; text: string } {
  if (w.type === "docker_compose") {
    return {
      name: "compose.yaml",
      text: `services:\n  ${w.slug}:\n    image: nginx:1.27-alpine\n    restart: unless-stopped\n    ports:\n      - "8080:80"\n`,
    };
  }
  if (w.type === "systemd_service" || w.type === "systemd_timer") {
    return {
      name: "run.sh",
      text: `#!/bin/sh\nset -eu\necho "[prototype] starting ${w.name} (${w.slug})"\n`,
    };
  }
  return {
    name: "README.txt",
    text: `${w.name} (${w.slug})\n原型示例运行目录，不包含真实业务文件。\n`,
  };
}

export function createServerFiles({ workloads, scene }: { workloads: ProjectWorkload[]; scene: string }) {
  const trees = new Map<string, Map<string, FileNode>>();
  const ops = new Map<string, FileOp>();
  let opSeq = 0;

  function makeNode(
    name: string,
    kind: FileKind,
    overrides: Partial<FileNode> = {},
  ): FileNode {
    return {
      name,
      kind,
      mode: kind === "directory" ? "0755" : kind === "link" ? "0777" : "0644",
      uid: 0,
      gid: 0,
      mtime: now(),
      version: "v1",
      ...overrides,
    };
  }

  function ensureDir(tree: Map<string, FileNode>, path: string, overrides: Partial<FileNode> = {}) {
    const clean = normalizePath(path);
    if (clean === "/") {
      if (!tree.has("/")) tree.set("/", makeNode("/", "directory"));
      return;
    }
    const parent = parentPath(clean);
    if (parent !== "/") ensureDir(tree, parent);
    else if (!tree.has("/")) tree.set("/", makeNode("/", "directory"));
    if (!tree.has(clean)) {
      tree.set(clean, makeNode(baseName(clean), "directory", overrides));
    }
  }

  function ensureWorkloadDir(tree: Map<string, FileNode>, server: Server, w: ProjectWorkload): string {
    const dir = joinPath(joinPath(normalizePath(server.managed_root), "workloads"), w.slug);
    ensureDir(tree, dir, { risk: "模板目录" });
    const primary = starterContent(w);
    const addFile = (name: string, node: Partial<FileNode>) => {
      const full = joinPath(dir, name);
      if (!tree.has(full)) tree.set(full, makeNode(name, "file", node));
    };
    addFile(primary.name, { text: primary.text, risk: "模板文件" });
    addFile(".env", {
      mode: "0600",
      risk: "模板文件",
      text: `APP_NAME=${w.slug}\nAPP_ENV=prototype\n`,
    });
    addFile("conflict.conf", {
      mode: "0644",
      risk: "模板文件",
      text: `# 修改后首次保存将触发模拟版本冲突\nendpoint=https://${w.slug}.prototype.local\n`,
      conflictOnce: true,
    });
    addFile("immutable.conf", {
      mode: "0444",
      risk: "只读受保护",
      denied: "write",
      text: `# 此文件为只读示例，保存、删除、修改权限或属主将被拒绝\nreadonly=true\n`,
    });
    return dir;
  }

  function getTree(server: Server): Map<string, FileNode> {
    let tree = trees.get(server.id);
    if (!tree) {
      tree = new Map<string, FileNode>();
      trees.set(server.id, tree);
      ensureDir(tree, "/");
      ensureDir(tree, "/etc", { risk: "系统配置" });
      ensureDir(tree, "/var");
      ensureDir(tree, "/var/log");
      const root = normalizePath(server.managed_root);
      ensureDir(tree, root, { risk: "平台目录" });
      ensureDir(tree, joinPath(root, "workloads"), { risk: "平台目录" });
      tree.set(
        "/etc/hosts",
        makeNode("hosts", "file", {
          risk: "系统配置",
          text: `127.0.0.1 localhost\n${server.host} ${server.name}\n`,
        }),
      );
      tree.set(
        "/etc/restricted",
        makeNode("restricted", "directory", {
          mode: "0700",
          risk: "受限目录",
          denied: "all",
        }),
      );
      const hosted = workloads.filter((w) => w.server_id === server.id);
      for (const w of hosted) ensureWorkloadDir(tree, server, w);
      if (hosted.length > 0) {
        const firstDir = joinPath(joinPath(root, "workloads"), hosted[0].slug);
        tree.set(
          joinPath(root, "current-workload"),
          makeNode("current-workload", "link", { target: firstDir, risk: "平台目录" }),
        );
      }
    }
    return tree;
  }

  function toEntry(node: FileNode): FileEntry {
    return {
      name: node.name,
      kind: node.kind,
      mode: node.mode,
      size: node.kind === "file" ? byteSize(node.text) : 0,
      uid: node.uid,
      gid: node.gid,
      mtime: node.mtime,
      ...(node.target !== undefined && { target: node.target }),
      version: node.version,
      risk: node.risk ?? "",
    };
  }

  function assertReachable(server: Server) {
    if (server.status === "offline") {
      throw new ApiError(502, "SSH_CONNECT_FAILED", "服务器离线，无法访问远程文件。");
    }
    if (server.status === "unknown") {
      throw new ApiError(409, "HOST_UNPROBED", "服务器尚未完成探测，请先同步探测。");
    }
  }

  function assertNotDeniedAll(tree: Map<string, FileNode>, path: string) {
    let current = path;
    while (true) {
      const node = tree.get(current);
      if (node?.denied === "all") {
        throw new ApiError(403, "REMOTE_PERMISSION_DENIED", `权限不足，无法访问 ${path}。`);
      }
      if (current === "/") break;
      current = parentPath(current);
    }
  }

  function assertWritable(tree: Map<string, FileNode>, path: string) {
    assertNotDeniedAll(tree, path);
    const node = tree.get(path);
    if (node?.denied) {
      throw new ApiError(403, "REMOTE_PERMISSION_DENIED", `权限不足，无法修改 ${path}。`);
    }
    const parent = parentPath(path);
    const parentNode = tree.get(parent);
    if (parentNode?.denied) {
      throw new ApiError(403, "REMOTE_PERMISSION_DENIED", `权限不足，无法在 ${parent} 中写入。`);
    }
  }

  function requireNode(tree: Map<string, FileNode>, path: string): FileNode {
    const node = tree.get(path);
    if (!node) throw new ApiError(404, "NOT_FOUND", `路径不存在：${path}`);
    return node;
  }

  function requireOp(serverId: string, operationId: string | null | undefined): FileOp {
    const op = operationId ? ops.get(operationId) : undefined;
    if (!op || op.serverId !== serverId) {
      throw new ApiError(404, "NOT_FOUND", "文件操作不存在或已过期。");
    }
    return op;
  }

  function checkFailedScene(action: string) {
    if (scene === "failed") {
      throw new ApiError(500, "IO_ERROR", `模拟文件操作失败（${action}），请核对现场后再试。`);
    }
  }

  function resolveLink(tree: Map<string, FileNode>, path: string): { path: string; node: FileNode } {
    const visited = new Set<string>();
    let current = path;
    while (true) {
      if (visited.has(current)) throw new ApiError(400, "VALIDATION_ERROR", "检测到循环符号链接。");
      visited.add(current);
      assertNotDeniedAll(tree, current);
      const node = requireNode(tree, current);
      if (node.kind !== "link" || !node.target) return { path: current, node };
      const target = node.target.startsWith("/") ? node.target : joinPath(parentPath(current), node.target);
      current = normalizePath(target);
    }
  }

  function cloneSubtree(tree: Map<string, FileNode>, source: string, destination: string) {
    const stamp = now();
    const entries = [...tree.entries()].filter(([p]) => p === source || isInside(p, source));
    for (const [p, node] of entries) {
      const target = p === source ? destination : destination + p.slice(source.length);
      tree.set(target, {
        ...node,
        name: baseName(target),
        mtime: stamp,
        version: "v1",
        conflictOnce: undefined,
      });
    }
  }

  function deleteSubtree(tree: Map<string, FileNode>, target: string) {
    for (const p of [...tree.keys()]) {
      if (p === target || isInside(p, target)) tree.delete(p);
    }
  }

  function riskFor(tree: Map<string, FileNode>, path: string): string {
    const existing = tree.get(path);
    if (existing?.risk) return existing.risk;
    let current = parentPath(path);
    while (true) {
      const node = tree.get(current);
      if (node?.risk) return node.risk;
      if (current === "/") return "";
      current = parentPath(current);
    }
  }

  function prepare(server: Server, tree: Map<string, FileNode>, body: FileRequest) {
    const action = body.action ?? "";
    const supported = new Set(["create", "mkdir", "save", "upload", "move", "copy", "delete", "chmod", "chown"]);
    if (!supported.has(action)) {
      throw new ApiError(400, "VALIDATION_ERROR", `不支持的文件操作：${action}`);
    }
    const path = normalizePath(body.path);
    assertNotDeniedAll(tree, path);
    const existing = tree.get(path);
    let destination: string | undefined;
    let overwrite = false;

    if (action === "create" || action === "mkdir") {
      if (path === "/") throw new ApiError(400, "VALIDATION_ERROR", "无法在根目录创建同名项。");
      assertWritable(tree, path);
      const parent = requireNode(tree, parentPath(path));
      if (parent.kind !== "directory") throw new ApiError(400, "VALIDATION_ERROR", "父路径不是目录。");
      if (existing) throw new ApiError(409, "CONFLICT", `目标已存在：${path}`);
    } else if (action === "save") {
      assertWritable(tree, path);
      const node = requireNode(tree, path);
      if (node.kind !== "file") throw new ApiError(400, "VALIDATION_ERROR", "仅支持编辑普通文件。");
      overwrite = true;
    } else if (action === "upload") {
      assertWritable(tree, path);
      const parent = requireNode(tree, parentPath(path));
      if (parent.kind !== "directory") throw new ApiError(400, "VALIDATION_ERROR", "上传目标父路径不是目录。");
      if (existing && existing.kind !== "file") {
        throw new ApiError(409, "CONFLICT", `同名目录或特殊项已存在：${path}`);
      }
      if (typeof body.size === "number" && body.size > maxUploadBytes) {
        throw new ApiError(413, "PAYLOAD_TOO_LARGE", "原型环境单个文件上限为 1 MiB。");
      }
      overwrite = Boolean(existing);
    } else if (action === "delete") {
      if (path === "/") throw new ApiError(400, "VALIDATION_ERROR", "禁止删除根目录。");
      assertWritable(tree, path);
      requireNode(tree, path);
    } else if (action === "move" || action === "copy") {
      if (action === "move" && path === "/") throw new ApiError(400, "VALIDATION_ERROR", "禁止移动根目录。");
      const src = requireNode(tree, path);
      destination = normalizePath(body.destination);
      if (destination === path) throw new ApiError(400, "VALIDATION_ERROR", "目标路径与源路径相同。");
      if (src.kind === "directory" && isInside(destination, path)) {
        throw new ApiError(400, "VALIDATION_ERROR", "不能将目录移动或复制到自身子目录。");
      }
      if (action === "move") assertWritable(tree, path);
      assertWritable(tree, destination);
      const dstParent = requireNode(tree, parentPath(destination));
      if (dstParent.kind !== "directory") throw new ApiError(400, "VALIDATION_ERROR", "目标父路径不是目录。");
      const dstExisting = tree.get(destination);
      if (dstExisting) {
        if (src.kind === "directory" || dstExisting.kind === "directory") {
          throw new ApiError(409, "CONFLICT", `目标目录已存在：${destination}`);
        }
        overwrite = true;
      }
    } else if (action === "chmod") {
      assertWritable(tree, path);
      const node = requireNode(tree, path);
      if (node.kind === "link") throw new ApiError(400, "VALIDATION_ERROR", "不支持修改符号链接权限。");
      if (typeof body.mode !== "string" || !/^[0-7]{3,4}$/.test(body.mode)) {
        throw new ApiError(400, "VALIDATION_ERROR", "权限须为 3 到 4 位八进制数字。");
      }
    } else if (action === "chown") {
      assertWritable(tree, path);
      requireNode(tree, path);
      if (!Number.isInteger(body.uid) || (body.uid ?? -1) < 0 || !Number.isInteger(body.gid) || (body.gid ?? -1) < 0) {
        throw new ApiError(400, "VALIDATION_ERROR", "UID 和 GID 须为非负整数。");
      }
    }

    const op: FileOp = {
      id: "file-op-" + ++opSeq,
      serverId: server.id,
      action,
      path,
      destination,
      version: body.version ?? existing?.version,
      mode: body.mode,
      uid: body.uid,
      gid: body.gid,
      overwrite,
      risk: riskFor(tree, destination ?? path),
      status: "pending",
      transferred: 0,
    };
    ops.set(op.id, op);
    return {
      operation_id: op.id,
      path: op.path,
      ...(op.destination !== undefined && { destination: op.destination }),
      risk: op.risk,
      overwrite: op.overwrite,
    };
  }

  async function upload(server: Server, tree: Map<string, FileNode>, options: RequestInit) {
    const operationId = new Headers(options.headers).get("X-Operation-ID");
    const op = requireOp(server.id, operationId);
    if (op.status !== "pending" || (op.action !== "save" && op.action !== "upload")) {
      throw new ApiError(409, "CONFLICT", "当前操作不可上传内容。");
    }
    assertWritable(tree, op.path);
    const existing = tree.get(op.path);
    if (op.action === "save" && !existing) {
      throw new ApiError(404, "NOT_FOUND", `文件已不存在：${op.path}`);
    }
    if (existing?.conflictOnce && op.version === existing.version) {
      existing.text = (existing.text ?? "") + "# 远端并发更新\n";
      existing.version = bumpVersion(existing.version);
      existing.mtime = now();
      existing.conflictOnce = false;
      throw new ApiError(409, "CONFLICT", "远端文件已变化，版本冲突。请先复制草稿或点击「重新读取」。");
    }
    if (existing && op.version && existing.version !== op.version) {
      throw new ApiError(409, "CONFLICT", "远端文件已变化，版本冲突。请先复制草稿或点击「重新读取」。");
    }
    checkFailedScene(op.action);

    const blob = options.body instanceof Blob
      ? options.body
      : new Blob([typeof options.body === "string" ? options.body : ""]);
    if (blob.size > maxUploadBytes) {
      throw new ApiError(413, "PAYLOAD_TOO_LARGE", "原型环境单个文件上限为 1 MiB。");
    }
    const bytes = await readBlobBytes(blob);
    const text = decoder.decode(bytes);
    const stamp = now();
    if (existing) {
      existing.text = text;
      existing.version = bumpVersion(existing.version);
      existing.mtime = stamp;
      existing.conflictOnce = false;
    } else {
      tree.set(op.path, makeNode(baseName(op.path), "file", {
        text,
        mtime: stamp,
        risk: riskFor(tree, op.path),
      }));
    }
    op.status = "completed";
    op.transferred = bytes.byteLength;
    return { status: "completed", transferred: op.transferred };
  }

  function commit(server: Server, tree: Map<string, FileNode>, body: FileRequest) {
    const op = requireOp(server.id, body.operation_id);
    if (op.status !== "pending") throw new ApiError(409, "CONFLICT", "该操作已结束，不能重复提交。");
    checkFailedScene(op.action);
    const stamp = now();

    switch (op.action) {
      case "create": {
        assertWritable(tree, op.path);
        if (tree.has(op.path)) throw new ApiError(409, "CONFLICT", `目标已存在：${op.path}`);
        tree.set(op.path, makeNode(baseName(op.path), "file", {
          text: "",
          mtime: stamp,
          risk: riskFor(tree, op.path),
        }));
        break;
      }
      case "mkdir": {
        assertWritable(tree, op.path);
        if (tree.has(op.path)) throw new ApiError(409, "CONFLICT", `目标已存在：${op.path}`);
        tree.set(op.path, makeNode(baseName(op.path), "directory", {
          mtime: stamp,
          risk: riskFor(tree, op.path),
        }));
        break;
      }
      case "delete": {
        assertWritable(tree, op.path);
        const node = requireNode(tree, op.path);
        if (op.version && node.version !== op.version) {
          throw new ApiError(409, "CONFLICT", "远端对象已变化，请刷新后重试。");
        }
        deleteSubtree(tree, op.path);
        break;
      }
      case "copy": {
        requireNode(tree, op.path);
        const dst = op.destination!;
        assertWritable(tree, dst);
        cloneSubtree(tree, op.path, dst);
        break;
      }
      case "move": {
        assertWritable(tree, op.path);
        const node = requireNode(tree, op.path);
        if (op.version && node.version !== op.version) {
          throw new ApiError(409, "CONFLICT", "远端对象已变化，请刷新后重试。");
        }
        const dst = op.destination!;
        assertWritable(tree, dst);
        cloneSubtree(tree, op.path, dst);
        deleteSubtree(tree, op.path);
        break;
      }
      case "chmod": {
        assertWritable(tree, op.path);
        const node = requireNode(tree, op.path);
        if (op.version && node.version !== op.version) {
          throw new ApiError(409, "CONFLICT", "远端对象已变化，请刷新后重试。");
        }
        node.mode = op.mode!.padStart(4, "0");
        node.version = bumpVersion(node.version);
        node.mtime = stamp;
        break;
      }
      case "chown": {
        assertWritable(tree, op.path);
        const node = requireNode(tree, op.path);
        if (op.version && node.version !== op.version) {
          throw new ApiError(409, "CONFLICT", "远端对象已变化，请刷新后重试。");
        }
        node.uid = op.uid!;
        node.gid = op.gid!;
        node.version = bumpVersion(node.version);
        node.mtime = stamp;
        break;
      }
      default:
        throw new ApiError(400, "VALIDATION_ERROR", `不支持提交操作：${op.action}`);
    }
    op.status = "completed";
    return { status: "completed" };
  }

  async function handle(server: Server, action: string, body: FileRequest, options: RequestInit): Promise<unknown> {
    assertReachable(server);
    const tree = getTree(server);
    switch (action) {
      case "resolve": {
        const w = workloads.find((item) => item.id === body.workload_id && item.server_id === server.id);
        if (!w) throw new ApiError(404, "NOT_FOUND", "当前服务器上未找到该工作负载。");
        return { path: ensureWorkloadDir(tree, server, w) };
      }
      case "list": {
        const dir = normalizePath(body.path);
        assertNotDeniedAll(tree, dir);
        const node = requireNode(tree, dir);
        if (node.kind !== "directory") throw new ApiError(400, "VALIDATION_ERROR", `路径不是目录：${dir}`);
        const children: FileNode[] = [];
        for (const [p, child] of tree.entries()) {
          if (p !== dir && parentPath(p) === dir) children.push(child);
        }
        children.sort((a, b) => {
          const dirRank = Number(b.kind === "directory") - Number(a.kind === "directory");
          return dirRank || a.name.localeCompare(b.name);
        });
        const offset = Math.max(0, Number(body.offset ?? 0) || 0);
        return {
          path: dir,
          entries: children.slice(offset, offset + pageLimit).map(toEntry),
          total: children.length,
          cleanup_pending: [],
        };
      }
      case "read": {
        const path = normalizePath(body.path);
        assertNotDeniedAll(tree, path);
        const node = requireNode(tree, path);
        if (node.kind !== "file") throw new ApiError(400, "VALIDATION_ERROR", "仅支持读取普通文件。");
        return { text: node.text ?? "", version: node.version };
      }
      case "prepare":
        return prepare(server, tree, body);
      case "upload":
        return upload(server, tree, options);
      case "commit":
        return commit(server, tree, body);
      case "cancel": {
        if (body.operation_id) {
          const existing = ops.get(body.operation_id);
          if (existing && existing.serverId === server.id) ops.delete(body.operation_id);
        }
        return { cancelled: true };
      }
      case "result": {
        const op = requireOp(server.id, body.operation_id);
        return { operation_id: op.id, status: op.status, transferred: op.transferred };
      }
      case "follow": {
        const path = normalizePath(body.path);
        const resolved = resolveLink(tree, path);
        return { path: resolved.path, entry: toEntry(resolved.node) };
      }
      case "download": {
        const path = normalizePath(body.path);
        assertNotDeniedAll(tree, path);
        const node = requireNode(tree, path);
        if (node.kind !== "file") throw new ApiError(400, "VALIDATION_ERROR", "仅支持下载普通文件。");
        if (body.version && node.version !== body.version) {
          throw new ApiError(409, "CONFLICT", "文件版本已变化，请刷新目录后重试。");
        }
        const bytes = encoder.encode(node.text ?? "");
        return new Response(bytes, {
          status: 200,
          headers: {
            "Content-Type": "application/octet-stream",
            "Content-Length": String(bytes.byteLength),
          },
        });
      }
      default:
        throw new ApiError(501, "NOT_SIMULATED", "原型未模拟此文件操作，未连接真实服务。");
    }
  }

  function removeServer(serverId: string) {
    trees.delete(serverId);
    for (const [id, op] of ops.entries()) {
      if (op.serverId === serverId) ops.delete(id);
    }
  }

  return { handle, removeServer };
}
