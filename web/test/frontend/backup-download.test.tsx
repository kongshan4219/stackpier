import { fireEvent, render, screen, waitFor } from "@testing-library/react";
import { afterEach, expect, it, vi } from "vitest";
import { makeApi, type Api } from "../../src/api";
import { BackupsPage } from "../../src/backups";
import { parseContentDispositionFilename } from "../../src/backup-records";

const v2Active = { mode: "v2_active", schema_generation: 9 };

function makeStream(chunks: Uint8Array[], failAfter?: Error): ReadableStream<Uint8Array> {
  let index = 0;
  return new ReadableStream<Uint8Array>({
    pull(controller) {
      if (index < chunks.length) {
        controller.enqueue(chunks[index++]);
        return;
      }
      if (failAfter) {
        controller.error(failAfter);
        return;
      }
      controller.close();
    },
  });
}

function makeRecord(sizeBytes: number) {
  return {
    id: "bk-100",
    source_kind: "workload",
    workload_name: "生产库",
    template_id: "tpl-1",
    version: 1,
    revision: 1,
    manifest_digest: "abc",
    status: "available",
    size_bytes: sizeBytes,
    entry_count: 3,
    protected: false,
    source_verified: true,
    saved_at: "2026-12-24T00:00:00Z",
    objects: [{
      id: "obj-1",
      kind: "original",
      store_id: "store-1",
      status: "available",
      size_bytes: sizeBytes,
      digest: "digest-1",
      backup_ids: ["bk-100"],
    }],
  };
}

function makeDownloadApi(
  previewScope: Record<string, unknown>,
  downloadResponse: () => Response | Promise<Response>,
  recordSize = 1024,
): Api {
  return (async (path: string, options?: RequestInit) => {
    if (path === "/backup-system/status") return { data: v2Active };
    if (path === "/workload-backups/bk-100") return { data: makeRecord(recordSize) };
    if (path.startsWith("/workload-backups/bk-100/events")) return { data: [], meta: { total: 0 } };
    if (path === "/workload-backups/bk-100/download-preview") {
      return {
        data: {
          confirm_token: "tok-dl",
          expires_at: "2026-12-24T01:00:00Z",
          blockers: [],
          warnings: [],
          scope: previewScope,
        },
      };
    }
    if (path === "/workload-backups/bk-100/download") {
      const headers = new Headers(options?.headers);
      expect(headers.get("Accept")).toContain("application/gzip");
      expect(headers.get("Idempotency-Key")).toBeTruthy();
      return { data: await downloadResponse() };
    }
    throw new Error("unexpected api path: " + path);
  }) as Api;
}

afterEach(() => {
  delete (window as Window & { showSaveFilePicker?: unknown }).showSaveFilePicker;
  vi.restoreAllMocks();
});

it("解析 Content-Disposition 支持 filename* 中文/空格与普通 filename 并拦截路径注入", () => {
  expect(parseContentDispositionFilename(`attachment; filename*=utf-8''%E7%94%9F%E4%BA%A7%20%E5%A4%87%E4%BB%BD.sql`)).toBe("生产 备份.sql");
  expect(parseContentDispositionFilename(`attachment; filename="fallback.sql"; filename*=UTF-8''%E4%B8%AD%E6%96%87.sql`)).toBe("中文.sql");
  expect(parseContentDispositionFilename(`attachment; filename="bk-100.tar.gz"`)).toBe("bk-100.tar.gz");
  expect(parseContentDispositionFilename(`attachment; filename="../escape.sql"`)).toBeNull();
  expect(parseContentDispositionFilename(`inline; filename="bk-100.tar.gz"`)).toBeNull();
});

it("makeApi 接受 application/gzip 附件响应流", async () => {
  const payload = new Uint8Array([0x1f, 0x8b, 0x08, 0x00]);
  vi.spyOn(globalThis, "fetch").mockResolvedValueOnce(new Response(makeStream([payload]), {
    status: 200,
    headers: {
      "Content-Type": "application/gzip",
      "Content-Disposition": `attachment; filename="bk-100.tar.gz"`,
    },
  }));
  const api = makeApi("secret");
  const { data } = await api<Response>("/workload-backups/bk-100/download", {
    method: "POST",
    headers: { Accept: "application/gzip, application/octet-stream" },
  });
  expect(data).toBeInstanceOf(Response);
  expect(data.headers.get("Content-Type")).toBe("application/gzip");
});

