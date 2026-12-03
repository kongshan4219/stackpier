import { cwd } from "node:process";
import react from "@vitejs/plugin-react";
import { defineConfig, loadEnv } from "vite";

export default defineConfig(({ mode }) => {
  const env = loadEnv(mode, cwd(), "STACKPIER_");

  return {
    plugins: [react()],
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
