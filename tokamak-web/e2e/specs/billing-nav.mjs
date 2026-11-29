// The Billing entry is on the rail, in its Organization group, for a caller who
// holds org.billing.view in the active organization, and links to the unified
// usage workspace. It starts from the caller's own Account page: the rail is
// the same on every signed-in page.
import { assert, bootstrapSession, config, pageText, shot, waitFor, waitForText } from "../lib.mjs";

export default async function billingNav({ page, spec }) {
  await bootstrapSession(page);
  await page.goto(`${config.webUrl}/account`, { waitUntil: "domcontentloaded" });
  await waitForText(page, "Profile");
  await shot(page, spec, "01-account");

  // The rail item exists (fail-closed: it appears once the RBAC snapshot lands).
  const link = await waitFor(page, (p) => p.$('a[href="/settings/billing"]'), 15_000);
  assert(link, "the Billing rail item never appeared — does the preview user hold org.billing.view?");
  await link.click();
  await waitFor(page, (p) => p.url().includes("/settings/billing"));
  await waitForText(page, "Billing");
  await shot(page, spec, "02-billing");

  // The balance card or an honest banner — never a blank screen.
  const text = await waitFor(
    page,
    async (p) => {
      const t = await pageText(p);
      return /Available|could not|cannot view|permissions/i.test(t) ? t : false;
    },
    20_000,
  );
  assert(text, "the billing screen rendered neither a balance nor an explanation");

  // Billing links to the shared usage workspace with explicit org context.
  await page.click('main a[href^="/analytics"]');
  assert(await waitFor(page, p => new URL(p.url()).pathname === "/analytics"), "usage link did not open analytics");
  await waitForText(page, "Analytics");
  assert(new URL(page.url()).searchParams.has("org"), "usage link lost organization context");
  // Historical Spend bookmarks keep their caller audience and time range.
  await page.goto(`${config.webUrl}/settings/billing?tab=spend&range=30d`, { waitUntil: "domcontentloaded" });
  assert(await waitFor(page, p => new URL(p.url()).pathname === "/analytics"), "legacy Spend did not redirect");
  const search = new URL(page.url()).searchParams;
  assert(search.get("scope") === "me" && search.get("range") === "30d", "legacy Spend lost caller scope or dates");
  await shot(page, spec, "03-usage");
}
