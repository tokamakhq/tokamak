// Saved cards: add through the stub adapter → the row appears (default badge on
// the first card) → make another one default → remove.
import {
  api,
  assert,
  bootstrapSession,
  clickTestId,
  config,
  fillStubCard,
  resetWallet,
  shot,
  waitFor,
  waitForText,
} from "../lib.mjs";

async function cardRows(page) {
  return page.$$eval('[data-testid="card-row"]', (els) =>
    els.map((el) => ({ id: el.dataset.cardId, isDefault: el.dataset.default === "true" })),
  );
}

async function addCard(page, spec, tag) {
  await clickTestId(page, "add-card");
  await page.waitForSelector('[data-testid="add-card-dialog"]', { timeout: config.timeoutMs });
  await page.waitForSelector('[data-testid="stub-card-form"]', { timeout: config.timeoutMs });
  await fillStubCard(page);
  await shot(page, spec, `${tag}-dialog`);
  await clickTestId(page, "add-card-save");
  await waitForText(page, "Card saved", 45_000);
  await shot(page, spec, `${tag}-saved`);
  // Close the dialog.
  await page.keyboard.press("Escape");
  await waitFor(page, async (p) => !(await p.$('[data-testid="add-card-dialog"]')));
}

export default async function cards({ page, spec }) {
  const token = await bootstrapSession(page);
  // A known wallet: auto top-up off (so the last-card removal at the end can
  // succeed) and no saved cards (so "the card that was just added" is
  // unambiguous even though every stub card is a Visa ending 4242).
  await resetWallet(token);

  await page.goto(`${config.webUrl}/settings/billing#saved-cards`, { waitUntil: "domcontentloaded" });
  await page.waitForSelector('[data-testid="cards-list"]', { timeout: config.timeoutMs });
  await waitFor(page, async (p) => !(await p.$('[data-testid="add-card"][disabled]')));
  const initial = await cardRows(page);
  await shot(page, spec, "01-before");

  await addCard(page, spec, "02-first");
  let rows = await waitFor(page, async (p) => {
    const r = await cardRows(p);
    return r.length === initial.length + 1 ? r : false;
  });
  assert(rows, "the first added card never appeared in the list");
  assert(rows.some((r) => r.isDefault), "no card is marked default after adding one");

  await addCard(page, spec, "03-second");
  rows = await waitFor(page, async (p) => {
    const r = await cardRows(p);
    return r.length === initial.length + 2 ? r : false;
  });
  assert(rows, "the second added card never appeared in the list");

  // Make a non-default card the default.
  const nonDefault = rows.find((r) => !r.isDefault);
  assert(nonDefault, "expected a non-default card to promote");
  await page.click(`[data-card-id="${nonDefault.id}"] [data-testid="card-make-default"]`);
  const promoted = await waitFor(page, async (p) => {
    const r = await cardRows(p);
    return r.find((x) => x.id === nonDefault.id)?.isDefault ? r : false;
  });
  assert(promoted, `card ${nonDefault.id} never became the default`);
  await shot(page, spec, "04-default-changed");

  // Remove the card that is now NOT the default.
  const victim = promoted.find((r) => !r.isDefault);
  assert(victim, "expected a non-default card to remove");
  await page.click(`[data-card-id="${victim.id}"] [data-testid="card-remove"]`);
  await clickTestId(page, "card-remove-confirm");
  const removed = await waitFor(page, async (p) => {
    const r = await cardRows(p);
    return r.every((x) => x.id !== victim.id) ? r : false;
  });
  assert(removed, `card ${victim.id} is still listed after removal`);
  await shot(page, spec, "05-removed");

  // The service agrees.
  const list = await api(token, "GET", "/v1/billing/payment-methods");
  assert(list.ok, `GET /v1/billing/payment-methods → ${list.status}`);
  assert(
    !list.body.payment_methods.some((m) => m.payment_method_id === victim.id),
    "the service still lists the removed card",
  );
}
