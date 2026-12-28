import { createHash } from "node:crypto";
import { expect, it, vi } from "vitest";
import { digestImportFile, IMPORT_HASH_CHUNK_BYTES } from "../../src/import-digest";

it("incremental import digest matches standard SHA-256 over multiple bounded slices", async () => {
  const bytes = new Uint8Array(IMPORT_HASH_CHUNK_BYTES * 2 + 123);
  for (let i = 0; i < bytes.length; i++) bytes[i] = i % 251;
  const source = new Blob([bytes]);
  const slice = vi.spyOn(source, "slice");
  const progress: number[] = [];
  expect(await digestImportFile(source, new AbortController().signal, n => progress.push(n)))
    .toBe(createHash("sha256").update(bytes).digest("hex"));
  expect(slice.mock.calls.map(([start, end]) => Number(end) - Number(start))).toEqual([IMPORT_HASH_CHUNK_BYTES, IMPORT_HASH_CHUNK_BYTES, 123]);
  expect(progress).toEqual([0, IMPORT_HASH_CHUNK_BYTES, IMPORT_HASH_CHUNK_BYTES * 2, bytes.length]);
});

it("zero-byte file hash and cancellation in a virtual 1 GiB source avoid whole-source reads", async () => {
  const empty = new Blob([]);
  expect(await digestImportFile(empty, new AbortController().signal, () => {})).toBe(createHash("sha256").digest("hex"));
  const block = new Blob([new Uint8Array(IMPORT_HASH_CHUNK_BYTES)]);
  const slice = vi.fn((start: number, end: number) => block.slice(0, end - start));
  const source = { size: 1024 * 1024 * 1024, slice } as unknown as Blob;
  const abort = new AbortController();
  const progress: number[] = [];
  await expect(digestImportFile(source, abort.signal, n => {
    progress.push(n);
    if (n === IMPORT_HASH_CHUNK_BYTES * 3) abort.abort();
  })).rejects.toMatchObject({ name: "AbortError" });
  expect(slice.mock.calls).toHaveLength(3);
  expect(slice.mock.calls.every(([start, end]) => end - start <= IMPORT_HASH_CHUNK_BYTES)).toBe(true);
  expect(progress.at(-1)).toBe(IMPORT_HASH_CHUNK_BYTES * 3);
});