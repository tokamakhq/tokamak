import { defineConfig, devices } from '@playwright/test';

// Browser regressions with synthetic responses only. No deployed data or seed.
export default defineConfig({
  testDir: './insights',
  timeout: 30_000,
  expect: { timeout: 10_000 },
  workers: 1,
  retries: 0,
  reporter: 'list',
  outputDir: './test-results/insights',
  use: { ...devices['Desktop Chrome'], baseURL: 'http://127.0.0.1:3127', trace: 'retain-on-failure', screenshot: 'only-on-failure' },
  webServer: {
    command: 'pnpm --dir ../tokamak-web exec vite --host 127.0.0.1 --port 3127 --strictPort',
    url: 'http://127.0.0.1:3127',
    env: { TOKAMAK_API_BASE_URL: '/' },
    reuseExistingServer: false,
  },
});
