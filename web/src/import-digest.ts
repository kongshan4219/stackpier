import { sha256 } from "@noble/hashes/sha2.js";
import { bytesToHex } from "@noble/hashes/utils.js";

// No secure-context requirement and no whole-file buffer, including on LAN HTTP.
export const IMPORT_HASH_CHUNK_BYTES = 1024 * 1024;

function readChunk(chunk: Blob, signal: AbortSignal): Promise<ArrayBuffer> {
  signal.throwIfAborted();
  return new Promise((resolve, reject) => {
    const reader = new FileReader();
    const onAbort = () => reader.abort();
    const cleanup = () => signal.removeEventListener("abort", onAbort);
    reader.onload = () => { cleanup(); resolve(reader.result as ArrayBuffer); };
    reader.onerror = () => { cleanup(); reject(reader.error ?? new Error("无法读取源文件")); };
    reader.onabort = () => { cleanup(); reject(signal.reason ?? new DOMException("Aborted", "AbortError")); };
    signal.addEventListener("abort", onAbort, { once: true });
    try { reader.readAsArrayBuffer(chunk); }
    catch (error) { cleanup(); reject(error); }
  });
}

export async function digestImportFile(file: Blob, signal: AbortSignal, progress: (bytes: number) => void) {
  const hash = sha256.create();
  try {
    signal.throwIfAborted();
    progress(0);
    for (let offset = 0; offset < file.size; offset += IMPORT_HASH_CHUNK_BYTES) {
      signal.throwIfAborted();
      const end = Math.min(file.size, offset + IMPORT_HASH_CHUNK_BYTES);
      const buffer = await readChunk(file.slice(offset, end), signal);
      signal.throwIfAborted();
      if (buffer.byteLength !== end - offset) throw new Error("源文件长度在读取期间变化，请重新选择");
      hash.update(new Uint8Array(buffer));
      progress(end);
    }
    signal.throwIfAborted();
    return bytesToHex(hash.digest());
  } finally {
    hash.destroy();
  }
}