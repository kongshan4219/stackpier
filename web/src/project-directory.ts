// A flat FileList cannot represent empty directories. Traverse actual directory
// entries from the browser picker or a single dropped folder.
export type Directory = {
  name: string;
  kind: "directory";
  values(): AsyncIterable<Directory | { kind: "file"; name: string; getFile(): Promise<File> }>;
};

export function droppedFolder(entry: FileSystemDirectoryEntry): Directory {
  return {
    name: entry.name, kind: "directory",
    async *values() {
      const reader = entry.createReader();
      for (;;) {
        const batch = await new Promise<FileSystemEntry[]>((resolve, reject) => reader.readEntries(resolve, reject));
        if (!batch.length) break;
        for (const child of batch) {
          if (child.isDirectory) yield droppedFolder(child as FileSystemDirectoryEntry);
          else if (child.isFile) yield {
            kind: "file" as const, name: child.name,
            getFile: () => new Promise<File>((resolve, reject) => (child as FileSystemFileEntry).file(resolve, reject)),
          };
          else throw new Error("无法读取目录条目");
        }
      }
    },
  };
}

const reserved = new Set([".history", ".stackpier-scan", ".stackpier-lock", "version.json", ".pruned"]);
type Entry = { path: string; type: "directory" | "file"; file_index?: number };

export async function collectDirectory(folder: Directory, limit: number, purpose: "project" | "backup" | "entry" = "project") {
  if (purpose !== "backup" && reserved.has(folder.name)) throw new Error("目录包含平台保留内容，已取消整次上传 · " + folder.name);
  const entries: Entry[] = [];
  const files: File[] = [];
  let size = 0;
  async function visit(dir: Directory, prefix: string) {
    for await (const item of dir.values()) {
      const path = prefix + item.name;
      if (purpose !== "backup" && reserved.has(item.name)) throw new Error("目录包含平台保留内容，已取消整次上传 · " + path);
      if (!item.name || item.name === "." || item.name === ".." || /[\\/:]/.test(item.name)) {
        throw new Error("无效的目录条目 · " + path);
      }
      if (item.kind === "directory") {
        entries.push({ path, type: "directory" });
        await visit(item, path + "/");
      } else if (item.kind === "file") {
        const file = await item.getFile();
        size += file.size;
        if (size > limit) throw new Error("目录内容超过服务器允许的上传大小。");
        entries.push({ path, type: "file", file_index: files.length });
        files.push(file);
      } else throw new Error("无法确认文件类型 · " + path);
    }
  }
  await visit(folder, "");
  if (!files.length && purpose !== "entry") throw new Error("目录中至少需要一个普通文件。");
  return { entries, files, size };
}

// HTTP origins without showDirectoryPicker expose only the paths of files.
// Reconstruct parents, including the selected directory itself.
export function selectedUpload(files: File[], directory: boolean, limit: number) {
  const entries: Entry[] = [];
  const parents = new Set<string>();
  let size = 0;
  for (const [index, file] of files.entries()) {
    const path = directory ? file.webkitRelativePath : file.name;
    const parts = path.split("/");
    if (directory && parts.length < 2 || parts.some(p => !p || p === "." || p === ".." || reserved.has(p))) {
      throw new Error("无效路径或平台保留内容 · " + path);
    }
    size += file.size;
    if (size > limit) throw new Error("内容超过服务器允许的上传大小。");
    for (let i = 1; i < parts.length; i++) {
      const parent = parts.slice(0, i).join("/");
      if (!parents.has(parent)) entries.push({ path: parent, type: "directory" });
      parents.add(parent);
    }
    entries.push({ path, type: "file", file_index: index });
  }
  return { entries, files, size };
}
