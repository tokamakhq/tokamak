/// <reference types="vitest/config" />
import { defineConfig } from "vitest/config";
import path from "node:path";

// Standalone Vitest config (kept separate from vite.config.ts so the build
// pipeline is untouched). The current unit tests are pure-logic and DOM-free,
// so the default `node` environment is sufficient — no jsdom/testing-library
// needed. Add `environment: "jsdom"` + @testing-library/react when component
// render tests are introduced.
export default defineConfig({
  resolve: {
    alias: {
      "@": path.resolve(__dirname, "./src"),
      "@interfaces": path.resolve(__dirname, "./src/interfaces"),
    },
  },
  // Build-time globals injected by vite's `define` in vite.config.ts. Mirror the
  // ones modules read at import time so importing them under Vitest doesn't
  // throw ReferenceError (e.g. admin-service reads TOKAMAK_API_BASE_URL).
  define: {
    TOKAMAK_API_BASE_URL: JSON.stringify("/"),
    VITE_GA_ID: JSON.stringify(""),
    VITE_REPORT_ISSUE_URL: JSON.stringify("/"),
    TOKAMAK_CHECKOUT_ORIGINS: JSON.stringify(""),
    // The card-entry adapter selection, mirrored as the PRODUCTION default so a
    // test that imports the selector sees what a real build sees. The stub is
    // tested by importing it directly with an injected fetch.
    TOKAMAK_STRIPE_ADAPTER: JSON.stringify("real"),
    TOKAMAK_FAKESTRIPE_URL: JSON.stringify(""),
    // The three TOKAMAK_BILLING_* defines are gone along with the module-level
    // constants that read them: the currency and the fee schedule's bounds come
    // off the credits response now. Mirror only what a module still reads at
    // import time.
  },
  test: {
    include: ["src/**/*.test.{ts,tsx}", "tooling/**/*.test.ts"],
    // src/routes/**/*.test.tsx are TanStack route files (paths ending in
    // /test), not Vitest specs — exclude them from test discovery.
    exclude: ["src/routes/**", "node_modules/**", "dist/**"],
  },
});
