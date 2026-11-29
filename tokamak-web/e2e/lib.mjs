// Shared plumbing for the browser e2e specs (decision D9).
//
// Two browser modes:
//   E2E_BROWSER=headless  launch the Chromium that ships with the `puppeteer`
//                         devDependency (or E2E_CHROME_PATH when set);
//   E2E_BROWSER=cdp       attach to a Chrome already running with
//                         --remote-debugging-port=9222 (E2E_CDP_URL), which is
//                         what the tokamak-browser-test skill drives.
//
// Every spec gets a page that records console errors and failed network
// responses, a screenshot helper, and a session bootstrapped against the
// gateway's preview login. Nothing here knows about billing.

import fs from "node:fs";
import path from "node:path";
import { fileURLToPath } from "node:url";

export const config = {
  webUrl: (process.env.E2E_WEB_URL || "http://localhost:3001").replace(/\/+$/, ""),
  gatewayUrl: (process.env.E2E_GATEWAY_URL || "http://localhost:8080").replace(/\/+$/, ""),
  fakeStripeUrl: (process.env.E2E_FAKESTRIPE_URL || "http://localhost:12111").replace(/\/+$/, ""),
  browser: process.env.E2E_BROWSER || "headless",
  cdpUrl: process.env.E2E_CDP_URL || "http://127.0.0.1:9222",
  chromePath: process.env.E2E_CHROME_PATH || undefined,
  outDir:
    process.env.E2E_OUT ||
    path.join(
      path.dirname(fileURLToPath(import.meta.url)),
      "out",
      new Date().toISOString().replace(/[:.]/g, "-"),
    ),
  timeoutMs: Number(process.env.E2E_TIMEOUT_MS || 30_000),
};

export const sleep = (ms) => new Promise((r) => setTimeout(r, ms));

export class SpecError extends Error {}

export function assert(condition, message) {
  if (!condition) throw new SpecError(message);
}

export async function launchBrowser() {
  const puppeteer = (await import("puppeteer")).default;
  if (config.browser === "cdp") {
    return puppeteer.connect({
      browserURL: config.cdpUrl,
      defaultViewport: { width: 1280, height: 900 },
    });
  }
  try {
    return await puppeteer.launch({
      headless: true,
      executablePath: config.chromePath,
      defaultViewport: { width: 1280, height: 900 },
      args: ["--no-sandbox", "--disable-dev-shm-usage"],
    });
  } catch (err) {
    if (/Could not find Chrome|executablePath/i.test(String(err?.message))) {
      throw new Error(
        "Puppeteer's Chromium is not installed (pnpm blocks the download script by " +
          "default). Run `pnpm -C tokamak-web exec puppeteer browsers install chrome`, " +
          "or set E2E_CHROME_PATH to a Chrome binary, or use E2E_BROWSER=cdp.\n" +
          err.message,
      );
    }
    throw err;
  }
}

/**
 * openPage creates a page that records what went wrong on it: console errors,
 * uncaught exceptions, failed requests and 4xx/5xx responses. Specs write the
 * record next to their screenshots so a red run explains itself.
 */
export async function openPage(browser) {
  const page = await browser.newPage();
  const record = { consoleErrors: [], pageErrors: [], requestFailures: [], httpErrors: [] };
  page.on("console", (msg) => {
    if (msg.type() === "error") record.consoleErrors.push(msg.text());
  });
  page.on("pageerror", (err) => record.pageErrors.push(String(err?.message ?? err)));
  page.on("requestfailed", (req) =>
    record.requestFailures.push(`${req.method()} ${req.url()} — ${req.failure()?.errorText ?? "failed"}`),
  );
  page.on("response", (res) => {
    if (res.status() >= 400) {
      record.httpErrors.push(`${res.status()} ${res.request().method()} ${res.url()}`);
    }
  });
  return { page, record };
}

export function outPath(spec, name) {
  const dir = path.join(config.outDir, spec);
  fs.mkdirSync(dir, { recursive: true });
  return path.join(dir, name);
}

export async function shot(page, spec, name) {
  const file = outPath(spec, `${name}.png`);
  await page.screenshot({ path: file, fullPage: true });
  return file;
}

