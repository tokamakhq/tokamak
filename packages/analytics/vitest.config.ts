import react from "@vitejs/plugin-react";
import { defineConfig } from "vitest/config";

// Logic-bearing helpers (windows, zero-fill, formatting, view-state
// round-trips, the query cache) run under node; the few render tests run
// under jsdom so they can assert on what a tile or a table actually shows.
export default defineConfig({
  plugins: [react()],
  test: {
    environment: "jsdom",
    setupFiles: ["./vitest.setup.ts"],
    include: ["src/**/*.test.{ts,tsx}"],
  },
});
