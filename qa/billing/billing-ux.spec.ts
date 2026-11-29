import { expect, test, type Page } from "@playwright/test";

const quote = {
  currency: "USD",
  fee_schedule_id: "sample",
  principal: "25",
  fee: "1.38",
  tax: "0",
  gross: "26.38",
  principal_minor: 2500,
  fee_minor: 138,
  tax_minor: 0,
  gross_minor: 2638,
};
const sampleCard = {
  payment_method_id: "card-sample",
  provider: "stripe",
  provider_payment_method_id: "pm_sample",
  stripe_payment_method_id: "pm_sample",
  brand: "visa",
  last4: "4242",
  exp_month: 12,
  exp_year: 2035,
  is_default: true,
  attached_at: "2026-09-01T00:00:00Z",
};
async function fixture(
  page: Page,
  options: {
    card?: boolean;
    manage?: boolean;
    view?: boolean;
    checkout?: boolean;
    enabled?: boolean;
    noPricing?: boolean;
    historyError?: boolean;
    personal?: boolean;
    provider?: string;
  } = {},
) {
  const state = {
    org: 42,
    purchases: [] as Record<string, unknown>[],
    updates: [] as Record<string, unknown>[],
    quoteCalls: 0,
    cards: options.card ? [sampleCard] : [],
    rule: {
      enabled: options.enabled ?? false,
      threshold: options.enabled ? "10" : "0",
      amount: options.enabled ? "25" : "0",
      failures: 0,
      disabled_reason: "",
    },
    historyError: options.historyError ?? false,
    quoteGate: null as Promise<void> | null,
    errors: [] as string[],
  };
  page.on("pageerror", (error) => state.errors.push(error.message));
  await page.addInitScript(() => {
    localStorage.setItem(
      "auth-storage",
      JSON.stringify({
        state: {
          user: {
            id: "7",
            name: "Sample Owner",
            email: "owner@example.invalid",
            pro: false,
          },
          isAuthenticated: true,
          accessToken: "synthetic-session",
          refreshToken: null,
        },
        version: 0,
      }),
    );
  });
  await page.route("**/*", async (route) => {
    const url = new URL(route.request().url());
    if (url.origin !== "http://127.0.0.1:3137") return route.abort();
    if (
      !url.pathname.startsWith("/v1/") &&
      !url.pathname.startsWith("/auth/") &&
      !url.pathname.startsWith("/fake-")
    )
      return route.continue();
    const send = (body: unknown, status = 200, org = state.org) =>
      route.fulfill({
        status,
        contentType: "application/json",
        headers: { "X-Tokamak-Organization-Id": String(org) },
        body: JSON.stringify(body),
      });
    if (url.pathname === "/auth/me")
      return send({
        id: "7",
        name: "Sample Owner",
        email: "owner@example.invalid",
        enabled: true,
        roles: [],
      });
    if (url.pathname === "/v1/auth-config") return send({ auth_mode: "oauth" });
    if (url.pathname === "/v1/me/organizations")
      return send({
        data: [
          {
            id: 42,
            public_id: "atlas",
            name: "Sample Atlas",
            active: state.org === 42,
            role: "owner",
            is_personal: options.personal ?? false,
          },
          {
            id: 43,
            public_id: "borealis",
            name: "Sample Borealis",
            active: state.org === 43,
            role: "owner",
          },
        ],
      });
    if (url.pathname === "/v1/me/active-organization") {
      state.org = route.request().postDataJSON().organization_id;
      return send({ data: { organization_id: state.org } });
    }
    if (url.pathname === "/v1/me/permissions")
      return send({
        data: {
          assignments: [],
          permissions: Object.fromEntries(
            [42, 43].map((org) => [
              `org:${org}`,
              {
                "org.billing.view": options.view !== false,
                "org.billing.manage": options.manage !== false,
                "org.usage_limits.manage": true,
              },
            ]),
          ),
        },
      });
    if (url.pathname === "/v1/billing/config")
      return send({
        card_entry: options.checkout ? "checkout" : "elements",
        currency: "USD",
        receipt_mode: "stripe",
        default_provider: options.provider ?? "stripe",
        providers: {
          stripe: { publishable_key: "pk_test_sample" },
          airwallex: { env: "demo" },
        },
        publishable_key: "pk_test_sample",
      });
    if (url.pathname === "/v1/billing/credits")
      return send({
        currency: "USD",
        available: state.org === 42 ? "24.681234" : "75",
        ledger_balance: "24.681234",
        reserved: "0",
        outstanding_debt: "0",
        purchased_principal: "25",
        lifetime_settled_spend: "0.318766",
        version: 1,
        as_of: "2026-09-09T00:00:00Z",
        activation_state: "ENFORCED",
        frozen: false,
        ...(options.noPricing
          ? {}
          : {
              purchase: {
                fee_schedule_id: "sample",
                fee_schedule_version: 1,
                currency: "USD",
                min_amount: "5",
                max_amount: "25000",
                min_fee: "0.80",
                min_amount_minor: 500,
                max_amount_minor: 2500000,
                min_fee_minor: 80,
                minor_unit_scale: 2,
                fee_rate_numerator: 55000,
                fee_rate_denominator: 1000000,
                rounding_mode: "half_up",
                collects_tax: false,
              },
            }),
      });
    if (url.pathname === "/v1/billing/payment-methods")
      return send({ payment_methods: state.cards });
    if (url.pathname.endsWith("/default")) {
      state.cards = state.cards.map((card) => ({ ...card, is_default: true }));
      return send({});
    }
    if (url.pathname === "/v1/billing/auto-topup") {
      if (route.request().method() === "PUT") {
        const update = route.request().postDataJSON();
        state.updates.push(update);
        state.rule = { ...state.rule, ...update };
      }
      return send(state.rule);
    }
    if (url.pathname === "/v1/billing/deposit-quote") {
      const org = state.org;
      state.quoteCalls++;
      if (state.quoteGate) await state.quoteGate;
      return send(
        {
          quote,
          review_id: "sample-review",
          replayed: state.purchases.length > 0,
        },
        200,
        org,
      );
    }
    if (
      url.pathname === "/v1/billing/deposits" &&
      route.request().method() === "POST"
    ) {
      state.purchases.push(route.request().postDataJSON());
      return send({
        deposit_id: "deposit-open",
        provider: options.provider ?? "stripe",
        client_secret: "pi_sample_secret_sample",
        payment_intent_id: "pi_sample",
        quote,
      });
    }
    if (url.pathname === "/v1/billing/deposits") {
      if (state.historyError)
        return send({ message: "History temporarily unavailable" }, 503);
      return send({
        deposits: Array.from({ length: 7 }, (_, i) => ({
          deposit_id: `deposit-${i}`,
          status: i === 6 ? "pending" : "credited",
          payment_status: i === 6 ? "PROCESSING" : "SUCCEEDED",
          needs_attention: i === 6,
          credited_principal: i === 6 ? "0" : "25",
          ...(i === 6 ? {} : { credited_at: "2026-09-01T00:00:00Z" }),
          debt_repaid_amount: "0",
          refunded_total: "0",
          reversed_total: "0",
          reversal_compensated_total: "0",
          reversible_exposure: "0",
          quote,
          livemode: false,
          created_at: `2026-09-0${7 - i}T00:00:00Z`,
          updated_at: "2026-09-09T00:00:00Z",
        })),
        page_size: 20,
      });
    }
    return send({ data: [], items: [], permissions: {} });
  });
  return state;
}

