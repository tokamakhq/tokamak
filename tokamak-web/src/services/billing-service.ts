import { ApiError, fetchWithAuth } from "@/lib/api-client";
import { billingKnownDisabled } from "@/stores/deployment-store";

// The gateway-facing billing surface: the wallet read (plan §5 row B2) and the
// deposit flow (B3). Everything here goes through the gateway, which routes
// `/v1/billing/*` to the billing service and gates it on `org.billing.view`
// (reads) / `org.billing.manage` (writes).

declare const TOKAMAK_API_BASE_URL: string;
declare const TOKAMAK_CHECKOUT_ORIGINS: string;

const API = TOKAMAK_API_BASE_URL;
const BASE = `${API}v1/billing`;

/**
 * BillingUnavailableError: this deployment ships no billing service (Tokamak
 * Lite advertises `billing_enabled: false`), so no request was sent. It is a
 * deployment fact, not a customer credit refusal and not an outage.
 */
export class BillingUnavailableError extends Error {
  constructor() {
    super("Billing is not available on this deployment.");
    this.name = "BillingUnavailableError";
  }
}

/** Every billing request passes here first; the gateway would 404 anyway. */
function assertBillingAvailable(): void {
  if (billingKnownDisabled()) throw new BillingUnavailableError();
}

/**
 * BillingRefusalError carries the billing service's or core's refusal envelope
 * intact.
 *
 * The shared `fetchJsonWithAuth` reads `{code, error, message}` and throws an
 * `ApiError` with the message — which is right for every other surface and
 * wrong for this one. A billing refusal's actionable half lives in
 * `billing.code` and `billing.top_up_url`, and the billing service's own errors
 * nest the code under `error.code`. Both shapes are flattened here so a caller
 * gets ONE thing to switch on.
 *
 * The verbatim `message` is preserved rather than replaced with UI copy: C1
 * writes distinct, deliberately-worded text per refusal code, and rewriting it
 * here would mean two places disagreeing about what a customer is told.
 */
export class BillingRefusalError extends ApiError {
  billing?: BillingRefusalDetail;

  constructor(
    status: number,
    message: string,
    code: string,
    billing?: BillingRefusalDetail,
  ) {
    super(status, message, code);
    this.name = "BillingRefusalError";
    this.billing = billing;
  }
}

/**
 * ACTING_ORGANIZATION_HEADER is the gateway's assertion of WHOSE billing this
 * response is about (`contract.ActingOrganizationHeader`).
 *
 * It carries the NUMERIC organization id the gateway resolved and minted into
 * the delegation token — the same value, read after the platform-scope zeroing
 * and after the decision binding was verified, so it cannot disagree with the
 * token or with what Auth decided. The gateway strips it from the inbound
 * request and from every upstream response, so it is an assertion the gateway is
 * the only possible writer of.
 */
const ACTING_ORGANIZATION_HEADER = "X-Tokamak-Organization-Id";

/**
 * BillingScopeError: this response cannot be shown to the customer, because
 * this client cannot establish whose money it is about.
 *
 * The acting organization is server-side session state. This client asks for
 * "my billing" and the gateway decides whose — and another tab, or another
 * device, can change that answer between the moment this client decides to ask
 * and the moment the gateway answers. Before the header existed nothing on the
 * wire named the tenant a response belonged to, so this app could only narrow
 * that window (refuse to issue during a switch, re-confirm before a purchase)
 * and never close it.
 *
 * `status` and `bodyParsed` travel because a caller that MUTATES — the purchase
 * POST — has to tell three cases apart, and they are not the same at all:
 *
 *   * a definitive refusal (4xx), which proves nothing was created;
 *   * a 2xx whose body was unreadable, where a purchase was created for a
 *     tenant nobody here can name and this client does not even have its id;
 *   * a 5xx or a scope error over an indeterminate answer, which proves
 *     nothing either way.
 *
 * Only the first is safe to report and walk away from. Deciding that from the
 * error alone is impossible without these fields, and guessing it wrong means
 * either a wedged browser or an unattributed purchase nobody chases.
 */
export class BillingScopeError extends Error {
  /** The organization the caller BELIEVED it was acting as. */
  readonly expectedOrgId: number;
  /** The HTTP status the answer carried. */
  readonly status: number;
  /** False when the body could not be read as JSON at all. */
  readonly bodyParsed: boolean;
  /**
   * The parsed body, kept so a caller can still name what the wrong tenant's
   * answer was ABOUT — a deposit created for an organization the customer did
   * not choose is one the customer still has to be told the id of.
   */
  readonly body: unknown;

  constructor(
    message: string,
    expectedOrgId: number,
    status: number,
    bodyParsed: boolean,
    body: unknown,
  ) {
    super(message);
    this.name = "BillingScopeError";
    this.expectedOrgId = expectedOrgId;
    this.status = status;
    this.bodyParsed = bodyParsed;
    this.body = body;
  }
}

/**
 * BillingScopeMismatchError: the gateway named a tenant, and it is not ours.
 *
 * Both ids travel because the useful sentence is "you are looking at 7 and this
 * answer is about 12", not "something is wrong".
 */
