import { afterEach, beforeEach, expect, it, vi } from "vitest";
import { trackScrollbars } from "../../src/scrollbars";

beforeEach(() => {
  vi.useFakeTimers();
  return trackScrollbars();
});
afterEach(() => {
  vi.useRealTimers();
  document.body.replaceChildren();
});

it("滚动仅显示当前区域的滑块，连续滚动会推迟隐藏", () => {
  const dialog = document.body.appendChild(document.createElement("dialog"));
  const list = dialog.appendChild(document.createElement("ul"));
  const active = () => Array.from(document.querySelectorAll("[data-scrolling]"));

  dialog.dispatchEvent(new Event("scroll"));
  expect(active()).toEqual([dialog]);
  vi.advanceTimersByTime(400);
  list.dispatchEvent(new Event("scroll"));
  vi.advanceTimersByTime(200);
  list.dispatchEvent(new Event("scroll"));
  vi.advanceTimersByTime(500);
  expect(active()).toEqual([list]);
  vi.advanceTimersByTime(200);
  expect(active()).toEqual([]);
});

it("页面滚动在根元素显示滑块，停止后隐藏", () => {
  document.dispatchEvent(new Event("scroll"));
  expect(document.documentElement.hasAttribute("data-scrolling")).toBe(true);
  vi.advanceTimersByTime(700);
  expect(document.documentElement.hasAttribute("data-scrolling")).toBe(false);
});
