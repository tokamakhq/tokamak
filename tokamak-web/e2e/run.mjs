#!/usr/bin/env node
// Runs the billing browser e2e specs (decision D9).
//
//   pnpm e2e                      every spec, headless
//   pnpm e2e billing-nav topup    just those
//   E2E_BROWSER=cdp pnpm e2e      attach to Chrome on http://127.0.0.1:9222
//
// Assumes the billing dev stack is up: web on :3001 built with
//   TOKAMAK_STRIPE_ADAPTER=stub TOKAMAK_FAKESTRIPE_URL=http://localhost:12111
//   TOKAMAK_CHECKOUT_ORIGINS=stripe=http://localhost:12111,airwallex=http://localhost:12112 TOKAMAK_API_BASE_URL=http://localhost:8080/
// gateway on :8080 and fakestripe on :12111 (see infra/docker/tokamak/compose.billing-dev.yml).
// Override with E2E_WEB_URL / E2E_GATEWAY_URL / E2E_FAKESTRIPE_URL.
//
// Each spec writes screenshots and a record of console/network errors under
// e2e/out/<timestamp>/<spec>/ (E2E_OUT overrides). Exit code is non-zero when
// any spec fails.

import fs from "node:fs";
import path from "node:path";
import { fileURLToPath, pathToFileURL } from "node:url";

import { config, launchBrowser, openPage, shot, writeRecord } from "./lib.mjs";

const here = path.dirname(fileURLToPath(import.meta.url));
const ALL = ["billing-nav", "topup", "cards", "auto-topup", "parked-deposit"];
const requested = process.argv.slice(2).filter((a) => !a.startsWith("-"));
const specs = requested.length ? requested : ALL;

for (const spec of specs) {
  if (!ALL.includes(spec)) {
    console.error(`unknown spec "${spec}". Known: ${ALL.join(", ")}`);
    process.exit(2);
  }
}

fs.mkdirSync(config.outDir, { recursive: true });
console.log(`e2e: web=${config.webUrl} gateway=${config.gatewayUrl} browser=${config.browser}`);
console.log(`e2e: output → ${config.outDir}`);

const browser = await launchBrowser();
const summary = [];
let failed = 0;

for (const spec of specs) {
  const started = Date.now();
  const { page, record } = await openPage(browser);
  let status = "passed";
  let error = null;
  try {
    // pathToFileURL, not the bare path: on Windows an absolute path starts
    // "D:\…", and the ESM loader reads that leading drive letter as a URL
    // scheme and refuses it. Every spec fails identically and the message names
    // protocol 'd:', which looks nothing like "your import path is fine".
    const mod = await import(pathToFileURL(path.join(here, "specs", `${spec}.mjs`)).href);
    await mod.default({ page, record, spec });
  } catch (err) {
    status = "failed";
    failed++;
    error = err instanceof Error ? (err.stack ?? err.message) : String(err);
    try {
      await shot(page, spec, "zz-failure");
    } catch {
      // The page may be gone; the record still says why.
    }
  } finally {
    writeRecord(spec, record, { status, error, url: page.url(), durationMs: Date.now() - started });
    await page.close().catch(() => {});
  }
  const line = `${status === "passed" ? "PASS" : "FAIL"}  ${spec}  (${Date.now() - started}ms)`;
  console.log(line);
  if (error) console.log(error.split("\n").map((l) => `      ${l}`).join("\n"));
  summary.push({ spec, status, error, durationMs: Date.now() - started });
}

fs.writeFileSync(path.join(config.outDir, "summary.json"), JSON.stringify(summary, null, 2));

if (config.browser === "cdp") await browser.disconnect();
else await browser.close();

process.exit(failed ? 1 : 0);
