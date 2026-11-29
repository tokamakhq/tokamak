import react from "@vitejs/plugin-react";
import { defineConfig } from "vitest/config";

// Unit tests for the package's logic-bearing helpers (cn, useIsMobile,
// FieldError). Storybook + axe + Chromatic cover rendering/a11y/visual
// regression; this covers the pure logic those layers don't exercise.
export default defineConfig({
  plugins: [react()],
  test: {
    environment: "jsdom",
    setupFiles: ["./vitest.setup.ts"],
    include: ["src/**/*.test.{ts,tsx}"],
  },
});
