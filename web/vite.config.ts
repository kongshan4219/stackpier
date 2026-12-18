import { cwd } from "node:process";
import react from "@vitejs/plugin-react";
import { defineConfig, loadEnv } from "vite";

export default defineConfig(({ command, mode, isPreview }) => {
  const env = loadEnv(mode, cwd(), "STACKPIER_");

  return {
    plugins: [react()],
    build: {
      // The console CSP allows same-origin fonts only, even for small subsets.
      assetsInlineLimit: (path) => /\.woff2?$/i.test(path) ? false : undefined,
    },
    // Use the Vite command, not NODE_ENV: no build should embed the demo dataset.
    define: { "import.meta.env.STACKPIER_DEV_DEMO": command === "serve" && !isPreview },
    server: {
      host: "127.0.0.1",
      proxy: {
        "/api/v1/": {
          target: env.STACKPIER_API_TARGET || "http://127.0.0.1:8080",
        },
      },
    },
  };
});
