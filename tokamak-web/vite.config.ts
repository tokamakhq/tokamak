import { defineConfig, loadEnv } from "vite";
import react from "@vitejs/plugin-react";
import tailwindcss from "@tailwindcss/vite";
import { TanStackRouterVite } from "@tanstack/router-plugin/vite";
import path from "node:path";
import { installerDefaults } from "./tooling/installer-defaults";

const trailingHashPattern = /-[A-Za-z0-9_-]{8,}$/;

function createStableFileNameFactory(defaultExt: string) {
  const seen = new Map<string, number>();

  return (baseName: string, ext = defaultExt) => {
    const normalizedBaseName = baseName.replace(trailingHashPattern, "");
    const key = `${normalizedBaseName}${ext}`;
    const nextIndex = (seen.get(key) ?? 0) + 1;

    seen.set(key, nextIndex);

    return nextIndex === 1
      ? `assets/${normalizedBaseName}${ext}`
      : `assets/${normalizedBaseName}-${nextIndex}${ext}`;
  };
}

// https://vite.dev/config/
export default defineConfig(({ mode }) => {
  const env = loadEnv(mode, process.cwd(), "");
  const isDevDeployment = env.ENVIRONMENT === "dev";

  // Dev proxy user ID for local development without auth gateway
  const devUserId = env.DEV_PROXY_USER_ID || "";
  const createDevJsFileName = createStableFileNameFactory(".js");
  const createDevAssetFileName = createStableFileNameFactory("");

  return {
    plugins: [
      installerDefaults(env.TOKAMAK_INSTALLER_RELEASES_URL, {
        band: env.TOKAMAK_INSTALLER_BAND,
        apiUrl: env.TOKAMAK_INSTALLER_API_URL,
      }),
      // Route components load lazily. A route file must export only `Route`
      // and import types with `import type`: any other export, or an import
      // left holding only an inline `type` specifier once the component is
      // split out, pins that code in the entry chunk. Dev deployments still
      // inline every chunk (build options below).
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
    // Proxy API calls through Vite to avoid CORS in local dev
    server: {
      proxy: {
        // Auth-header injecting proxy for local dev (no auth gateway)
        ...(devUserId
          ? {
              "/api-dev": {
                target: "http://localhost:8080",
                changeOrigin: true,
                rewrite: (p: string) => p.replace(/^\/api-dev/, ""),
                configure: (proxy: any) => {
                  proxy.on("proxyReq", (proxyReq: any) => {
                    proxyReq.removeHeader("Authorization");
                    proxyReq.setHeader("X-User-ID", devUserId);
                    proxyReq.setHeader("X-User-Subject", devUserId);
                    proxyReq.setHeader("X-Auth-Method", "apikey");
                  });
                },
              },
            }
          : {}),
        // Transparent proxies so JWT-auth dev sessions avoid CORS
        "/v1/": { target: "http://localhost:8080", changeOrigin: true },
        "/auth/": {
          target: "http://localhost:8080",
          changeOrigin: true,
          // /auth/callback and /auth/cli-callback are React routes (OAuth
          // redirect targets), NOT backend endpoints. Let Vite serve them
          // instead of forwarding to the backend (which 500s if the
          // backend isn't running, or returns the wrong handler if it is).
          bypass: (req: { url?: string }) => {
            if (req.url?.startsWith("/auth/callback") || req.url?.startsWith("/auth/cli-callback")) {
              return req.url;
            }
          },
        },
      },
    },
    build: isDevDeployment
      ? {
          // Stable asset paths avoid mixed-version 404s during rolling dev deploys.
          cssCodeSplit: false,
          rollupOptions: {
            output: {
              inlineDynamicImports: true,
              entryFileNames: (chunkInfo) => createDevJsFileName(chunkInfo.name),
              chunkFileNames: (chunkInfo) => createDevJsFileName(chunkInfo.name),
              assetFileNames: (assetInfo) => {
                const originalName = assetInfo.names?.[0] ?? assetInfo.name ?? "asset";
                const parsedName = path.parse(originalName);
                if (parsedName.ext === ".css") {
                  return "assets/style.css";
                }
                return createDevAssetFileName(parsedName.name, parsedName.ext);
              },
            },
          },
        }
      : undefined,
    define: {
      TOKAMAK_API_BASE_URL: JSON.stringify(env.TOKAMAK_API_BASE_URL),
      VITE_GA_ID: JSON.stringify(env.VITE_GA_ID),
      VITE_REPORT_ISSUE_URL: JSON.stringify(env.VITE_REPORT_ISSUE_URL || "/"),
      // The payment provider origins the billing screen may navigate to.
      // Comma-separated; empty falls back to the deployment's provider default
      // in billing-service.ts. It is configuration rather than a constant so a
      // provider or region change is an operator edit, not a code change that
      // tempts somebody to remove the check.
      TOKAMAK_CHECKOUT_ORIGINS: JSON.stringify(env.TOKAMAK_CHECKOUT_ORIGINS || ""),
      // Which card-entry adapter this build carries (decision D2). "real" is
      // Stripe.js; "stub" is the dev/CI adapter that talks to the fake Stripe
      // server and is selected ONLY when the variable is literally "stub" — any
      // other value, including unset, is the real one. The comparison is a
      // constant after replacement, so a production bundle carries no stub code.
      TOKAMAK_STRIPE_ADAPTER: JSON.stringify(
        env.TOKAMAK_STRIPE_ADAPTER === "stub" ? "stub" : "real",
      ),
      // Where the stub adapter's fake provider lives. Meaningless to the real
      // adapter; empty by default.
      TOKAMAK_FAKESTRIPE_URL: JSON.stringify(env.TOKAMAK_FAKESTRIPE_URL || ""),
      // The second fake provider the stub adapter talks to for Airwallex rows.
      TOKAMAK_FAKEAIRWALLEX_URL: JSON.stringify(env.TOKAMAK_FAKEAIRWALLEX_URL || ""),
      // TOKAMAK_BILLING_CURRENCY / _MIN_AMOUNT / _MAX_AMOUNT were here and are
      // gone. `GET /v1/billing/credits` now publishes `currency` and the active
      // fee schedule's bounds (D2), so the unit and the purchase limits come off
      // the response rather than out of a build — a deployment that sells in
      // another currency, or ratifies a new fee schedule, changes a database row
      // and not a web release. Do not reintroduce them: a build-time copy is a
      // second answer that goes stale silently, and it goes stale about money.
      //
      // TOKAMAK_CHECKOUT_ORIGINS stays because it is not a display setting. It
      // is the allow-list that stops a checkout redirect from becoming an open
      // redirect out of an authenticated origin, and a value the backend could
      // change at will is exactly what it must not be.
    },
  };
});
