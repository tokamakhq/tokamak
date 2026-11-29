import { defineConfig } from "@playwright/test";

export default defineConfig({
  testDir: "./login",
  timeout: 30_000,
  workers: 1,
  reporter: "list",
  outputDir: "../todos/screenshots/login-results",
  use: { baseURL: "http://127.0.0.1:3147", viewport: { width: 1440, height: 1000 } },
  webServer: {
    command: "pnpm --dir ../tokamak-web exec vite --host 127.0.0.1 --port 3147 --strictPort",
    url: "http://127.0.0.1:3147",
    reuseExistingServer: false,
    env: { TOKAMAK_API_BASE_URL: "/" },
  },
});
