// A purchase through the STUB adapter: quote → pay in place → the return leg
// re-reads the deposit → the balance rose by the PRINCIPAL → the history row
// carries a receipt link.
import {
  addDecimal,
  api,
  assert,
  bootstrapSession,
  compareDecimal,
  config,
  fillStubCard,
  pageText,
  shot,
  typeTestId,
  waitFor,
  waitForText,
} from "../lib.mjs";

const AMOUNT = "10";

export default async function topup({ page, spec }) {
  const token = await bootstrapSession(page);

  const before = await api(token, "GET", "/v1/billing/credits");
  assert(before.ok, `GET /v1/billing/credits → ${before.status} ${before.text}`);
  const availableBefore = String(before.body.available);
  const cfg = await api(token, "GET", "/v1/billing/config");
  assert(cfg.ok, `GET /v1/billing/config → ${cfg.status} ${cfg.text}`);
  assert(cfg.body.card_entry === "elements", `this spec needs card_entry=elements, got ${cfg.body.card_entry}`);

  await page.goto(`${config.webUrl}/settings/billing#add-credit`, { waitUntil: "domcontentloaded" });
  await page.waitForSelector('[data-testid="deposit-form"]', { timeout: config.timeoutMs });
  await shot(page, spec, "01-form");

  // A saved card may be pre-selected from an earlier run; pay with a NEW card
  // so the Payment Element leg is the one exercised.
  const newCard = await page.$('[data-testid="deposit-card-picker"] input[value="new"]');
  if (newCard) await newCard.click();
  await typeTestId(page, "deposit-amount", AMOUNT);
  await waitFor(page, async (p) => !(await p.$('[data-testid="deposit-submit"][disabled]')));
  await page.click('[data-testid="deposit-submit"]');
  await page.waitForSelector('[data-testid="purchase-quote-review"]', { timeout: config.timeoutMs });
  const review = await page.$eval('[data-testid="purchase-quote-review"]', el => el.textContent);
  assert(/Total payment/.test(review), "the pre-purchase review omitted the server total");
  await shot(page, spec, "02-quote-review");
  await page.click('[data-testid="deposit-submit"]');

  await page.waitForSelector('[data-testid="deposit-pay-step"]', { timeout: config.timeoutMs });
  const quoteText = await pageText(page);
  assert(/Pay \$/.test(quoteText), "the pay step did not show a gross to pay");
  await shot(page, spec, "02-pay-step");

  await fillStubCard(page);
  await page.click('[data-testid="deposit-pay"]');

  // The in-place confirm ends in a navigation to ?deposit=<id>.
  await waitFor(page, (p) => /[?&]deposit=/.test(p.url()), config.timeoutMs);
  const depositId = new URL(page.url()).searchParams.get("deposit");
  assert(depositId, "the return leg carried no deposit id");
  await shot(page, spec, "03-return-leg");

  // The webhook may lag the browser. Wait for the SERVICE to say credited,
  // then reload so the landing re-reads it.
  const credited = await waitFor(
    page,
    async () => {
      const d = await api(token, "GET", `/v1/billing/deposits/${encodeURIComponent(depositId)}`);
      return d.ok && d.body?.status === "credited" ? d.body : false;
    },
    45_000,
    1_000,
  );
  assert(credited, `deposit ${depositId} never reached "credited"`);
  await page.reload({ waitUntil: "domcontentloaded" });
  await waitForText(page, "Payment applied");
  await shot(page, spec, "04-credited");

  // The balance rose by the principal (the fee is not credit).
  const after = await api(token, "GET", "/v1/billing/credits");
  assert(after.ok, `GET /v1/billing/credits → ${after.status}`);
  const expected = addDecimal(availableBefore, credited.credited_principal ?? AMOUNT);
  assert(
    compareDecimal(String(after.body.available), expected) >= 0,
    `available should be at least ${expected} (was ${availableBefore}), got ${after.body.available}`,
  );

  // The history row and its receipt link.
  const row = await waitFor(page, (p) => p.$(`[data-deposit-id="${depositId}"]`), config.timeoutMs);
  assert(row, `no history row for ${depositId}`);
  const receipt = await row.$('[data-testid="deposit-receipt"]');
  assert(receipt, `the row for ${depositId} has no receipt control`);
  assert(await receipt.evaluate(el => el.tagName === "BUTTON"), "local receipt needs an authenticated download button");
  const receiptResponse = page.waitForResponse(response => response.request().method() === "GET" && response.url().endsWith(`/deposits/${depositId}/receipt`));
  await receipt.click();
  const downloaded = await receiptResponse;
  assert(downloaded.ok(), `receipt download failed: ${downloaded.status()}`);
  assert(downloaded.request().headers().authorization?.startsWith("Bearer "), "receipt request was not authenticated");
  assert((downloaded.headers()["content-type"] ?? "").includes("text/html"), "receipt was not an HTML document");
  await shot(page, spec, "05-history");
}