export class BillingScopeMismatchError extends BillingScopeError {
  /** The organization the gateway says it actually scoped the request to. */
  readonly assertedOrgId: number;

  constructor(
    expectedOrgId: number,
    assertedOrgId: number,
    status: number,
    bodyParsed: boolean,
    body: unknown,
  ) {
    super(
      `This answer is about organization ${assertedOrgId}, not the ` +
        `organization ${expectedOrgId} this screen is showing. Most likely the ` +
        "active organization was changed in another tab. Nothing here is safe " +
        "to act on — reload and try again.",
      expectedOrgId,
      status,
      bodyParsed,
      body,
    );
    this.name = "BillingScopeMismatchError";
    this.assertedOrgId = assertedOrgId;
  }
}

/**
 * BillingScopeUnreadableError: the gateway named a tenant in a way this client
 * cannot read.
 *
 * IT IS NOT THE SAME AS SILENCE, and that distinction is the whole reason this
 * class exists. An ABSENT header means nobody told us — an older gateway, or a
 * deployment that does not expose it cross-origin — and this app has always
 * worked without being told. A header that is PRESENT and malformed means the
 * one channel that is supposed to carry this fact is malfunctioning, and
 * "malfunctioning" is not evidence that the answer is ours. Reading it as
 * silence would let the exact cross-tenant body the assertion exists to catch
 * through, on the strength of a value being unparseable.
 */
export class BillingScopeUnreadableError extends BillingScopeError {
  /** The value that arrived, verbatim, so an operator can see what to fix. */
  readonly rawValue: string;

  constructor(
    expectedOrgId: number,
    rawValue: string,
    status: number,
    bodyParsed: boolean,
    body: unknown,
  ) {
    super(
      "The billing service named the organization this answer belongs to in a " +
        "form this app cannot read, so it cannot confirm the answer is about " +
        "the organization on screen. Nothing here is safe to act on — reload, " +
        "and contact support if it persists.",
      expectedOrgId,
      status,
      bodyParsed,
      body,
    );
    this.name = "BillingScopeUnreadableError";
    this.rawValue = rawValue;
  }
}

/**
 * BillingScopeAssertion is what the gateway said about the tenant, if anything.
 *
 * `attributed` is the fact worth having: this response is PROVABLY about the
 * organization the caller named. It is not merely the absence of a mismatch —
 * see the fail-soft rule on `assertActingOrganization`.
 */
export interface BillingScopeAssertion {
  attributed: boolean;
  /** The organization the gateway named, when it named one. */
  assertedOrgId?: number;
}

/**
 * assertActingOrganization checks the gateway's tenant assertion. It is
 * deliberately asymmetric, and the axis is PRESENCE rather than validity:
 *
 *   ABSENT      → "unverified", and the call goes through.
 *   PRESENT     → it must parse and it must be ours, or nothing is returned.
 *
 * ON ABSENCE IT FAILS SOFT. That is what every gateway predating D2 sends, and
 * what a deployment sends whose CORS configuration does not expose the header to
 * this origin. Failing closed there would take the billing screen out for every
 * such deployment — including the org trying to find out why its requests are
 * being refused — in exchange for protection against a race the existing
 * narrowing (refuse during a switch, re-confirm before a purchase) already
 * covers as well as it ever did. An absent header leaves this app exactly where
 * D1 left it: with a NARROWED window, not a closed one, and no tenant guarantee.
 *
 * ON ANYTHING PRESENT IT FAILS CLOSED, disagreement and gibberish alike. A
 * response about another tenant is not a degraded answer to our question, it is
 * a confident answer to a different one — a balance, a purchase history or a
 * deposit belonging to org B painted onto a screen labelled org A is actionable
 * and wrong. And an unreadable value is not silence: silence means nobody told
 * us, where a malformed value means the channel that is supposed to tell us is
 * broken. Treating the second as the first would let the very cross-tenant body
 * this check exists to catch through, on the strength of the assertion being
 * corrupt — which is the one circumstance in which it is least trustworthy.
 */
function assertActingOrganization(
  response: Response,
  expectedOrgId: number,
  status: number,
  bodyParsed: boolean,
  body: unknown,
): BillingScopeAssertion {
  // `headers` is optional-chained because a test double and a synthetic
  // Response are both legitimate callers, and neither is a lie about a tenant:
  // a `Headers` that exists returns null for a header it does not carry, so
  // "no headers object at all" and "header not set" are the same answer.
  const raw = response.headers?.get?.(ACTING_ORGANIZATION_HEADER);
  if (typeof raw !== "string") return { attributed: false };

  const trimmed = raw.trim();
  const asserted = /^\d+$/.test(trimmed) ? Number(trimmed) : Number.NaN;
  // An id past 2^53 cannot be compared for equality after `Number`, so it is
  // unreadable rather than merely large — refusing is the only answer that does
  // not risk two different organizations comparing equal.
  if (!Number.isSafeInteger(asserted)) {
    throw new BillingScopeUnreadableError(
      expectedOrgId,
      raw,
      status,
      bodyParsed,
      body,
    );
  }
  if (asserted !== expectedOrgId) {
    throw new BillingScopeMismatchError(
      expectedOrgId,
      asserted,
      status,
      bodyParsed,
      body,
    );
  }
  return { attributed: true, assertedOrgId: asserted };
}

