// A PARKED PURCHASE MUST NOT RENDER AS AN ORDINARY PENDING ONE.
//
// When the billing sweep exhausts its retries it *parks* a deposit: it stops
// trying and hands the payment to a human. On the wire that is
// `needs_attention` + `needs_attention_since` (E5). Before this build read them,
// a parked purchase was byte-identical on screen to one thirty seconds old — the
// history row said "pending", the return leg promised the balance would update
// by itself, and the one customer whose money had definitely left their account
// was told to wait.
//
// The park cannot be produced through the API: it is what the sweep does after
// its retry budget runs out, and waiting that out is not a test. So this spec
// creates a real deposit through the gateway, leaves it unpaid, and parks it
// with one UPDATE through the compose database — then asserts what the page
// says. It FAILS, rather than skipping, when that database is not reachable:
// the first draft skipped, the runner counted the skip as a pass, and the suite
// went green with the render check never run — which is worse than not having
// the spec. Every spec here already needs the compose stack.
import { execFile } from "node:child_process";
import { promisify } from "node:util";

import {
  api,
  assert,
  bootstrapSession,
  config,
  pageText,
  shot,
  waitFor,
  waitForText,
} from "../lib.mjs";

const run = promisify(execFile);

const DB_CONTAINER = process.env.E2E_DB_CONTAINER || "tokamak-api-db-1";
const DB_USER = process.env.E2E_DB_USER || "tokamak";
const DB_NAME = process.env.E2E_DB_NAME || "tokamak";
const DB_SCHEMA = process.env.TOKAMAK_BILLING_DB_SCHEMA || "tokamak_billing";

/** psql runs one statement in the compose database, or throws. */
async function psql(sql) {
  const { stdout } = await run(
    "docker",
    ["exec", DB_CONTAINER, "psql", "-U", DB_USER, "-d", DB_NAME, "-v", "ON_ERROR_STOP=1", "-tAc", sql],
    { env: { ...process.env, MSYS_NO_PATHCONV: "1" } },
  );
  return stdout.trim();
}

export default async function parkedDeposit({ page, spec, record }) {
  // bootstrapSession returns the session token AND makes the tab authenticated,
  // which the page assertions below need anyway.
  const token = await bootstrapSession(page);

  // A REAL DEPOSIT, through the real route. Parking a fabricated row would test
  // the presenter against a shape the service never produces.
  const key = `e2e-parked-${Date.now()}`;
  const created = await api(token, "POST", "/v1/billing/deposits", {
    client_operation_key: key,
    amount: "10.00",
    currency: "USD",
    mode: "checkout",
  });
  assert(created.ok, `could not create the deposit to park: ${created.status} ${created.text}`);
  const depositId = created.body?.deposit_id;
  assert(depositId, "the create answered without a deposit_id");

  // Left UNPAID on purpose: pending is the status a park actually happens to.
  //
  // THIS DOES NOT SKIP WHEN THE DATABASE IS UNREACHABLE, and the first draft of
  // this spec did. A skip that the runner counts as a pass is worse than no
  // spec: the suite went green while the render check had not run, which is the
  // same failure the Go billing job spends a `grep -q -- '--- SKIP'` guarding
  // against. Every spec in this suite already requires the compose stack, so an
  // unreachable compose database is a broken environment, not a lighter one.
  let out;
  try {
    out = await psql(
      `update ${DB_SCHEMA}.deposits set parked_at = now() - interval '3 days 2 hours', ` +
        `park_reason = 'e2e: sweep retries exhausted' where deposit_id = '${depositId}' ` +
        `returning deposit_id`,
    );
  } catch (err) {
    throw new Error(
      `could not park a deposit through the compose database (container ` +
        `"${DB_CONTAINER}", schema "${DB_SCHEMA}"): ${err.message}\n` +
        "Set E2E_DB_CONTAINER / TOKAMAK_BILLING_DB_SCHEMA if this stack names them differently.",
    );
  }
  assert(
    out.includes(depositId),
    `the park UPDATE matched no row for ${depositId} — it returned ${JSON.stringify(out)}`,
  );

  // The service must say so before the page can. Asserting the DTO here is what
  // separates "the page does not render the flag" from "the flag never arrived".
  const dto = await api(token, "GET", `/v1/billing/deposits/${depositId}`);
  assert(dto.ok, `could not re-read the parked deposit: ${dto.status}`);
  assert(
    dto.body?.needs_attention === true,
    `the service did not report the park: needs_attention=${JSON.stringify(dto.body?.needs_attention)}`,
  );
  assert(
    typeof dto.body?.needs_attention_since === "string",
    "the service reported a park with no timestamp, so the page can state no age",
  );

  await page.goto(`${config.webUrl}/settings/billing`, { waitUntil: "domcontentloaded" });
  await waitForText(page, "Billing");

  // The row's own badge, found by test id rather than by reading the badge text,
  // so a copy change does not fail this and a MISSING badge does.
  const badge = await waitFor(
    page,
    (p) => p.$(`[data-deposit-id="${depositId}"] [data-testid="deposit-needs-attention"]`),
    20_000,
  );
  assert(
    badge,
    "the parked purchase rendered with no 'needs attention' badge — it is indistinguishable " +
      "from a pending one, which is the defect this spec exists for",
  );
  // SCROLLED INTO VIEW BEFORE THE SHOT. The app scrolls an inner container
  // rather than the document, so `fullPage: true` captures the viewport and a
  // screenshot named "01-history-row" showed everything except the history row —
  // an artifact a human is supposed to check, that could not be checked.
  await page.$eval(`[data-deposit-id="${depositId}"]`, (el) =>
    el.scrollIntoView({ block: "center" }),
  );
  await shot(page, spec, "01-history-row");

  const rowText = await page.$eval(
    `[data-deposit-id="${depositId}"]`,
    (el) => el.textContent ?? "",
  );
  assert(
    /not progressing automatically/i.test(rowText),
    `the row carried no explanation of the park: ${JSON.stringify(rowText.slice(0, 300))}`,
  );
  assert(
    /3 days/.test(rowText),
    `the row did not say how long it has been waiting: ${JSON.stringify(rowText.slice(0, 300))}`,
  );

  // THE RETURN LEG IS THE WORSE HALF. A customer arriving back from the payment
  // page reads a banner, and for a parked deposit the old banner promised the
  // balance would update within a minute.
  await page.goto(`${config.webUrl}/settings/billing?deposit=${depositId}`, {
    waitUntil: "domcontentloaded",
  });
  const banner = await waitFor(
    page,
    async (p) => {
      const t = await pageText(p);
      return /needs attention/i.test(t) ? t : false;
    },
    20_000,
  );
  assert(
    banner,
    "the return leg did not tell the customer this purchase needs attention",
  );
  assert(
    !/within a minute|in a moment/i.test(banner),
    "the return leg still promises the balance updates by itself, over a purchase " +
      "nothing is retrying",
  );
  await shot(page, spec, "02-return-leg");

  record.parkedDepositId = depositId;
}
