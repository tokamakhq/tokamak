import { defineConfig, devices } from '@playwright/test';

export default defineConfig({
  testDir: './operations', timeout: 30_000, workers: 1, retries: 0,
  reporter: 'list', outputDir: './test-results/operations',
  use: { ...devices['Desktop Chrome'], baseURL: 'http://127.0.0.1:3147', screenshot: 'only-on-failure' },
  webServer: {
    command: 'pnpm --dir ../tokamak-admin exec vite --host 127.0.0.1 --port 3147 --strictPort',
    url: 'http://127.0.0.1:3147', reuseExistingServer: false,
    env: { TOKAMAK_API_BASE_URL: '/' },
  },
});