/**
 * request performs one billing call, verifies whose tenant it was about, and
 * normalizes both refusal envelopes.
 *
 * TWO SHAPES ARRIVE ON THIS SURFACE and neither is the shape `fetchJsonWithAuth`
 * parses:
 *
 *   core (C1):    {"error": "<code>", "message": "...", "billing": {...}}
 *   billing (B*): {"error": {"code": "...", "message": "...", ...}}
 *
 * Reading only one of them would degrade every differentiated 402/403/422 into
 * an opaque failure with no code to act on — which is the same accuracy failure
 * core's own client had to fix when it learned to read both.
 *
 * THE TENANT IS CHECKED BEFORE THE REFUSAL IS RAISED, on every response and not
 * only on the successful ones. A 402 answered for another organization is still
 * an answer to a question this client did not ask, and rendering it would tell a
 * funded customer they have no credit.
 */
async function request<T>(
  url: string,
  orgId: number,
  init?: RequestInit,
): Promise<{ body: T; scope: BillingScopeAssertion }> {
  assertBillingAvailable();
  const response = await fetchWithAuth(url, init ?? {});

  // The body is read ONCE, before any decision, because a stream can only be
  // consumed once and both the refusal path and the scope path need it.
  let body: unknown = null;
  // A BOOLEAN, not a truthiness test on the caught value. A promise may reject
  // with `undefined`, and `if (parseError)` would then quietly treat an
  // unreadable body as a readable one.
  let parseFailed = false;
  let parseError: unknown = null;
  if (response.status !== 204) {
    try {
      body = await response.json();
    } catch (err) {
      // A non-JSON body (a proxy error page, a truncated response) leaves the
      // status as the only fact, which is still worth reporting accurately.
      parseFailed = true;
      parseError = err;
    }
  }

  const scope = assertActingOrganization(
    response,
    orgId,
    response.status,
    !parseFailed,
    body,
  );
  if (!response.ok) throw refusalFrom(response.status, body);
  if (response.status === 204) return { body: undefined as T, scope };
  // A 2xx whose body is unreadable is a failure, not an empty answer: returning
  // null here would let a caller treat "the response was garbage" as "the wallet
  // has no figures".
  if (parseFailed) throw parseError;
  return { body: body as T, scope };
}

/** refusalFrom flattens whichever envelope arrived into one error. */
export function refusalFrom(status: number, body: unknown): BillingRefusalError {
  const generic = `Billing request failed (HTTP ${status})`;
  if (!body || typeof body !== "object") {
    return new BillingRefusalError(status, generic, "");
  }
  const raw = body as {
    error?: unknown;
    message?: string;
    billing?: BillingRefusalDetail;
  };

  // The billing service's nested form.
  if (raw.error && typeof raw.error === "object") {
    const nested = raw.error as {
      code?: string;
      message?: string;
      retryable?: boolean;
      retry_after_seconds?: number;
      balance_url?: string;
      top_up_url?: string;
    };
    return new BillingRefusalError(
      status,
      nested.message || nested.code || generic,
      nested.code ?? "",
      {
        code: nested.code ?? "",
        // THE SERVICE'S OWN WORD FIRST. A retry-after is the service saying
        // "this may succeed later", so it implies retryable — but an explicit
        // `retryable` is a statement rather than an inference, and wins.
        retryable:
          typeof nested.retryable === "boolean"
            ? nested.retryable
            : typeof nested.retry_after_seconds === "number",
        retry_after_seconds: nested.retry_after_seconds,
        // THE REMEDY TRAVELS WITH THE REFUSAL. Dropping these because the
        // envelope happened to nest them meant a 402 reached the customer
        // carrying the reason and not the one link that fixes it.
        balance_url: nested.balance_url,
        top_up_url: nested.top_up_url,
      },
    );
  }

  // Core's flat form, where `error` IS the code.
  const code =
    typeof raw.error === "string" ? raw.error : (raw.billing?.code ?? "");
  return new BillingRefusalError(
    status,
    raw.message || code || generic,
    code,
    raw.billing,
  );
}

/**
 * EVERY METHOD TAKES THE ORGANIZATION THE CALLER BELIEVES IT IS ACTING AS.
 *
 * It is not sent — there is no request parameter that could carry a payer, and
 * there must not be (PB-5: a caller-selectable payer is a spoof). It is the
 * CLAIM the gateway's answer is checked against. Making it a required parameter
 * rather than an option is the point: a billing call issued by code that cannot
 * say whose money it is about is a call nobody can verify.
 */
