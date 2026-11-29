import { defineConfig, devices } from '@playwright/test';

export default defineConfig({
  testDir: './console-teams',
  timeout: 30_000,
  expect: { timeout: 10_000 },
  workers: 1,
  retries: 0,
  reporter: 'list',
  outputDir: './test-results/console-teams',
  use: { ...devices['Desktop Chrome'], baseURL: 'http://127.0.0.1:3149', screenshot: 'only-on-failure' },
  webServer: {
    command: 'pnpm --dir ../tokamak-admin exec vite --host 127.0.0.1 --port 3149 --strictPort',
    url: 'http://127.0.0.1:3149',
    env: { TOKAMAK_API_BASE_URL: '/' },
    reuseExistingServer: false,
  },
});
