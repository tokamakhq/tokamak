// Auto top-up: with a default card on file, set threshold and amount, turn it
// on, and the screen shows the GROSS the card will be charged.
import {
  api,
  assert,
  bootstrapSession,
  clickTestId,
  config,
  fillStubCard,
  resetWallet,
  shot,
  typeTestId,
  waitFor,
  waitForText,
} from "../lib.mjs";

export default async function autoTopup({ page, spec }) {
  const token = await bootstrapSession(page);
  // A known wallet: the assertions below are about the rule this spec sets,
  // not about whatever the previous run left saved.
  await resetWallet(token);
  await page.goto(`${config.webUrl}/settings/billing#saved-cards`, { waitUntil: "domcontentloaded" });
  await page.waitForSelector('[data-testid="auto-topup"]', { timeout: config.timeoutMs });
  await page.waitForSelector('[data-testid="cards-list"]', { timeout: config.timeoutMs });

  // A default card is a precondition; add one through the stub if none exists.
  const hasDefault = await waitFor(
    page,
    async (p) => {
      const rows = await p.$$eval('[data-testid="card-row"]', (els) => els.map((e) => e.dataset.default));
      return rows.some((d) => d === "true") ? true : false;
    },
    5_000,
  ).catch(() => false);
  if (!hasDefault) {
    await waitFor(page, async (p) => !(await p.$('[data-testid="add-card"][disabled]')));
    await clickTestId(page, "add-card");
    await page.waitForSelector('[data-testid="stub-card-form"]', { timeout: config.timeoutMs });
    await fillStubCard(page);
    await clickTestId(page, "add-card-save");
    await waitForText(page, "Card saved", 45_000);
    await page.keyboard.press("Escape");
  }
  await shot(page, spec, "01-before");

  await page.click('#auto-topup-setup');
  await typeTestId(page, "auto-topup-threshold", "5");
  await typeTestId(page, "auto-topup-amount", "20");
  await page.click('[role="dialog"] button[type="submit"]');
  const gross = await waitFor(page, (p) => p.$('[data-testid="auto-topup-gross"]'));
  assert(gross, "the per-top-up charge is not shown before enabling");
  const grossText = await gross.evaluate((el) => el.textContent);
  assert(/charges\s+\S*\d/.test(grossText), `gross line has no amount: ${grossText}`);
  await shot(page, spec, "02-review");
  await clickTestId(page, "auto-topup-save");
  await waitFor(page, (p) => p.$('[data-testid="auto-topup-disable"]'));
  await shot(page, spec, "03-enabled");

  const rule = await api(token, "GET", "/v1/billing/auto-topup");
  assert(rule.ok, `GET /v1/billing/auto-topup → ${rule.status} ${rule.text}`);
  assert(rule.body.enabled === true, "the service does not report auto top-up as enabled");
  assert(String(rule.body.amount).replace(/\.0+$/, "") === "20", `amount saved as ${rule.body.amount}`);
  assert(String(rule.body.threshold).replace(/\.0+$/, "") === "5", `threshold saved as ${rule.body.threshold}`);

  // Leave the rule OFF so the cards spec can remove the last card later.
  await clickTestId(page, "auto-topup-disable");
  await waitFor(page, async (p) => !(await p.$('[data-testid="auto-topup-disable"]')));
  await shot(page, spec, "04-disabled-again");
}