export const billingService = {
  /** GET /v1/billing/credits — the wallet, as of `as_of`. */
  getCredits: async (orgId: number): Promise<BillingCredits> =>
    (await request<BillingCredits>(`${BASE}/credits`, orgId)).body,

  /**
   * POST /v1/billing/deposits — start a purchase.
   *
   * The client operation key is minted by the CALLER and is mandatory. A
   * purchase endpoint without one cannot distinguish a retry from a second
   * purchase, so a network blip becomes a double charge; the backend refuses
   * the call rather than guessing, and this signature makes that unmissable.
   *
   * `onScope` is how the ATTRIBUTION reaches the caller. It is an observer
   * rather than a return value because the deposit response is the billing
   * service's own DTO and stays that: merging a client-side fact into it would
   * put a field on an object every other line of this app treats as "what the
   * backend said". The store needs it for one decision — whether a purchase it
   * could not otherwise place is nonetheless provably this organization's — and
   * a caller that does not pass it is simply left where D1 was.
   */
  getDepositQuote: async (orgId: number, amount: string, currency: string, clientOperationKey?: string): Promise<BillingQuoteReview> => {
    const query = new URLSearchParams({ amount, currency });
    if (clientOperationKey) query.set("client_operation_key", clientOperationKey);
    return (await request<BillingQuoteReview>(`${BASE}/deposit-quote?${query}`, orgId)).body;
  },

  createDeposit: async (
    orgId: number,
    payload: BillingDepositRequest,
    onScope?: (scope: BillingScopeAssertion) => void,
  ): Promise<BillingDepositCreated> => {
    const { body, scope } = await request<BillingDepositCreated>(
      `${BASE}/deposits`,
      orgId,
      {
        method: "POST",
        body: JSON.stringify(payload),
        // The key also travels as the header every Stripe-shaped SDK expects,
        // so an intermediary that retries on our behalf carries it too.
        headers: { "Idempotency-Key": payload.client_operation_key },
      },
    );
    onScope?.(scope);
    return body;
  },

  /** Authenticated, scoped HTML receipt; never send credentials to a supplied URL. */
  getReceipt: async (orgId: number, depositId: string): Promise<Blob> => {
    assertBillingAvailable();
    const response = await fetchWithAuth(`${BASE}/deposits/${encodeURIComponent(depositId)}/receipt`, { headers: { Accept: "text/html" } });
    assertActingOrganization(response, orgId, response.status, true, null);
    if (!response.ok) throw refusalFrom(response.status, await response.json().catch(() => null));
    if (!response.headers.get("Content-Type")?.includes("text/html")) throw new Error("The receipt response was not an HTML document.");
    return new Blob([await response.text()], { type: "text/html" });
  },

  /** GET /v1/billing/deposits/:id — the support-grade view of one purchase. */
  getDeposit: async (orgId: number, depositId: string): Promise<BillingDeposit> =>
    (
      await request<BillingDeposit>(
        `${BASE}/deposits/${encodeURIComponent(depositId)}`,
        orgId,
      )
    ).body,

  /**
   * GET /v1/billing/deposits — the ACCOUNT's purchase history, one page of it.
   *
   * This is the endpoint that makes a history a history. Until D2 the billing
   * service published a create and a by-id read and no list, so this screen
   * could only render the purchases THAT BROWSER had started, out of a local
   * record, and had to say so. A purchase made on a phone, by a colleague, or
   * before a cache clear was simply absent — and absent is what a customer
   * hunting a missing payment reads as "you never took my money".
   *
   * THE CURSOR IS WHOLE OR REFUSED — never quietly dropped. The service answers
   * 422 to half a keyset rather than interpreting it as "start again from the
   * newest", and this refuses it before the request for the same reason. An
   * earlier version silently omitted BOTH halves when only one arrived, which
   * produced exactly the silently-restarted page the contract exists to prevent:
   * the caller believes it is reading page four and is handed page one, so rows
   * repeat, and a repeated row in a payment history is indistinguishable from
   * the double charge somebody opened this screen to check for.
   */
  listDeposits: async (
    orgId: number,
    page?: { limit?: number; before?: string; beforeId?: string },
  ): Promise<BillingDepositPage> => {
    const query = new URLSearchParams();
    if (page?.limit !== undefined) query.set("limit", String(page.limit));

    const before = page?.before?.trim() ?? "";
    const beforeId = page?.beforeId?.trim() ?? "";
    if ((before === "") !== (beforeId === "")) {
      throw new Error(
        "A deposit-history cursor is `before` and `before_id` together. Asking " +
          "with half of one would silently restart from the newest purchase and " +
          "repeat rows already shown.",
      );
    }
    if (before !== "") {
      query.set("before", before);
      query.set("before_id", beforeId);
    }

    const encoded = query.toString();
    const suffix = encoded ? `?${encoded}` : "";
    const { body } = await request<unknown>(`${BASE}/deposits${suffix}`, orgId);
    return parseDepositPage(body);
  },

  // ── D2: card entry, saved cards, auto top-up ──────────────────────────────
  //
  // Every call below still takes the organization the caller believes it is
  // acting as, for the same reason the reads above do: a saved card or an auto
  // top-up rule painted onto the wrong tenant's screen is actionable and wrong.
  // The config read is the one exception in spirit — it is deployment-wide —
  // but it travels through the same `request` so the tenant check is applied
  // uniformly and a gateway that asserts a tenant on it is still believed.

  /** GET /v1/billing/config — how this deployment takes a card. */
  getConfig: async (orgId: number): Promise<BillingConfig> =>
    parseConfig((await request<unknown>(`${BASE}/config`, orgId)).body),

  /** GET /v1/billing/payment-methods — the saved cards. */
  listPaymentMethods: async (orgId: number): Promise<BillingPaymentMethod[]> =>
    parsePaymentMethods(
      (await request<unknown>(`${BASE}/payment-methods`, orgId)).body,
    ),

  /**
   * POST /v1/billing/payment-methods/setup-intents — start saving a card.
   *
   * The operation key is minted by the CALLER, exactly as for a purchase: a
   * retried "Add a card" must replay the same setup intent rather than leave
   * two open.
   */
  createSetupIntent: async (
    orgId: number,
    payload: BillingSetupIntentRequest,
  ): Promise<BillingSetupIntentCreated> =>
    (
      await request<BillingSetupIntentCreated>(
        `${BASE}/payment-methods/setup-intents`,
        orgId,
        {
          method: "POST",
          body: JSON.stringify(payload),
          headers: { "Idempotency-Key": payload.client_operation_key },
        },
      )
    ).body,

  /** PUT /v1/billing/payment-methods/:id/default */
  setDefaultPaymentMethod: async (
    orgId: number,
    paymentMethodId: string,
  ): Promise<void> => {
    await request<unknown>(
      `${BASE}/payment-methods/${encodeURIComponent(paymentMethodId)}/default`,
      orgId,
      { method: "PUT" },
    );
  },

  /**
   * DELETE /v1/billing/payment-methods/:id
   *
   * Answers 409 when auto top-up is on and this is the last card — the rule is
   * the service's, and the refusal travels back whole so the screen can say
   * which of the two to change.
   */
  removePaymentMethod: async (
    orgId: number,
    paymentMethodId: string,
  ): Promise<void> => {
    await request<unknown>(
      `${BASE}/payment-methods/${encodeURIComponent(paymentMethodId)}`,
      orgId,
      { method: "DELETE" },
    );
  },

  /** GET /v1/billing/auto-topup */
  getAutoTopup: async (orgId: number): Promise<BillingAutoTopup> =>
    parseAutoTopup((await request<unknown>(`${BASE}/auto-topup`, orgId)).body),

  /**
   * PUT /v1/billing/auto-topup
   *
   * Answers 422 when enabling without a default card. The amounts are decimal
   * strings on the wire, like every other amount here.
   */
  putAutoTopup: async (
    orgId: number,
    payload: BillingAutoTopupUpdate,
  ): Promise<BillingAutoTopup> =>
    parseAutoTopup(
      (
        await request<unknown>(`${BASE}/auto-topup`, orgId, {
          method: "PUT",
          body: JSON.stringify(payload),
        })
      ).body,
    ),
};

