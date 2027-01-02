import { act, fireEvent, render, screen, within, waitFor } from "@testing-library/react";
import { afterEach, expect, it, vi } from "vitest";
import { NotificationProvider, useNotify } from "../../src/notifications";

function Actions() {
  const notify = useNotify();
  return <main data-testid="content">
    <button onClick={() => notify({ title: "一", tone: "green" })}>一</button>
    <button onClick={() => notify({ title: "二", tone: "blue" })}>二</button>
    <button onClick={() => notify({ title: "三", tone: "red" })}>三</button>
    <button onClick={() => notify({ title: "四", tone: "green" })}>四</button>
    <button onClick={() => notify({ title: "任务成功", tone: "green", href: "#/tasks/1", onceKey: "task:1:terminal" })}>任务回执</button>
    <button onClick={() => notify({ title: "普通消息", tone: "green" })}>普通</button>
  </main>;
}
function region() { return screen.getByLabelText("操作通知"); }
function click(name: string) { fireEvent.click(screen.getByRole("button", { name })); }
afterEach(() => vi.useRealTimers());

it("uses a floating viewport outside content, queues, deduplicates active notices and only starts visible timers", () => {
  vi.useFakeTimers();
  render(<NotificationProvider><Actions /></NotificationProvider>);
  click("一"); click("一"); click("二"); click("三"); click("四");
  expect(within(region()).getAllByRole("button", { name: "关闭通知" })).toHaveLength(3);
  expect(within(region()).queryByText("四")).toBeNull();
  expect(screen.getByTestId("content").contains(region())).toBe(false);
  act(() => vi.advanceTimersByTime(4000));
  expect(within(region()).queryByText("一")).toBeNull();
  expect(within(region()).getByText("四")).toBeTruthy();
  expect(within(region()).getByRole("alert").textContent).toContain("三");
  act(() => vi.advanceTimersByTime(4000));
  expect(within(region()).queryByText("四")).toBeNull();
  expect(within(region()).getByText("三")).toBeTruthy();
  fireEvent.click(within(region()).getByRole("button", { name: "关闭通知" }));
  expect(within(region()).queryByText("三")).toBeNull();
});

it("pauses countdown while hovered or focused and resumes remaining duration", () => {
  vi.useFakeTimers();
  render(<NotificationProvider><Actions /></NotificationProvider>);
  click("普通");
  act(() => vi.advanceTimersByTime(1000));
  const card = within(region()).getByText("普通消息").closest(".sp-toast")!;
  fireEvent.mouseEnter(card);
  fireEvent.focus(within(region()).getByRole("button", { name: "关闭通知" }));
  act(() => vi.advanceTimersByTime(6000));
  expect(within(region()).getByText("普通消息")).toBeTruthy();
  fireEvent.mouseLeave(card);
  act(() => vi.advanceTimersByTime(6000));
  expect(within(region()).getByText("普通消息")).toBeTruthy();
  fireEvent.blur(within(region()).getByRole("button", { name: "关闭通知" }), { relatedTarget: screen.getByRole("button", { name: "普通" }) });
  act(() => vi.advanceTimersByTime(2999));
  expect(within(region()).getByText("普通消息")).toBeTruthy();
  act(() => vi.advanceTimersByTime(1));
  expect(within(region()).queryByText("普通消息")).toBeNull();
});

it("keeps terminal task receipts across view changes, links to durable history, and deduplicates after dismissal", () => {
  const view = render(<NotificationProvider><Actions /></NotificationProvider>);
  click("任务回执");
  expect(within(region()).getByRole("link", { name: "查看任务" }).getAttribute("href")).toBe("#/tasks/1");
  view.rerender(<NotificationProvider><div>另一页</div></NotificationProvider>);
  expect(within(region()).getByText("任务成功")).toBeTruthy();
  fireEvent.click(within(region()).getByRole("button", { name: "关闭通知" }));
  view.rerender(<NotificationProvider><Actions /></NotificationProvider>);
  click("任务回执");
  expect(within(region()).queryByText("任务成功")).toBeNull();
});


it("moves the accessible notification viewport into the open dialog and back without reserving layout", async () => {
  render(<NotificationProvider><dialog aria-label="编辑"><Actions /></dialog></NotificationProvider>);
  const dialog = document.querySelector("dialog")!;
  act(() => dialog.showModal());
  await waitFor(() => expect(dialog.contains(region())).toBe(true));
  click("普通");
  expect(within(region()).getByText("普通消息")).toBeTruthy();
  act(() => dialog.close());
  await waitFor(() => expect(dialog.contains(region())).toBe(false));
  expect(within(region()).getByText("普通消息")).toBeTruthy();
});

function PersistentActions() {
  const notify = useNotify();
  return <button onClick={() => {
    for (let i=1; i<=4; i++) notify({title: "失败", tone: "red", onceKey: "task:"+i+":terminal", href: "#/tasks/"+i});
  }}>生成四条失败</button>;
}
it("exposes pending persistent failures with keyboard-accessible queue navigation", () => {
  render(<NotificationProvider><PersistentActions /></NotificationProvider>);
  click("生成四条失败");
  expect(within(region()).getAllByRole("alert")).toHaveLength(3);
  const next = within(region()).getByRole("button", {name: "查看队列中 1 条通知"});
  fireEvent.click(next);
  expect(within(region()).getAllByRole("link").some(link => link.getAttribute("href") === "#/tasks/4")).toBe(true);
  expect(within(region()).getAllByRole("alert")).toHaveLength(3);
});

function ReplaceableActions() {
  const notify = useNotify();
  return <>
    <button onClick={() => notify({ title: "校验文件进行中", detail: "op-1", tone: "blue", persistent: true, replaceKey: "backup-op:op-1", skipIfDismissed: true })}>开始</button>
    <button onClick={() => notify({ title: "校验文件进行中", detail: "校验副本\nop-1", tone: "blue", persistent: true, replaceKey: "backup-op:op-1", skipIfDismissed: true })}>更新进度</button>
    <button onClick={() => notify({ title: "校验文件成功", detail: "op-1", tone: "green", persistent: false, replaceKey: "backup-op:op-1", onceKey: "backup-op:op-1:terminal" })}>完成</button>
  </>;
}
it("updates replaceKey toasts in place, respects dismissal for active updates, and still shows terminal results", () => {
  vi.useFakeTimers();
  render(<NotificationProvider><ReplaceableActions /></NotificationProvider>);
  click("开始");
  expect(within(region()).getAllByRole("button", { name: "关闭通知" })).toHaveLength(1);
  click("更新进度");
  expect(within(region()).getAllByRole("button", { name: "关闭通知" })).toHaveLength(1);
  expect(within(region()).getByText(/校验副本/)).toBeTruthy();
  fireEvent.click(within(region()).getByRole("button", { name: "关闭通知" }));
  expect(within(region()).queryByText("校验文件进行中")).toBeNull();
  click("更新进度");
  expect(within(region()).queryByText("校验文件进行中")).toBeNull();
  click("完成");
  expect(within(region()).getByText("校验文件成功")).toBeTruthy();
  act(() => vi.advanceTimersByTime(4000));
  expect(within(region()).queryByText("校验文件成功")).toBeNull();
  // Re-opening the same operation ID must not leave a stale in-progress toast stuck after onceKey deduplication.
  click("开始");
  expect(within(region()).getByText("校验文件进行中")).toBeTruthy();
  click("完成");
  expect(within(region()).queryByText("校验文件进行中")).toBeNull();
  expect(within(region()).queryByText("校验文件成功")).toBeNull();
});