test("overview: one exact balance, optional setup, recent history and useful details", async ({
  page,
}) => {
  const state = await fixture(page);
  await page.setViewportSize({ width: 1366, height: 768 });
  await page.goto("/settings/billing");
  await expect(
    page.getByText("$24.681234", { exact: true }).filter({ visible: true }),
  ).toHaveCount(1);
  await expect(page.getByTestId("deposit-form")).not.toBeVisible();
  await expect(page.getByTestId("auto-topup-threshold")).not.toBeVisible();
  await expect(
    page.getByRole("heading", { name: "Recent payments" }),
  ).toBeInViewport();
  await expect(page.getByTestId("deposit-row")).toHaveCount(5);
  await expect(page.getByTestId("deposit-row").first()).toContainText(
    "Payment",
  );
  await expect(page.getByTestId("deposit-row").first()).not.toContainText(
    "Quoted total",
  );
  await page.screenshot({
    path: "test-results/billing-overview-desktop.png",
    fullPage: true,
  });
  await expect(
    page.getByText("An earlier payment needs attention.", { exact: false }),
  ).toBeVisible();
  await page.getByRole("button", { name: "View all payments" }).click();
  await expect(page.getByTestId("deposit-row")).toHaveCount(7);
  await expect(
    page.getByText("Quoted total", { exact: true }).filter({ visible: true }),
  ).toBeVisible();
  await page.getByText("Purchase details", { exact: true }).first().click();
  await expect(
    page.getByText("Processing fee", { exact: true }).filter({ visible: true }),
  ).toBeVisible();
  expect(state.purchases).toHaveLength(0);
  expect(state.errors).toEqual([]);
});