export function writeRecord(spec, record, extra = {}) {
  fs.writeFileSync(outPath(spec, "record.json"), JSON.stringify({ ...record, ...extra }, null, 2));
}

/** decodeJwt reads the claims (no verification — this is a test helper). */
export function decodeJwt(token) {
  const [, payload] = token.split(".");
  return JSON.parse(Buffer.from(payload.replace(/-/g, "+").replace(/_/g, "/"), "base64").toString("utf8"));
}

/**
 * previewLogin mints a session the way the SPA does in preview mode:
 * POST /auth/preview-login on the gateway.
 */
export async function previewLogin() {
  const res = await fetch(`${config.gatewayUrl}/auth/preview-login`, {
    method: "POST",
    headers: { "Content-Type": "application/json" },
  });
  if (!res.ok) throw new Error(`preview-login failed: ${res.status} ${await res.text()}`);
  return res.json();
}

/**
 * bootstrapSession makes `page` an authenticated tab of the web app.
 *
 * It first lets the SPA's own preview bootstrap run (src/routes/__root.tsx does
 * a preview-login itself when /v1/auth-config says preview_local). If that has
 * not produced a session within a few seconds it seeds the persisted zustand
 * store (`auth-storage`, see src/stores/auth-store.ts) with tokens from the
 * gateway and reloads. Either way the result is the same shape the app writes.
 */
export async function bootstrapSession(page) {
  await page.goto(`${config.webUrl}/account`, { waitUntil: "domcontentloaded" });
  const authed = await waitFor(page, () => isAuthenticated(page), 8_000).catch(() => false);
  if (authed) return readToken(page);

  const tokens = await previewLogin();
  const claims = decodeJwt(tokens.access_token);
  const state = {
    state: {
      user: {
        id: String(claims.sub ?? claims.user_id ?? ""),
        name: claims.name ?? claims.preferred_username ?? "Preview user",
        email: claims.email ?? "",
        avatar: claims.picture,
        pro: false,
      },
      isAuthenticated: true,
      accessToken: tokens.access_token,
      refreshToken: tokens.refresh_token,
      isImpersonating: false,
      originalAdmin: null,
    },
    version: 0,
  };
  await page.evaluate((value) => {
    window.localStorage.setItem("auth-storage", JSON.stringify(value));
  }, state);
  await page.goto(`${config.webUrl}/account`, { waitUntil: "domcontentloaded" });
  assert(await waitFor(page, () => isAuthenticated(page), 10_000), "the seeded session was not accepted");
  return readToken(page);
}

async function isAuthenticated(page) {
  return page.evaluate(() => {
    try {
      const raw = window.localStorage.getItem("auth-storage");
      if (!raw) return false;
      const parsed = JSON.parse(raw);
      return Boolean(parsed?.state?.isAuthenticated && parsed?.state?.accessToken);
    } catch {
      return false;
    }
  });
}

export async function readToken(page) {
  return page.evaluate(() => {
    const parsed = JSON.parse(window.localStorage.getItem("auth-storage") || "{}");
    return parsed?.state?.accessToken ?? null;
  });
}

/** waitFor polls an async predicate until it is truthy or the time is up. */
export async function waitFor(page, predicate, timeoutMs = config.timeoutMs, everyMs = 250) {
  const deadline = Date.now() + timeoutMs;
  let last;
  while (Date.now() < deadline) {
    last = await predicate(page);
    if (last) return last;
    await sleep(everyMs);
  }
  return false;
}

/** waitForText waits until the page's text contains `needle`. */
export async function waitForText(page, needle, timeoutMs = config.timeoutMs) {
  const found = await waitFor(
    page,
    async (p) => (await p.evaluate(() => document.body?.innerText ?? "")).includes(needle),
    timeoutMs,
  );
  assert(found, `expected to see "${needle}" on ${page.url()}`);
}

export async function pageText(page) {
  return page.evaluate(() => document.body?.innerText ?? "");
}

export async function clickTestId(page, id) {
  const sel = `[data-testid="${id}"]`;
  await page.waitForSelector(sel, { timeout: config.timeoutMs, visible: true });
  await page.click(sel);
}