it("流式保存使用预览文件名（不再使用 .backup）并在写入完成后关闭句柄", async () => {
  const written: Uint8Array[] = [];
  const close = vi.fn().mockResolvedValue(undefined);
  const abort = vi.fn().mockResolvedValue(undefined);
  const write = vi.fn().mockImplementation(async (chunk: Uint8Array) => { written.push(chunk); });
  const picker = vi.fn().mockResolvedValue({
    createWritable: vi.fn().mockResolvedValue({ write, close, abort }),
  });
  (window as Window & { showSaveFilePicker?: unknown }).showSaveFilePicker = picker;

  const chunk = new Uint8Array([0x1f, 0x8b, 0x08, 0x00, 0xaa, 0xbb]);
  const api = makeDownloadApi(
    { download_filename: "bk-100.tar.gz", download_format: "tar_gz", size_bytes: 1024 },
    () => new Response(makeStream([chunk]), {
      status: 200,
      headers: {
        "Content-Type": "application/gzip",
        "Content-Disposition": `attachment; filename="bk-100.tar.gz"`,
      },
    }),
  );

  render(<BackupsPage api={api} refresh={0} selectedId="records:bk-100" />);
  fireEvent.click(await screen.findByRole("button", { name: "下载归档" }));
  await screen.findByText("bk-100.tar.gz");
  await screen.findByText("tar.gz 压缩归档");
  fireEvent.click(await screen.findByRole("button", { name: "确认下载" }));

  await waitFor(() => expect(close).toHaveBeenCalledTimes(1));
  expect(abort).not.toHaveBeenCalled();
  expect(picker).toHaveBeenCalledWith({
    suggestedName: "bk-100.tar.gz",
    types: [{ description: "Gzip TAR 归档", accept: { "application/gzip": [".gz"] } }],
  });
  expect(written).toHaveLength(1);
  expect(Array.from(written[0])).toEqual(Array.from(chunk));
});

it("保存选择器取消（AbortError）时不报错且退出加载状态", async () => {
  const picker = vi.fn().mockRejectedValue(new DOMException("cancelled", "AbortError"));
  (window as Window & { showSaveFilePicker?: unknown }).showSaveFilePicker = picker;

  const api = makeDownloadApi(
    { download_filename: "bk-100.tar.gz", download_format: "tar_gz", size_bytes: 1024 },
    () => { throw new Error("should not fetch after picker cancel"); },
  );

  render(<BackupsPage api={api} refresh={0} selectedId="records:bk-100" />);
  fireEvent.click(await screen.findByRole("button", { name: "下载归档" }));
  fireEvent.click(await screen.findByRole("button", { name: "确认下载" }));

  await waitFor(() => expect(picker).toHaveBeenCalledTimes(1));
  await waitFor(() => expect(screen.getByRole("button", { name: "确认下载" }).hasAttribute("disabled")).toBe(false));
  expect(screen.queryByRole("alert")).toBeNull();
});

it("断流或写入失败时中止保存句柄、不提交半成品并给出重试入口", async () => {
  const close = vi.fn().mockResolvedValue(undefined);
  const abort = vi.fn().mockResolvedValue(undefined);
  const write = vi.fn().mockResolvedValue(undefined);
  const picker = vi.fn().mockResolvedValue({
    createWritable: vi.fn().mockResolvedValue({ write, close, abort }),
  });
  (window as Window & { showSaveFilePicker?: unknown }).showSaveFilePicker = picker;

  const api = makeDownloadApi(
    { download_filename: "bk-100.tar.gz", download_format: "tar_gz", size_bytes: 1024 },
    () => new Response(makeStream([new Uint8Array([0x1f, 0x8b])], new Error("stream reset")), {
      status: 200,
      headers: {
        "Content-Type": "application/gzip",
        "Content-Disposition": `attachment; filename="bk-100.tar.gz"`,
      },
    }),
  );

  render(<BackupsPage api={api} refresh={0} selectedId="records:bk-100" />);
  fireEvent.click(await screen.findByRole("button", { name: "下载归档" }));
  fireEvent.click(await screen.findByRole("button", { name: "确认下载" }));

  await screen.findByText(/未写入完整文件/);
  expect(abort).toHaveBeenCalledTimes(1);
  expect(close).not.toHaveBeenCalled();
  expect(screen.getByRole("button", { name: "重新预览" })).toBeTruthy();
});