/**
 * parseConfig refuses a config it cannot act on.
 *
 * `card_entry` decides which purchase flow this screen runs, and defaulting an
 * unrecognised value to either would run a flow the deployment did not ask for
 * — Checkout against a service that will answer with a client secret, or the
 * Payment Element against one that will answer with a URL. Both fail late, at
 * the payment step. Refusing here fails early, with a banner.
 */
function parseConfig(body: unknown): BillingConfig {
  const malformed = (why: string) =>
    new Error(`The billing configuration could not be read (${why}).`);
  if (!body || typeof body !== "object") throw malformed("not an object");
  const raw = body as Partial<Record<keyof BillingConfig, unknown>>;
  if (raw.card_entry !== "elements" && raw.card_entry !== "checkout") {
    throw malformed("unknown card entry mode");
  }
  if (
    raw.receipt_mode !== "provider" &&
    raw.receipt_mode !== "stripe" &&
    raw.receipt_mode !== "tokamak" &&
    raw.receipt_mode !== "both"
  ) {
    throw malformed("unknown receipt mode");
  }
  const key = typeof raw.publishable_key === "string" ? raw.publishable_key : "";
  // The providers map (MP-11). A service that predates it published only the
  // Stripe key, so the map is synthesised from that; a service that publishes it
  // is believed as-is, including an empty map for a deployment selling nothing.
  const providers: Record<string, Record<string, unknown>> = {};
  if (raw.providers && typeof raw.providers === "object") {
    for (const [name, cfg] of Object.entries(raw.providers as Record<string, unknown>)) {
      if (cfg && typeof cfg === "object") providers[name] = cfg as Record<string, unknown>;
    }
  } else if (key.trim() !== "") {
    providers.stripe = { publishable_key: key };
  }
  const rawDefault = typeof raw.default_provider === "string" ? raw.default_provider : "";
  const publishesProviders = !!raw.providers && typeof raw.providers === "object";
  let defaultProvider: BillingConfig["default_provider"] = "";
  if (publishesProviders) {
    // A service that publishes the map also names its default (MP-5); one that
    // names none — or one absent from the map — is refused rather than guessed.
    if (Object.keys(providers).length > 0) {
      if (!(rawDefault === "stripe" || rawDefault === "airwallex") || !providers[rawDefault]) {
        throw malformed("no configured default payment provider");
      }
      defaultProvider = rawDefault;
    }
  } else if (providers.stripe) {
    // A service that predates the providers map has exactly one provider.
    defaultProvider = "stripe";
  }
  // A published Airwallex needs a usable environment whatever the card-entry
  // mode: its hosted checkout is launched by its SDK, which cannot start without
  // one, so this fails early rather than at the purchase.
  if (providers.airwallex && !(providers.airwallex.env === "demo" || providers.airwallex.env === "prod")) {
    throw malformed("no environment for the airwallex payment provider");
  }
  // Elements mode needs the DEFAULT provider's browser half: Stripe's publishable
  // key, or an Airwallex environment. Refusing here fails early, with a banner,
  // rather than at the payment step with a form that cannot mount.
  if (raw.card_entry === "elements" && defaultProvider !== "") {
    const cfg = providers[defaultProvider] ?? {};
    const ready =
      defaultProvider === "stripe"
        ? typeof cfg.publishable_key === "string" && cfg.publishable_key.trim() !== ""
        : cfg.env === "demo" || cfg.env === "prod";
    if (!ready) throw malformed(`no client configuration for the ${defaultProvider} card form`);
  }
  return {
    card_entry: raw.card_entry,
    publishable_key: key,
    currency: typeof raw.currency === "string" ? raw.currency : "",
    receipt_mode: raw.receipt_mode,
    default_provider: defaultProvider,
    providers,
    // Only a service that PUBLISHES the map can say it sells nothing: it does
    // so with an empty map, exactly when it mounted no deposit surface. A
    // service that predates the map says nothing either way.
    ...(publishesProviders ? { takes_payments: Object.keys(providers).length > 0 } : {}),
  };
}