test("purchase review survives close/reopen and recovers the same provider intent", async ({
  page,
}) => {
  const state = await fixture(page);
  await page.goto("/settings/billing#add-credit");
  await page.getByTestId("deposit-submit").click();
  await expect(page.getByTestId("purchase-quote-review")).toContainText(
    "$26.38",
  );
  expect(state.purchases).toHaveLength(0);
  await page.keyboard.press("Escape");
  await expect(
    page.getByRole("button", { name: "Add credit", exact: true }),
  ).toBeFocused();
  await page.getByRole("button", { name: "Add credit", exact: true }).click();
  await page.getByTestId("deposit-submit").click();
  await expect(page.getByTestId("deposit-pay-step")).toBeVisible();
  await page.keyboard.press("Escape");
  await page
    .getByRole("button", { name: "Resume purchase", exact: true })
    .click();
  await expect(page.getByTestId("deposit-pay-step")).toBeVisible();
  expect(state.purchases).toHaveLength(1);
  expect(state.errors).toEqual([]);
});

test("auto top-up: no-card guidance, default-card return, explicit review and enable", async ({
  page,
}) => {
  const state = await fixture(page);
  await page.goto("/settings/billing");
  await page.getByRole("button", { name: "Set up", exact: true }).click();
  await expect(page.getByTestId("auto-topup-threshold")).not.toBeVisible();
  await page
    .getByRole("button", { name: "Choose a card", exact: true })
    .click();
  await expect(page.getByTestId("cards-list")).toBeVisible();
  state.cards = [sampleCard];
  // Provider-return route re-reads cards and resumes only this account's setup.
  await page.goto("/settings/billing?setup=sample-setup");
  await page.getByRole("button", { name: "Continue auto top-up" }).click();
  await page.getByTestId("auto-topup-threshold").fill("10");
  await page.getByTestId("auto-topup-amount").fill("25");
  await page.getByRole("button", { name: "Review auto top-up" }).click();
  await expect(page.getByTestId("auto-topup-review")).toContainText("$26.38");
  expect(state.updates).toHaveLength(0);
  await page.getByRole("button", { name: "Enable auto top-up" }).click();
  await expect(page.getByTestId("auto-topup")).toContainText("On");
  expect(state.updates).toEqual([
    { enabled: true, threshold: "10", amount: "25" },
  ]);
});

test("disable remains available when current pricing cannot validate the rule", async ({
  page,
}) => {
  const state = await fixture(page, { enabled: true, noPricing: true });
  await page.goto("/settings/billing");
  await page.getByTestId("auto-topup-disable").click();
  await expect(
    page.getByRole("button", { name: "Set up", exact: true }),
  ).toBeVisible();
  expect(state.updates).toEqual([
    { enabled: false, threshold: "", amount: "" },
  ]);
});

test("view-only billing and denied access do not offer financial mutations", async ({
  page,
}) => {
  const state = await fixture(page, { manage: false });
  await page.goto("/settings/billing");
  await expect(
    page.getByText("$24.681234", { exact: true }).filter({ visible: true }),
  ).toBeVisible();
  await expect(
    page.getByRole("button", { name: "Add credit", exact: true }),
  ).toHaveCount(0);
  await expect(
    page.getByRole("button", { name: "Set up", exact: true }),
  ).toHaveCount(0);
  expect(state.updates).toHaveLength(0);
});

