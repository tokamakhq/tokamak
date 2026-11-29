import { defineConfig, loadEnv } from "vite";
import react from "@vitejs/plugin-react";
import tailwindcss from "@tailwindcss/vite";
import { TanStackRouterVite } from "@tanstack/router-plugin/vite";
import path from "node:path";

// The platform-administrator console. Deployed separately from the customer
// app (admin.tokamak.sh), so its bundle contains only platform surfaces — no
// chat, no conversations, no end-user API-key management, and none of the
// organization-scoped admin area.
export default defineConfig(({ mode }) => {
  const env = loadEnv(mode, process.cwd(), "");

  return {
    plugins: [
      // Route components load lazily. A route file must export only `Route`
      // and import types with `import type`: any other export, or an import
      // left holding only an inline `type` specifier once the component is
      // split out, pins that code in the entry chunk.
      TanStackRouterVite({ target: "react", autoCodeSplitting: true }),
      react(),
      tailwindcss(),
    ],
    resolve: {
      alias: {
        "@": path.resolve(__dirname, "./src"),
        "@interfaces": path.resolve(__dirname, "./src/interfaces"),
      },
      dedupe: ["react", "react-dom"],
    },
    define: {
      // Baked in at build time, exactly as the customer app does it.
      TOKAMAK_API_BASE_URL: JSON.stringify(
        env.TOKAMAK_API_BASE_URL || "http://localhost:8080/",
      ),
    },
    server: { port: 3003 },
    preview: { port: 3003 },
    build: {
      outDir: "dist",
      sourcemap: false,
    },
  };
});
