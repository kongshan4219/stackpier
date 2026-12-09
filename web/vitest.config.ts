import { defineConfig } from "vitest/config";

export default defineConfig({
  define: { "import.meta.env.STACKPIER_DEV_DEMO": false },
  test: {
    include: ["test/frontend/**/*.test.{ts,tsx}"],
    environment: "jsdom",
    setupFiles: ["test/frontend/setup.ts"],
    unstubGlobals: true,
    restoreMocks: true,
    coverage: {
      provider: "v8",
      reportsDirectory: "coverage/frontend",
      include: ["src/**/*.{ts,tsx}"],
      exclude: ["src/**/*.d.ts", "src/types.ts"],
      reporter: [["text", { skipFull: false }], "html", "json-summary"],
    },
  },
});