test("checkout hides unsupported card setup and history errors remain recoverable", async ({
  page,
}) => {
  const state = await fixture(page, {
    checkout: true,
    historyError: true,
    personal: true,
  });
  await page.goto("/settings/billing");
  await expect(
    page.getByText("Prepaid credit for your account.", { exact: false }),
  ).toBeVisible();
  await expect(page.getByRole("heading", { name: "Saved cards" })).toHaveCount(
    0,
  );
  await expect(page.getByTestId("auto-topup")).toHaveCount(0);
  await expect(
    page.getByText("No purchases yet", { exact: false }),
  ).toHaveCount(0);
  state.historyError = false;
  await page.getByRole("button", { name: "Try again", exact: true }).click();
  await expect(page.getByTestId("deposit-row")).toHaveCount(5);
});

for (const width of [320, 390])
  for (const colorScheme of ["light", "dark"] as const) {
    test(`billing and purchase sheet reflow at ${width}px in ${colorScheme}`, async ({
      page,
    }) => {
      await fixture(page, { card: true });
      await page.setViewportSize({ width, height: 844 });
      await page.emulateMedia({ colorScheme });
      await page.goto("/settings/billing");
      await page
        .getByRole("button", { name: "Add credit", exact: true })
        .click();
      await page.getByTestId("deposit-submit").click();
      await expect(page.getByTestId("purchase-quote-review")).toBeVisible();
      expect(
        await page
          .getByRole("dialog")
          .evaluate((element) => element.scrollWidth <= element.clientWidth),
      ).toBe(true);
      await page.screenshot({
        path: `test-results/billing/purchase-${width}-${colorScheme}.png`,
      });
      await page.keyboard.press("Escape");
      await expect(page.getByRole("dialog")).not.toBeVisible();
      expect(
        await page.evaluate(
          () => document.documentElement.scrollWidth <= innerWidth,
        ),
      ).toBe(true);
      await page.screenshot({
        path: `test-results/billing/overview-${width}-${colorScheme}.png`,
        fullPage: true,
      });
    });
  }

test("account changes during purchase review close the old dialog and discard its draft", async ({
  page,
}) => {
  const state = await fixture(page);
  await page.goto("/settings/billing#add-credit");
  await page.getByTestId("deposit-amount").fill("50");
  state.org = 43; // Another tab changed the server's active organization.
  await page.getByTestId("deposit-submit").click();
  await expect(page.getByRole("dialog")).not.toBeVisible();
  await expect(page.getByText("$75.00", { exact: true })).toBeVisible();
  await page.getByRole("button", { name: "Add credit", exact: true }).click();
  await expect(page.getByTestId("deposit-amount")).toHaveValue("25");
  await expect(page.getByTestId("purchase-quote-review")).not.toBeVisible();
  expect(state.purchases).toHaveLength(0);
});

test("no billing permission refuses access even through an add-credit bookmark", async ({
  page,
}) => {
  const state = await fixture(page, { view: false, manage: false });
  await page.goto("/settings/billing#add-credit");
  await expect(
    page.getByText("You cannot view this organization's billing"),
  ).toBeVisible();
  await expect(page.getByRole("dialog")).toHaveCount(0);
  await expect(page.getByText("$24.681234", { exact: true })).toHaveCount(0);
  expect(state.purchases).toHaveLength(0);
});

test("Airwallex response selects its card form and changed amounts invalidate review", async ({
  page,
}) => {
  const state = await fixture(page, { provider: "airwallex" });
  await page.goto("/settings/billing");
  await page.getByRole("button", { name: "Add credit", exact: true }).click();
  await page.getByTestId("deposit-submit").click();
  await expect(page.getByTestId("purchase-quote-review")).toBeVisible();
  await page.getByTestId("deposit-amount").fill("50");
  await expect(page.getByTestId("purchase-quote-review")).not.toBeVisible();
  await page.getByTestId("deposit-amount").fill("25");
  await page.getByTestId("deposit-submit").click();
  await expect(page.getByTestId("purchase-quote-review")).toBeVisible();
  await page.getByTestId("deposit-submit").click();
  await expect(page.getByTestId("deposit-pay-step")).toBeVisible();
  await expect(page.getByTestId("stub-card-form")).toHaveAttribute(
    "data-provider",
    "airwallex",
  );
  expect(state.purchases).toHaveLength(1);
});
