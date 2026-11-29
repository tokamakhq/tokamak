import { defineConfig, devices } from "@playwright/test";

// All application/payment responses are synthetic and confined to loopback.
export default defineConfig({
  testDir: "./billing",
  timeout: 30_000,
  expect: { timeout: 10_000 },
  workers: 1,
  retries: 0,
  reporter: "list",
  outputDir: "./test-results/billing",
  use: {
    ...devices["Desktop Chrome"],
    baseURL: "http://127.0.0.1:3137",
    screenshot: "only-on-failure",
    trace: "retain-on-failure",
  },
  webServer: {
    command:
      "pnpm --dir ../tokamak-web exec vite --host 127.0.0.1 --port 3137 --strictPort",
    url: "http://127.0.0.1:3137",
    reuseExistingServer: false,
    env: {
      TOKAMAK_API_BASE_URL: "/",
      TOKAMAK_STRIPE_ADAPTER: "stub",
      TOKAMAK_FAKESTRIPE_URL: "http://127.0.0.1:3137/fake-stripe",
      TOKAMAK_FAKEAIRWALLEX_URL: "http://127.0.0.1:3137/fake-airwallex",
    },
  },
});
