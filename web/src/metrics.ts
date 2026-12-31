import { useCallback } from "react";
import type { Api } from "./api";
import { useQuery } from "./query";
import type { Metric } from "./types";

const hour = 3_600_000;
export const ranges = [
  { label: "最近 1 小时", duration: hour, step: 60 },
  { label: "最近 24 小时", duration: 24 * hour, step: 600 },
  { label: "最近 7 天", duration: 7 * 24 * hour, step: 3_600 },
];

export type HistoryRange = typeof ranges[number];

function percentage(value: number) {
  return Number.isFinite(value) ? Math.min(Math.max(0, value), 100) : null;
}

function ratio(used: number, total: number) {
  return total > 0 ? percentage((used / total) * 100) : null;
}

export type MetricResource = {
  key: string;
  label: string;
  icon: string;
  read: (sample: Metric) => number | null;
  unit?: "load";
};

export const resources: MetricResource[] = [
  { key: "cpu", label: "CPU", icon: "cpu", read: (sample: Metric) => percentage(sample.cpu_percent) },
  { key: "memory", label: "内存", icon: "memory", read: (sample: Metric) => ratio(sample.mem_used_bytes, sample.mem_total_bytes) },
  { key: "disk", label: "根分区磁盘", icon: "hard-drive", read: (sample: Metric) => ratio(sample.disk_used_bytes, sample.disk_total_bytes) },
];

export function loadLabel(value: number | null) {
  return value === null || !Number.isFinite(value) || value < 0 ? "—" : Number(value.toFixed(2)).toString();
}

export const loadResource: MetricResource = {
  key: "load", icon: "activity", label: "平均负载（1 分钟）", unit: "load",
  read: sample => Number.isFinite(sample.load_1) && sample.load_1 >= 0 ? sample.load_1 : null,
};

export type DiskMount = NonNullable<Metric["disks"]>[number];

// Firmware variables are not storage volumes; keep real mounted partitions.
export function diskMounts(sample: Metric): DiskMount[] {
  const unique = new Map<string, DiskMount>();
  for (const disk of sample.disks ?? []) {
    if (disk.fs_type === "efivarfs") continue;
    unique.set(diskMountKey(disk), disk);
  }
  return [...unique.values()].sort((a, b) =>
    Number(b.mount_point === "/") - Number(a.mount_point === "/") ||
    a.mount_point.localeCompare(b.mount_point) || a.device.localeCompare(b.device));
}

export function diskMountKey(disk: DiskMount) {
  return JSON.stringify([disk.device, disk.mount_point, disk.fs_type]);
}

export function diskResource(disk: DiskMount): typeof resources[number] {
  const key = diskMountKey(disk);
  return {
    key: "disk", icon: "hard-drive", label: `${disk.mount_point} · ${disk.device}`,
    read: sample => {
      const match = sample.disks?.find(item => diskMountKey(item) === key);
      return match ? ratio(match.used_bytes, match.total_bytes) : null;
    },
  };
}

export function percentLabel(value: number | null) {
  return value === null ? "—" : `${Number(value.toFixed(1))}%`;
}

export function useMetricHistory(api: Api, path: string, range: HistoryRange, refresh: number | string) {
  const read = useCallback(async (signal: AbortSignal) => {
    const to = Date.now();
    const from = to - range.duration;
    const params = new URLSearchParams({
      from: new Date(from).toISOString(),
      to: new Date(to).toISOString(),
      step: `${range.step}s`,
    });
    const { data } = await api<Metric[]>(`${path}/metrics?${params}`, { signal });
    const samples = data.map((sample) => ({ time: Date.parse(sample.collected_at), sample }))
      .filter(({ time }) => Number.isFinite(time)).sort((a, b) => a.time - b.time);
    return { from, to, samples };
  }, [api, path, range]);
  return useQuery(read, refresh);
}