/**
 * parsePaymentMethods refuses a list it cannot read, for the same reason
 * `parseDepositPage` does: an unreadable answer rendered as "no cards" invites
 * the customer to add one they already have.
 */
function parsePaymentMethods(body: unknown): BillingPaymentMethod[] {
  const malformed = (why: string) =>
    new Error(`The saved cards could not be read (${why}).`);
  if (!body || typeof body !== "object") throw malformed("not an object");
  const raw = (body as { payment_methods?: unknown }).payment_methods;
  if (!Array.isArray(raw)) throw malformed("no card array");
  for (const row of raw) {
    if (!row || typeof row !== "object") throw malformed("a row is not an object");
    const id = (row as { payment_method_id?: unknown }).payment_method_id;
    if (typeof id !== "string" || id === "") throw malformed("a card has no id");
  }
  return raw as BillingPaymentMethod[];
}

/**
 * parseAutoTopup refuses a rule whose amounts arrived as numbers.
 *
 * A JSON number is a double, so a threshold that arrived as one may already
 * have lost digits; stringifying it here would reconstruct plausible-looking
 * ones. The contract is decimal strings and a response that broke it does not
 * get to look as though it kept it.
 */
function parseAutoTopup(body: unknown): BillingAutoTopup {
  const malformed = (why: string) =>
    new Error(`The auto top-up rule could not be read (${why}).`);
  if (!body || typeof body !== "object") throw malformed("not an object");
  const raw = body as Partial<Record<keyof BillingAutoTopup, unknown>>;
  if (typeof raw.enabled !== "boolean") throw malformed("no enabled flag");
  if (typeof raw.threshold !== "string" || typeof raw.amount !== "string") {
    throw malformed("amounts are not decimal strings");
  }
  return body as BillingAutoTopup;
}

/**
 * parseDepositPage refuses a page it cannot trust instead of degrading it.
 *
 * THE EMPTY LIST IS THE DANGEROUS VALUE ON THIS SURFACE. Everything downstream
 * rests on being able to tell "this account has no purchases" from "nobody could
 * read them", and a shape-tolerant reader destroys that distinction silently: a
 * 2xx carrying `null`, `{}` or `{"deposits": null}` would become zero rows, and
 * zero rows presented as the account's own answer is the screen telling a
 * customer hunting a missing payment that it never happened.
 *
 * So a malformed page THROWS, which routes it to the same place a 503 goes — the
 * store's list-error state, the honest banner, and this browser's local record
 * as an explicitly-labelled fallback.
 *
 * The cursor is checked as a WHOLE for the same reason it is sent as one: a
 * `next` with one half missing would be carried into the following request and
 * refused there, or worse, dropped and turned into a repeat of page one.
 */
