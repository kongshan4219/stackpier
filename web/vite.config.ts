import { cwd } from "node:process";
import react from "@vitejs/plugin-react";
import { defineConfig, loadEnv } from "vite";

export default defineConfig(({ command, mode, isPreview }) => {
  const prototype = mode === "prototype";
  const env = prototype ? {} : loadEnv(mode, cwd(), "STACKPIER_");

  return {
    plugins: [react(), prototype && {
      name: "prototype-isolation",
      transformIndexHtml() {
        // Only the development server needs a live connection for hot updates.
        const connect = command === "serve" && !isPreview ? "ws://127.0.0.1:5188" : "'none'";
        return [{ tag: "meta", injectTo: "head-prepend", attrs: {
          "http-equiv": "Content-Security-Policy",
          content: `connect-src ${connect}; form-action 'none'; frame-src 'none'`,
        } }];
      },
    }],
    build: {
      outDir: prototype ? "dist-prototype" : "dist",
      // The console CSP allows same-origin fonts only, even for small subsets.
      assetsInlineLimit: (path) => /\.woff2?$/i.test(path) ? false : undefined,
    },
    define: { "import.meta.env.STACKPIER_DEV_DEMO": !prototype && command === "serve" && !isPreview },
    server: {
      host: "127.0.0.1",
      ...(prototype && { port: 5188, strictPort: true }),
      proxy: prototype ? undefined : {
        "/api/v1/": {
          target: env.STACKPIER_API_TARGET || "http://127.0.0.1:8080",
        },
      },
    },
  };
});
