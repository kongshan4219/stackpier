import { act, render, renderHook, screen } from "@testing-library/react";
import { expect, it, vi } from "vitest";
import { BackupPhaseProgress, type BackupObservation } from "../../src/backup-batches";

import { useResource } from "../../src/resources";
import { mockApi } from "./component-api";
const pollActive = (v: {status:string}) => v.status === "running";

const base: BackupObservation = { phase: "fetching", generation: "one", started_at: "2026-01-01T00:00:00Z", observed_at: "2026-01-01T00:00:10Z" };
it("已知总量显示阶段百分比，未知总量不虚构百分比，零总量显示真实值", () => {
 const {rerender} = render(<BackupPhaseProgress progress={{...base,bytes_done:50,bytes_total:100}} live />);
 expect(screen.getByRole("progressbar").getAttribute("value")).toBe("50");
 expect(screen.getByText("50%")).toBeTruthy();
 rerender(<BackupPhaseProgress progress={{...base,phase:"remote_script"}} live />);
 expect(screen.getByRole("progressbar").hasAttribute("value")).toBe(false);
 expect(screen.queryByText(/%/)).toBeNull();
 rerender(<BackupPhaseProgress progress={{...base,phase:"extracting",bytes_done:0,bytes_total:0}} live />);
 expect(screen.queryByRole("progressbar")).toBeNull();
 expect(screen.queryByText(/%/)).toBeNull();
});
it("陈旧观测不展示速度或预计时间", () => {
 render(<BackupPhaseProgress progress={{...base,bytes_done:50,bytes_total:100,rate_bytes_per_sec:10,eta_sec:5}} live stale />);
 expect(screen.getByText("观测可能已过期")).toBeTruthy();
 expect(screen.queryByText(/预计剩余/)).toBeNull();
});

it("活动详情一秒轮询，失败保留上次结果，退避并在终态停止", async () => {
 vi.useFakeTimers();
 const hidden = vi.spyOn(document, "hidden", "get").mockReturnValue(false);
 try {
  const read = vi.fn().mockResolvedValueOnce({status:"running"}).mockRejectedValueOnce(new Error("disconnected")).mockResolvedValue({status:"succeeded"});
  const api = mockApi(() => read());
  const {result, unmount} = renderHook(() => useResource<{status:string}>(api, "/backup-batches/id", 0, pollActive, 1000));
  await act(async()=>{await vi.advanceTimersByTimeAsync(0)});
  expect(result.current.result?.data.status).toBe("running");
  await act(async()=>{await vi.advanceTimersByTimeAsync(1000)});
  expect(result.current.result?.data.status).toBe("running");
  expect(result.current.error).toBeTruthy();
  await act(async()=>{await vi.advanceTimersByTimeAsync(1999)});
  expect(read).toHaveBeenCalledTimes(2);
  await act(async()=>{await vi.advanceTimersByTimeAsync(1)});
  expect(result.current.result?.data.status).toBe("succeeded");
  await act(async()=>{await vi.advanceTimersByTimeAsync(10000)});
  expect(read).toHaveBeenCalledTimes(3);
  unmount();
 } finally { hidden.mockRestore(); vi.useRealTimers(); }
});

it("隐藏页降频，重新可见立即读取且卸载取消",async()=>{
 vi.useFakeTimers();
 const hidden=vi.spyOn(document,"hidden","get").mockReturnValue(true);
 try{
  const read=vi.fn().mockResolvedValue({status:"running"});
  const api=mockApi(()=>read());
  const {unmount}=renderHook(()=>useResource<{status:string}>(api,"/backup-batches/id",0,pollActive,1000));
  await act(async()=>{await vi.advanceTimersByTimeAsync(0)});
  await act(async()=>{await vi.advanceTimersByTimeAsync(1000)});
  expect(read).toHaveBeenCalledTimes(1);
  hidden.mockReturnValue(false);
  await act(async()=>{document.dispatchEvent(new Event("visibilitychange"));await vi.advanceTimersByTimeAsync(0)});
  expect(read).toHaveBeenCalledTimes(2);
  unmount();
  await act(async()=>{await vi.advanceTimersByTimeAsync(10000)});
  expect(read).toHaveBeenCalledTimes(2);
 }finally{hidden.mockRestore();vi.useRealTimers()}
});