function parseDepositPage(body: unknown): BillingDepositPage {
  const malformed = (why: string) =>
    new Error(
      `The billing service's purchase list could not be read (${why}). This ` +
        "says nothing about whether the purchases exist.",
    );

  if (!body || typeof body !== "object") throw malformed("not an object");
  const raw = body as {
    deposits?: unknown;
    page_size?: unknown;
    next?: unknown;
  };
  if (!Array.isArray(raw.deposits)) throw malformed("no purchase array");
  for (const row of raw.deposits) {
    if (!row || typeof row !== "object") throw malformed("a row is not an object");
    const id = (row as { deposit_id?: unknown }).deposit_id;
    // A row with no id cannot be keyed, ordered against a newer snapshot, or
    // rendered — and skipping it would silently shorten the history.
    if (typeof id !== "string" || id === "") throw malformed("a row has no id");
  }

  // `page_size` is required by the contract, and a page missing it is not a
  // page — inventing a value here (an earlier draft defaulted to 0) let a bare
  // `{"deposits": []}` from something that was not the billing service at all
  // pass as an authoritative empty history.
  if (!Number.isInteger(raw.page_size) || (raw.page_size as number) <= 0) {
    throw malformed("no page size");
  }

  let next: BillingDepositCursor | undefined;
  if (raw.next !== undefined && raw.next !== null) {
    if (typeof raw.next !== "object") throw malformed("a malformed cursor");
    const cursor = raw.next as { before?: unknown; before_id?: unknown };
    // TRIMMED non-emptiness, because `listDeposits` trims before deciding
    // "both or neither": a whitespace-only half accepted here would be judged
    // absent there, and the follow-up request would silently restart from the
    // newest page — the exact repeat this validation exists to prevent.
    if (
      typeof cursor.before !== "string" ||
      cursor.before.trim() === "" ||
      typeof cursor.before_id !== "string" ||
      cursor.before_id.trim() === ""
    ) {
      throw malformed("half a cursor");
    }
    next = { before: cursor.before, before_id: cursor.before_id };
  }

  return {
    deposits: raw.deposits as BillingDeposit[],
    page_size: raw.page_size as number,
    next,
  };
}

/**
 * DEFAULT_CHECKOUT_ORIGINS are the hosted-page origins of the payment providers
 * this deployment may sell credit through, PER PROVIDER. Stripe's hosted
 * checkout lives on exactly one origin. Airwallex mints no URL — its hosted page
 * is launched by its own SDK from the intent id and client secret — so it has no
 * origin to allow here; the origins its hosted page may return from are plan
 * §10 Q3 and are deliberately EMPTY until answered (fail closed).
 *
 * `TOKAMAK_CHECKOUT_ORIGINS` overrides the union — a comma-separated list — so a
 * deployment that changes provider or region changes CONFIGURATION rather than
 * bypassing the check.
 */
export const DEFAULT_CHECKOUT_ORIGINS_BY_PROVIDER: Record<BillingPaymentProvider, readonly string[]> = {
  stripe: ["https://checkout.stripe.com"],
  airwallex: [],
};
const DEFAULT_CHECKOUT_ORIGINS = Object.values(DEFAULT_CHECKOUT_ORIGINS_BY_PROVIDER).flat();

/**
 * configuredCheckoutOrigins is the operator's allow-list, EXACTLY as configured
 * — and separately from the default, because the two are not interchangeable
 * for the `http:` rule below: a loopback origin has to be named explicitly to
 * be accepted, and the default names nothing.
 *
 * An entry is `origin` or `provider=origin`. A PREFIXED entry applies to that
 * provider only, so a dual-provider deployment can name both hosted origins
 * without letting a URL produced by one provider open on the other's origin
 * (MP-4). A bare entry applies to every provider EXCEPT Airwallex, whose
 * hosted-page origins are plan §10 Q3: they are admitted only when an operator
 * names them for Airwallex explicitly (`airwallex=https://…`). When the caller
 * does not know the producing provider (legacy call sites), every entry applies.
 */
function configuredCheckoutOrigins(configured: string, provider?: BillingPaymentProvider): string[] {
  const entries = configured
    .split(",")
    .map((s) => s.trim())
    .filter(Boolean)
    .map((entry) => {
      const eq = entry.indexOf("=");
      if (eq > 0 && isPaymentProviderName(entry.slice(0, eq))) {
        return { provider: entry.slice(0, eq) as BillingPaymentProvider, origin: entry.slice(eq + 1).trim() };
      }
      return { provider: undefined, origin: entry };
    })
    .filter((e) => e.origin.length > 0);
  if (!provider) return entries.map((e) => e.origin);
  return entries
    .filter((e) => e.provider === provider || (e.provider === undefined && provider !== "airwallex"))
    .map((e) => e.origin);
}

function isPaymentProviderName(s: string): s is BillingPaymentProvider {
  return s === "stripe" || s === "airwallex";
}

function allowedCheckoutOrigins(configured: string, provider?: BillingPaymentProvider): string[] {
  const list = configuredCheckoutOrigins(configured, provider);
  if (list.length > 0) return list;
  // Scoped to the provider that produced the URL when the caller knows it: an
  // Airwallex hand-back must not be admitted by Stripe's default origin.
  return provider ? [...DEFAULT_CHECKOUT_ORIGINS_BY_PROVIDER[provider]] : DEFAULT_CHECKOUT_ORIGINS;
}

/** The build's own allow-list, as `TOKAMAK_CHECKOUT_ORIGINS` set it. */
function buildCheckoutOrigins(): string {
  return typeof TOKAMAK_CHECKOUT_ORIGINS === "string" ? TOKAMAK_CHECKOUT_ORIGINS : "";
}

