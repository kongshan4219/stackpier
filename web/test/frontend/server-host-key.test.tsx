import { act, fireEvent, screen, waitFor, within } from "@testing-library/react";
import { render } from "./render-notifications";
import { expect, it, vi } from "vitest";
import { ApiError } from "../../src/api";
import { ServersPage } from "../../src/servers";
import type { Server } from "../../src/types";
import { deferred, mockApi } from "./component-api";

const server: Server = {
  id: "edge", name: "边缘节点", host: "edge.test", port: 22, username: "root", auth_type: "password",
  managed_root: "/srv/stackpier", monitor_enabled: false, monitor_interval_sec: 30,
  status: "offline", last_error: "", last_seen_at: null, host_key_fingerprint: "SHA256:old",
  os_info: "", arch: "", cpu_cores: 0, memory_total_bytes: 0, capabilities: { systemd: false, docker_compose: false },
  created_at: "2026-01-01T00:00:00Z", updated_at: "2026-01-01T00:00:00Z",
};
const mismatch = new ApiError(409, "SSH_HOSTKEY_MISMATCH", "SSH host key mismatch", {
  expected_fingerprint: server.host_key_fingerprint, observed_fingerprint: "SHA256:observed",
});
const confirmButton = { name: "确认新指纹" };

async function probeFailure(error: ApiError, reread = server) {
  const receipt = deferred<Server>();
  const trust = vi.fn(() => receipt.promise);
  const detail = vi.fn().mockReturnValueOnce(server).mockReturnValue(reread);
  const api = mockApi((path, options) => {
    if (path === "/servers/edge") return detail();
    if (path === "/servers/edge/probe") throw error;
    if (path === "/servers/edge/trust-host-key") {
      expect(options.method).toBe("POST");
      expect(JSON.parse(String(options.body))).toEqual({ confirm_change: true });
      return trust();
    }
    if (path.endsWith("/metrics/latest")) return null;
    return [];
  });
  const view = render(<ServersPage selectedId={server.id} api={api} refresh={0} />);
  const panel = within(screen.getByRole("region", { name: "服务器详情" }));
  fireEvent.click(await panel.findByRole("button", { name: "同步探测" }));
  await panel.findByRole("alert");
  await waitFor(() => expect(detail).toHaveBeenCalledTimes(2));
  expect(trust).not.toHaveBeenCalled();
  return { panel, receipt, trust, detail, view, api };
}

it("shows the actual saved key if it changed again between probe and confirmation", async () => {
  const { panel, receipt, trust, detail } = await probeFailure(mismatch);
  fireEvent.click(await panel.findByRole("button", confirmButton));
  expect(trust).toHaveBeenCalledTimes(1);
  expect(panel.getByRole<HTMLButtonElement>("button", { name: "同步探测" }).disabled).toBe(true);
  const current = { ...server, host_key_fingerprint: "SHA256:another" };
  detail.mockReturnValue(current);
  await act(async () => receipt.resolve(current));
  expect(panel.getByText("SHA256:another")).toBeTruthy();
  expect(panel.getByRole("alert").textContent).toContain("与本次检测的指纹不同");
  expect(panel.queryByRole("button", confirmButton)).toBeNull();
});

it("rereads the saved key after a lost confirmation response and never resubmits", async () => {
  const { panel, trust, detail } = await probeFailure(mismatch);
  trust.mockRejectedValueOnce(new ApiError(0, "NETWORK_ERROR", "确认回执丢失"));
  detail.mockReturnValue({ ...server, host_key_fingerprint: "SHA256:observed" });
  fireEvent.click(await panel.findByRole("button", confirmButton));
  expect(await panel.findByText("确认回执丢失")).toBeTruthy();
  expect(await panel.findByText("SHA256:observed")).toBeTruthy();
  expect(panel.queryByRole("button", confirmButton)).toBeNull();
  expect(trust).toHaveBeenCalledTimes(1);
});

it("preserves pending confirmation across navigation and shows the latest server after a delayed receipt", async () => {
  const { panel, receipt, trust, detail, view, api } = await probeFailure(mismatch);
  fireEvent.click(await panel.findByRole("button", confirmButton));
  view.rerender(<div />);
  detail.mockReturnValue({ ...server, host_key_fingerprint: "SHA256:latest" });
  view.rerender(<ServersPage selectedId={server.id} api={api} refresh={1} />);
  await screen.findByText("SHA256:latest");
  expect(screen.getByRole<HTMLButtonElement>("button", { name: "同步探测" }).disabled).toBe(true);
  await act(async () => receipt.resolve({ ...server, port: 2222, host_key_fingerprint: "SHA256:observed" }));
  expect((await screen.findByRole("alert")).textContent).toContain("端点");
  expect(screen.getByText("SHA256:latest")).toBeTruthy();
  expect(trust).toHaveBeenCalledTimes(1);
});

it("rereads details after an incomplete confirmation receipt", async () => {
  const { panel, receipt, detail } = await probeFailure(mismatch);
  fireEvent.click(await panel.findByRole("button", confirmButton));
  await act(async () => receipt.resolve({ host_key_fingerprint: "SHA256:observed" } as Server));
  expect(panel.getByRole("alert").textContent).toContain("回执");
  expect(detail).toHaveBeenCalledTimes(3);
  expect(panel.getByText(server.host_key_fingerprint)).toBeTruthy();
});

it.each([
  ["unreachable host", new ApiError(502, "SSH_CONNECT_FAILED", "connection failed"), server],
  ["missing observed fingerprint", new ApiError(409, "SSH_HOSTKEY_MISMATCH", "incomplete", { expected_fingerprint: server.host_key_fingerprint }), server],
  ["whitespace-padded key", new ApiError(409, "SSH_HOSTKEY_MISMATCH", "invalid", { ...mismatch.details, observed_fingerprint: server.host_key_fingerprint + " " }), server],
  ["changed port", mismatch, { ...server, port: 2222 }],
  ["already replaced key", mismatch, { ...server, host_key_fingerprint: "SHA256:other" }],
] as const)("does not offer trust after %s", async (_label, error, current) => {
  const { panel } = await probeFailure(error, current);
  expect(panel.queryByRole("button", confirmButton)).toBeNull();
});
