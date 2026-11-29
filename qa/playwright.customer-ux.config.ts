import { defineConfig, devices } from '@playwright/test';
import { BASE_URL, isLocalTarget } from './tests/fixtures';

// Disposable customer-UX journeys (qa/customer-ux/customer-ux.spec.ts).
//
// Deliberately NOT under ./tests, so the QA replay (flows.tests: qa/tests)
// never collects it: these journeys need the local `tokamak-customer-ux`
// Compose stack and its seeded fixtures (qa/CUSTOMER_UX.md), which a remote
// deployment or the QA sandbox does not have. Run it by hand against that
// stack:
//
//   E2E_CUSTOMER_UX=1 QA_BASE_URL=http://localhost:33001 \
//     pnpm --filter @tokamak/qa exec playwright test --config playwright.customer-ux.config.ts
//
// The spec still self-skips unless E2E_CUSTOMER_UX=1, so a stray invocation is
// a skip, not a failure.
export default defineConfig({
  testDir: './customer-ux',
  timeout: 120_000,
  expect: { timeout: 15_000 },
  workers: 1,
  retries: process.env.CI ? 1 : 0,
  reporter: [['list']],
  outputDir: '../todos/screenshots/customer-ux',
  use: {
    ...devices['Desktop Chrome'],
    baseURL: BASE_URL,
    trace: 'off',
    screenshot: 'only-on-failure',
    ignoreHTTPSErrors: isLocalTarget(BASE_URL),
  },
});