/**
 * isLoopbackHost is the ONLY hostname family `http:` is ever accepted for.
 *
 * It is a literal list rather than a "private network" heuristic: `localhost`
 * and the IPv4/IPv6 loopback addresses cannot leave the machine, so a payment
 * session sent to one is not in plaintext on any wire. A LAN address is, and a
 * DNS name that happens to resolve to loopback is a claim this app cannot check.
 */
function isLoopbackHost(hostname: string): boolean {
  const h = hostname.toLowerCase();
  return h === "localhost" || h === "127.0.0.1" || h === "[::1]" || h === "::1";
}

/**
 * checkoutRedirectTarget validates a checkout URL before the browser is sent to
 * it, and returns null when it must not be.
 *
 * This is a TOP-LEVEL NAVIGATION away from an authenticated origin, and "the
 * backend sent it" is a provenance argument rather than an invariant. Two
 * separate hazards:
 *
 *   - THE SCHEME. A `javascript:` URL would execute in this page; a `data:` URL
 *     would render attacker markup under a URL bar the customer has been taught
 *     to trust; `http:` would carry a payment session in plaintext.
 *   - THE ORIGIN. An unrestricted https target is still an OPEN REDIRECT: a
 *     compromised or misconfigured response could send a customer straight from
 *     the billing screen to a phishing payment page, wearing the credibility of
 *     the click that got them there.
 *
 * An earlier version checked only the scheme, on the reasoning that pinning the
 * host would turn a provider change into an outage. That has the trade backwards:
 * a provider change is a configuration edit somebody makes deliberately, and an
 * open redirect is one nobody notices. So the origin is checked against
 * configuration with the deployment's actual provider as the default.
 *
 * THE ONE `http:` EXCEPTION IS LOOPBACK, AND ONLY WHEN NAMED. A dev or CI stack
 * runs the fake payment provider on `http://localhost:12111`, and refusing it
 * outright would leave the whole browser leg of the purchase flow untestable.
 * The exception is narrow on purpose: the host must be loopback (so the session
 * never crosses a wire), AND the origin must appear verbatim in
 * `TOKAMAK_CHECKOUT_ORIGINS` (so nothing is admitted by default — a production
 * build, whose list is empty or names the real provider, still refuses every
 * `http:` target exactly as before). A non-loopback `http:` origin is refused
 * even when allow-listed: an operator can widen the list, but cannot use it to
 * send a payment session in plaintext.
 *
 * `configured` is a parameter so a test can exercise the rule under each
 * allow-list; callers leave it to default to the build's own.
 */
export function checkoutRedirectTarget(
  raw: string | undefined,
  configured: string = buildCheckoutOrigins(),
  provider?: BillingPaymentProvider,
): string | null {
  if (!raw) return null;
  let parsed: URL;
  try {
    parsed = new URL(raw);
  } catch {
    return null;
  }
  if (parsed.protocol === "http:") {
    if (!isLoopbackHost(parsed.hostname)) return null;
    // EXPLICITLY present — the default list is not consulted for `http:`.
    if (!configuredCheckoutOrigins(configured, provider).includes(parsed.origin)) return null;
    return parsed.toString();
  }
  if (parsed.protocol !== "https:") return null;
  if (!allowedCheckoutOrigins(configured, provider).includes(parsed.origin)) return null;
  return parsed.toString();
}

/**
 * canonicalAmount is the ONE spelling of a purchase amount.
 *
 * `25`, `25.0` and `25.00` are the same purchase, and treating them as different
 * intents is how a retry through a preset button becomes a second charge: the
 * idempotency key is keyed on the intent, so a different spelling mints a
 * different key and the backend sees a new purchase rather than a replay.
 *
 * It is string surgery, never a parse: the value goes to the wire as a decimal
 * string precisely so nothing rounds it.
 */
export function canonicalAmount(raw: string): string {
  const trimmed = raw.trim();
  if (!/^\d+(\.\d+)?$/.test(trimmed)) return trimmed;
  const [intPart, fracPart = ""] = trimmed.split(".");
  const frac = fracPart.replace(/0+$/, "");
  const int = intPart.replace(/^0+(?=\d)/, "");
  return frac ? `${int}.${frac}` : int;
}

/**
 * newClientOperationKey mints the idempotency key for one purchase attempt.
 *
 * IT IS MINTED ONCE PER INTENT, not once per request. The caller holds it
 * across retries — that is the entire mechanism: the same key replays the same
 * purchase, a new key starts a second one. Minting it inside `createDeposit`
 * would produce a fresh key on every retry and defeat the protection the
 * mandatory field exists to provide.
 *
 * `crypto.randomUUID` is available in every browser this app supports; the
 * fallback exists for the node test environment and for an insecure origin,
 * where `crypto.randomUUID` is undefined.
 */
export function newClientOperationKey(): string {
  const c = globalThis.crypto;
  if (c && typeof c.randomUUID === "function") return c.randomUUID();
  // Not cryptographically strong, and it does not need to be: the key's job is
  // uniqueness within one org's purchase history, not unguessability. It is
  // never a credential.
  return `op-${Date.now().toString(36)}-${Math.random().toString(36).slice(2, 12)}`;
}