it("响应头与预览不一致时中止保存且不写入文件", async () => {
  const createWritable = vi.fn();
  const picker = vi.fn().mockResolvedValue({ createWritable });
  (window as Window & { showSaveFilePicker?: unknown }).showSaveFilePicker = picker;

  const api = makeDownloadApi(
    { download_filename: "bk-100.tar.gz", download_format: "tar_gz", size_bytes: 1024 },
    () => new Response(makeStream([new Uint8Array([1, 2, 3])]), {
      status: 200,
      headers: {
        "Content-Type": "application/octet-stream",
        "Content-Disposition": `attachment; filename="wrong.tar.gz"`,
      },
    }),
  );

  render(<BackupsPage api={api} refresh={0} selectedId="records:bk-100" />);
  fireEvent.click(await screen.findByRole("button", { name: "下载归档" }));
  fireEvent.click(await screen.findByRole("button", { name: "确认下载" }));

  await screen.findByText(/文件名与预览不一致/);
  expect(createWritable).not.toHaveBeenCalled();
});

it("小文件 Blob fallback 保留中文文件名，且超过 32 MiB 时拒绝下载", async () => {
  // 1. Small Chinese single-file fallback.
  const createObjectURL = vi.fn().mockReturnValue("blob:test-url");
  const revokeObjectURL = vi.fn();
  vi.stubGlobal("URL", Object.assign(URL, { createObjectURL, revokeObjectURL }));
  const clicked: string[] = [];
  const origClick = HTMLAnchorElement.prototype.click;
  HTMLAnchorElement.prototype.click = function () { clicked.push(this.download); };

  try {
    const payload = new TextEncoder().encode("SELECT 1;");
    const api = makeDownloadApi(
      { download_filename: "生产 备份.sql", download_format: "raw", download_size_bytes: payload.byteLength, size_bytes: payload.byteLength },
      () => new Response(makeStream([payload]), {
        status: 200,
        headers: {
          "Content-Type": "application/octet-stream",
          "Content-Disposition": `attachment; filename*=utf-8''%E7%94%9F%E4%BA%A7%20%E5%A4%87%E4%BB%BD.sql`,
          "Content-Length": String(payload.byteLength),
        },
      }),
      payload.byteLength,
    );

    const { unmount } = render(<BackupsPage api={api} refresh={0} selectedId="records:bk-100" />);
    fireEvent.click(await screen.findByRole("button", { name: "下载归档" }));
    fireEvent.click(await screen.findByRole("button", { name: "确认下载" }));
    await waitFor(() => expect(clicked).toEqual(["生产 备份.sql"]));
    unmount();

    // 2. Fallback rejects > 32 MiB conservatively even for tar_gz.
    const bigSize = 33 * 1024 * 1024;
    const bigApi = makeDownloadApi(
      { download_filename: "bk-100.tar.gz", download_format: "tar_gz", size_bytes: bigSize },
      () => { throw new Error("should not fetch >32 MiB in fallback"); },
      bigSize,
    );
    render(<BackupsPage api={bigApi} refresh={0} selectedId="records:bk-100" />);
    fireEvent.click(await screen.findByRole("button", { name: "下载归档" }));
    fireEvent.click(await screen.findByRole("button", { name: "确认下载" }));
    await screen.findByText(/此浏览器无法流式保存大文件/);
  } finally {
    HTMLAnchorElement.prototype.click = origClick;
  }
});