export async function typeTestId(page, id, value) {
  const sel = `[data-testid="${id}"]`;
  await page.waitForSelector(sel, { timeout: config.timeoutMs, visible: true });
  // Clear by SELECTING ALL FROM THE FOCUSED ELEMENT, not by triple-clicking:
  // these amount inputs sit inside a wrapper that renders the currency symbol,
  // so a click can land on the wrapper and the selection never covers the
  // field. The old clear silently did nothing and the typed digits were
  // APPENDED — "5" typed into a pre-filled field became "0.000000000005",
  // which the amount validator then refused. The failure surfaced as "the
  // gross is not shown", three steps away from its cause.
  await page.focus(sel);
  await page.$eval(sel, (el) => el.select?.());
  await page.keyboard.press("Backspace");
  await page.type(sel, value);
  const got = await page.$eval(sel, (el) => el.value);
  if (got !== value) {
    throw new Error(`typing into ${id} produced ${JSON.stringify(got)}, expected ${JSON.stringify(value)}`);
  }
}

/** api calls the gateway as the signed-in user. */
export async function api(token, method, pathname, body) {
  const res = await fetch(`${config.gatewayUrl}${pathname}`, {
    method,
    headers: {
      Authorization: `Bearer ${token}`,
      "Content-Type": "application/json",
      ...(body?.client_operation_key ? { "Idempotency-Key": body.client_operation_key } : {}),
    },
    body: body ? JSON.stringify(body) : undefined,
  });
  const text = await res.text();
  let json = null;
  try {
    json = text ? JSON.parse(text) : null;
  } catch {
    json = null;
  }
  return { status: res.status, ok: res.ok, body: json, text };
}

/**
 * resetWallet puts the account back to "auto top-up off, no saved cards".
 *
 * Every spec drives the SAME wallet — the preview identity's organization — so
 * without this each run inherits the last one's cards. Two saved cards that
 * differ in nothing a person can see ("Visa ending 4242" twice) make the
 * assertions ambiguous, and the failure reads as "the card never appeared"
 * rather than "there were already two of them". Cleaning through the API rather
 * than the UI keeps the setup out of what is under test.
 */
export async function resetWallet(token) {
  const rule = await api(token, "GET", "/v1/billing/auto-topup");
  if (rule.ok && rule.body?.enabled) {
    await api(token, "PUT", "/v1/billing/auto-topup", {
      enabled: false,
      threshold: "0",
      amount: "0",
    });
  }
  const cards = await api(token, "GET", "/v1/billing/payment-methods");
  for (const card of cards.body?.payment_methods ?? []) {
    await api(token, "DELETE", `/v1/billing/payment-methods/${card.payment_method_id}`);
  }
  const after = await api(token, "GET", "/v1/billing/payment-methods");
  const left = after.body?.payment_methods ?? [];
  if (left.length) {
    throw new Error(`resetWallet left ${left.length} saved card(s) behind`);
  }
}

/** addDecimal adds two decimal strings exactly (test helper, 12 places max). */
export function addDecimal(a, b) {
  const scale = Math.max(fracLen(a), fracLen(b));
  const toMinor = (v) => {
    const [i, f = ""] = v.split(".");
    return BigInt(i + f.padEnd(scale, "0"));
  };
  const sum = toMinor(a) + toMinor(b);
  const digits = sum.toString().padStart(scale + 1, "0");
  return scale === 0 ? digits : `${digits.slice(0, -scale)}.${digits.slice(-scale)}`;
}

export function compareDecimal(a, b) {
  const scale = Math.max(fracLen(a), fracLen(b));
  const toMinor = (v) => {
    const [i, f = ""] = v.split(".");
    return BigInt(i + f.padEnd(scale, "0"));
  };
  const x = toMinor(a);
  const y = toMinor(b);
  return x === y ? 0 : x < y ? -1 : 1;
}

function fracLen(v) {
  const i = v.indexOf(".");
  return i < 0 ? 0 : v.length - i - 1;
}

/** fillStubCard types the fake provider's test card into the stub form. */
export async function fillStubCard(page) {
  await typeTestId(page, "stub-card-number", "4242424242424242");
  await typeTestId(page, "stub-card-exp-month", "12");
  await typeTestId(page, "stub-card-exp-year", "2032");
  await typeTestId(page, "stub-card-cvc", "123");
}
