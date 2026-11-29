import { defineConfig, devices } from '@playwright/test';
import { BASE_URL, isLocalTarget } from './tests/fixtures';

// Tokamak's end-to-end suite.
//
// Run by hand or in CI against the local compose stack or a deployment:
//
//   pnpm --filter @tokamak/qa exec playwright install chromium   # once
//   E2E_API_URL=http://localhost:8080 pnpm --filter @tokamak/qa test
//
// The replay sets QA_BASE_URL (and PLAYWRIGHT_BASE_URL) to the environment's
// base_url; with neither set this targets the local web container on :3001.
// See tests/fixtures.ts for every other knob (API origin, credentials).
//
// One worker, no retries by default: the flows share one deployment and one
// login, and a flake here is a finding about the product or the suite, not
// noise to paper over. The replay counts a pass-on-retry separately
// ("flaked"), so retries stay visible when CI does turn them on.
export default defineConfig({
  testDir: './tests',
  timeout: 120_000,
  expect: { timeout: 15_000 },
  workers: 1,
  retries: process.env.CI ? 1 : 0,
  reporter: process.env.CI ? [['list'], ['github']] : [['list']],
  outputDir: '../todos/screenshots/qa',
  use: {
    ...devices['Desktop Chrome'],
    baseURL: BASE_URL,
    trace: 'retain-on-failure',
    screenshot: 'only-on-failure',
    // Self-signed certificates are tolerated only for local targets; a remote
    // deployment's certificate is verified, since real credentials cross it.
    ignoreHTTPSErrors: isLocalTarget(BASE_URL),
  },
  projects: [
    // Signs every role in once and saves its storage state; the flows reuse
    // it. Also where the suite refuses to run against a deployment it cannot
    // authenticate to, with a message naming the missing credential.
    { name: 'setup', testMatch: /seed\.spec\.ts/ },
    {
      name: 'chromium',
      testIgnore: /seed\.spec\.ts/,
      dependencies: ['setup'],
    },
  ],
});
