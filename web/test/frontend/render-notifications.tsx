import { render as baseRender, type RenderOptions } from "@testing-library/react";
import type { ReactNode } from "react";
import { NotificationProvider } from "../../src/notifications";

export function render(ui: ReactNode, options?: RenderOptions) {
  return baseRender(ui, { wrapper: NotificationProvider, ...options });
}
