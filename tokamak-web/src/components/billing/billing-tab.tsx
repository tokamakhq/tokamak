import { useEffect, useMemo, useState } from "react";
import { Loader2 } from "lucide-react";

import {
  createPaymentAdapterRegistry,
  isPaymentProvider,
  type PaymentAdapterRegistry,
} from "@/lib/payment-adapter";
import { useBillingAccountStore } from "@/stores/billing-account-store";
import { useBillingStore } from "@/stores/billing-store";
import {
  resolveActiveOrganization,
  useOrganizationStore,
} from "@/stores/organization-store";
import {
  PlatformPermissions,
  useOrgPermission,
  usePlatformRbacStore,
} from "@/stores/platform-rbac-store";
import { BillingBanner } from "./billing-banner";
import { BillingActions } from "./billing-actions";
import { DepositHistory } from "./deposit-history";
import {
  billingCopy,
  isPersonalOrganization,
} from "./billing-account-presenters";
import {
  checkoutLanding,
  explainRefusal,
  landingMessage,
  walletState,
} from "./billing-presenters";

// The id the refusal banners' "Add credit" remedy points at. A same-page anchor
// to a control this app owns, never the envelope's API path.
const ADD_CREDIT_ID = "add-credit";

/**
 * BillingTab is the org's money screen: the balance, the purchase flow, and the
 * purchases this browser started.
 *
 * SUPPORT-GRADE, NOT RICH (plan D1, r3 cut). No charts, no invoices. The bar it
 * has to clear is that a customer who has just been refused with a 402 can find
 * out why and fix it, and that a customer whose balance moved can find out what
 * moved it.
 *
 * EVERY READ IS SCOPED TO THE ACTIVE ORGANIZATION, and the screen renders
 * nothing at all until it knows which one that is. A balance is the most
 * misleading thing a UI can show for the wrong tenant.
 */
export function BillingTab() {
  const activeOrgId = useOrganizationStore((s) => s.activeOrganizationId);
  const billingGeneration = useBillingStore((s) => s.generation);
  const organizations = useOrganizationStore((s) => s.organizations);
  const organizationsLoaded = useOrganizationStore(
    (s) => s.organizationsLoaded,
  );
  // WHOSE money. A personal account is told about "your balance"; an
  // organization about "your organization's". An absent flag means organization.
  const copy = billingCopy(
    isPersonalOrganization(
      resolveActiveOrganization(organizations, activeOrgId),
    ),
  );
  const fetchOrganizations = useOrganizationStore((s) => s.fetchOrganizations);
  // A switch that FAILS leaves the page alive with reads that the store
  // refused. Subscribing to the flag gives those effects a dependency that
  // changes when it clears, so they run again instead of leaving a spinner
  // nothing will ever finish.
  const isSwitching = useOrganizationStore((s) => s.isSwitching);

  const orgId = useBillingStore((s) => s.orgId);
  const credits = useBillingStore((s) => s.credits);
  const creditsLoaded = useBillingStore((s) => s.creditsLoaded);
  // `lastError` is cleared when the next read STARTS, so it cannot answer "are
  // these figures current?" — for the whole duration of a retry it said yes
  // about a balance nobody had managed to re-read.
  const creditsFresh = useBillingStore((s) => s.creditsFresh);
  const lastError = useBillingStore((s) => s.lastError);
  const fetchCredits = useBillingStore((s) => s.fetchCredits);
  const depositsById = useBillingStore((s) => s.deposits);
  // The ACCOUNT'S history and this browser's own note of it, kept apart. Which
  // one is rendered is decided below, and the table says which it got.
  const depositOrder = useBillingStore((s) => s.depositOrder);
  const rememberedIds = useBillingStore((s) => s.rememberedDepositIds);
  const depositsListError = useBillingStore((s) => s.depositsListError);
  const depositsCursor = useBillingStore((s) => s.depositsCursor);
  const depositsPaging = useBillingStore((s) => s.depositsPaging);
  const depositsPagingError = useBillingStore((s) => s.depositsPagingError);
  const depositsLoading = useBillingStore((s) => s.depositsLoading);
  const depositsLoaded = useBillingStore((s) => s.depositsLoaded);
  const unreadableDepositIds = useBillingStore((s) => s.unreadableDepositIds);
  const loadDeposits = useBillingStore((s) => s.loadDeposits);
  const loadMoreDeposits = useBillingStore((s) => s.loadMoreDeposits);
  const adoptDeposit = useBillingStore((s) => s.adoptDeposit);

  // D2 / MP-11: how this deployment takes a card and which providers it has.
  // Deployment-wide, read once; each provider's adapter is loaded from the
  // client configuration the service published for it — never one baked into
  // this build — and the adapter a purchase drives is the one the deposit
  // RESPONSE names.
  const config = useBillingAccountStore((s) => s.config);
  const configLoaded = useBillingAccountStore((s) => s.configLoaded);
  const configError = useBillingAccountStore((s) => s.configError);
  const fetchConfig = useBillingAccountStore((s) => s.fetchConfig);
  const adapters = useMemo<PaymentAdapterRegistry>(
    () => createPaymentAdapterRegistry(config?.providers ?? {}),
    [config],
  );
  // Readiness and failure are recorded AGAINST the registry they belong to, so
  // a new config (a new registry) resets both without an effect having to.
  const [readyFor, setReadyFor] = useState<PaymentAdapterRegistry | null>(null);
  const [loadFailure, setLoadFailure] = useState<{
    registry: PaymentAdapterRegistry;
    message: string;
  } | null>(null);
  const adapterReady = readyFor === adapters;
  const noDefaultProvider =
    config?.card_entry === "elements" &&
    !isPaymentProvider(config.default_provider);
  const adapterError = noDefaultProvider
    ? "The billing service named no default payment provider."
    : loadFailure?.registry === adapters
      ? loadFailure.message
      : null;

  const loadPlatformAccess = usePlatformRbacStore((s) => s.loadPlatformAccess);
  // Non-null once the snapshot has answered, so "not yet loaded" is
  // distinguishable from "answered no" — the difference between a spinner and a
  // refusal.
  const rbacAnswered = usePlatformRbacStore((s) => s.lastCheckedAt !== null);
  // A LOAD THAT FAILED IS NOT AN ANSWER OF "NO". The snapshot store stamps
  // `lastCheckedAt` and clears the permission set on failure alike, so an
  // outage looked exactly like a denial — and told a customer who holds
  // `org.billing.view` that they do not.
  const rbacError = usePlatformRbacStore((s) => s.lastError);
  // A RETRY IN FLIGHT CLEARS THE ERROR while the permission set is still empty,
  // so the screen fell through to "You cannot view" for the duration of the
  // request — a denial asserted from a question nobody had answered yet.
  const rbacLoading = usePlatformRbacStore((s) => s.isLoading);
  const loadPlatformAccessForce = usePlatformRbacStore(
    (s) => s.loadPlatformAccess,
  );
  // SCOPED, and fail-closed until the snapshot lands. A grant held in another
  // organization must not light up the purchase button here.
  const canView = useOrgPermission(
    PlatformPermissions.OrgBillingView,
    activeOrgId,
  );
  const canManage = useOrgPermission(
    PlatformPermissions.OrgBillingManage,
    activeOrgId,
  );

  const [landing] = useState(() =>
    typeof window === "undefined"
      ? null
      : checkoutLanding(new URLSearchParams(window.location.search)),
  );
  // The `?setup=<id>` return leg: a card that needed a redirect to be saved.
  const [returnedFromSetup] = useState(() =>
    typeof window === "undefined"
      ? false
      : new URLSearchParams(window.location.search).has("setup"),
  );
  // DISMISSAL HIDES THE BANNER, IT DOES NOT CANCEL THE WORK. Clearing `landing`
  // instead tore down the effect mid-flight, abandoning the forced balance
  // refresh — so a customer who dismissed "Checking your payment" was left
  // looking at the balance from before their purchase.
  const [dismissed, setDismissed] = useState(false);
  const [paymentRefresh, setPaymentRefresh] = useState(0);

  // The adoption answer, TAGGED WITH THE QUESTION IT ANSWERS, and carrying
  // whether the balance beside it has been re-read yet. Storing a bare boolean
  // would need an effect to clear it on every organization change, and between
  // the change and that effect the previous org's answer would still be on
  // screen. Tagging makes a stale answer unreadable instead of racing to erase
  // it.
  const [adoption, setAdoption] = useState<{
    key: string;
    ok: boolean;
    /** The deposit AS THIS VISIT READ IT, never a row left over from a sweep. */
    deposit?: BillingDeposit;
    /** True once the forced credits refresh for this landing has finished. */
    settled: boolean;
    /** True only if that refresh actually produced a fresh balance. */
    balanceFresh: boolean;
  } | null>(null);
  const landingKey =
    activeOrgId !== null && landing?.depositId
      ? `${activeOrgId}|${billingGeneration}|${landing.depositId}`
      : null;
  const currentAdoption =
    adoption && landingKey && adoption.key === landingKey ? adoption : null;

  useEffect(() => {
    void fetchOrganizations();
    void loadPlatformAccess();
  }, [fetchOrganizations, loadPlatformAccess]);

  // Every read below waits for `canView`. Firing them without it manufactures a
  // 403 whose banner then explains a refusal the customer did not cause.
  useEffect(() => {
    if (activeOrgId === null || !canView || isSwitching) return;
    void fetchCredits(activeOrgId);
    void fetchConfig(activeOrgId);
  }, [activeOrgId, canView, isSwitching, fetchCredits, fetchConfig]);

  // The DEFAULT provider's adapter is preloaded for the Elements leg, from the
  // configuration the service published for it, so the form can mount the
  // moment a purchase is created there. Any OTHER provider a response names —
  // a saved card's, say — is loaded on demand by the form. In Checkout mode
  // nothing from any provider is loaded at all.
  useEffect(() => {
    if (
      config?.card_entry !== "elements" ||
      !isPaymentProvider(config.default_provider)
    )
      return;
    let cancelled = false;
    const registry = adapters;
    registry
      .get(config.default_provider)
      .then(() => {
        if (!cancelled) setReadyFor(registry);
      })
      .catch((err: unknown) => {
        if (!cancelled) {
          setLoadFailure({
            registry,
            message:
              err instanceof Error
                ? err.message
                : "The payment form could not be loaded.",
          });
        }
      });
    return () => {
      cancelled = true;
    };
  }, [adapters, config]);

  // The return leg from checkout. B3 redirects the browser back with
  // `?deposit=<id>` (success leg) or `?checkout=cancelled`. The id is a POINTER,
  // not a payment outcome: the outcome is read from the deposit itself, which is
  // scoped and cannot be forged by editing the address bar.
  //
  // IT IS ADOPTED, NOT ASSUMED. The id is untrusted — bookmarked, edited, or
  // simply left in the address bar while the user switched tenant — so it is
  // read under this organization's scope first and only written to this
  // organization's local record if that read succeeds.
  //
  // THE ORDER MATTERS. The deposit is read, THEN the balance is refreshed, so
  // "Credit added" is never shown beside the balance as it was before the
  // credit landed.
  useEffect(() => {
    const depositId = landing?.depositId;
    if (activeOrgId === null || !depositId || !canView || !landingKey) return;
    if (isSwitching) return;
    let cancelled = false;
    let timer: ReturnType<typeof setTimeout> | undefined;
    let attempts = 0;
    const refreshPayment = async () => {
      const adopted = await adoptDeposit(activeOrgId, depositId);
      if (cancelled) return;
      const fresh = await fetchCredits(activeOrgId, true);
      if (cancelled) return;
      // Publish the payment and the post-payment balance together. Polling never
      // confirms a provider payment; it only re-reads the authoritative result.
      setAdoption({
        key: landingKey,
        ok: Boolean(adopted),
        deposit: adopted ?? undefined,
        settled: true,
        balanceFresh: fresh,
      });
      if (
        adopted &&
        !adopted.needs_attention &&
        (adopted.status === "pending" ||
          adopted.status === "paid_pending_credit") &&
        ++attempts < 24
      ) {
        timer = setTimeout(() => {
          void refreshPayment();
        }, 5000);
      } else if (adopted) {
        await loadDeposits(activeOrgId, { force: true });
      }
    };
    void refreshPayment();
    return () => {
      cancelled = true;
      if (timer) clearTimeout(timer);
    };
  }, [
    activeOrgId,
    billingGeneration,
    canView,
    isSwitching,
    landing?.depositId,
    landingKey,
    adoptDeposit,
    fetchCredits,
    loadDeposits,
    paymentRefresh,
  ]);

  // THE ACCOUNT'S OWN LIST, once per organization. It single-flights itself in
  // the store, so this effect re-running is cheap; what it must not do is depend
  // on the rows it produces, which is how the old sweep re-ran on every arrival.
  //
  // The STORE'S `orgId` is a dependency and the active one is not enough: the
  // store refuses to work on a slice it has not adopted yet, so the first run
  // after a switch does nothing and something has to bring it back once the
  // slice catches up. The old sweep got that for free from the id array it
  // watched; this list has no such array.
  //
  // A DEPLOYMENT THAT SELLS NOTHING HAS NO LIST TO READ. With no payment
  // provider configured the billing service does not mount the purchase surface
  // at all, so `GET /v1/billing/deposits` answered 404 on every visit and the
  // table reported a failure that was really a configuration. The config read
  // (issued beside the balance) says which: the list waits for it, and is
  // skipped only on its positive answer. A config that is unread, unreadable or
  // too old to say leaves the list read as before, so a real outage still shows.
  const paymentsOff = configLoaded && configError == null && config?.takes_payments === false;
  useEffect(() => {
    if (activeOrgId === null || !canView || isSwitching) return;
    if (orgId !== null && orgId !== activeOrgId) return;
    if (!configLoaded || paymentsOff) return;
    void loadDeposits(activeOrgId);
  }, [activeOrgId, orgId, canView, isSwitching, loadDeposits, configLoaded, paymentsOff]);

  // The account's list is the history. This browser's local record is only what
  // is left when that read failed, and the two are never merged: appending local
  // ids under an authoritative answer would make every row ambiguous in order to
  // make a few rows visible, and a row a customer cannot attribute to either
  // source is a row they cannot reason about.
  const fromLocalRecord = depositsListError != null;
  const renderedIds = fromLocalRecord ? rememberedIds : depositOrder;
  const deposits = useMemo(
    () =>
      renderedIds
        .map((id) => depositsById[id])
        .filter((d): d is BillingDeposit => Boolean(d)),
    [renderedIds, depositsById],
  );
  // ONLY THE MARKS THAT ARE ABOUT THIS TABLE. An id nobody could read that is
  // not in the set being rendered says nothing about this list's completeness —
  // typically it is the checkout-return id belonging to another organization,
  // and counting it would announce a gap in a list that has none.
  const unreadableHere = useMemo(
    () => unreadableDepositIds.filter((id) => renderedIds.includes(id)),
    [unreadableDepositIds, renderedIds],
  );

  // NOTHING IS RENDERED FROM A STALE TENANT. Until the store's org matches the
  // active one, whatever it holds belongs to somebody else.
  const ready = activeOrgId !== null && orgId === activeOrgId;
  // THE FIGURES ARE ONLY CURRENT IF THE LAST READ SUCCEEDED. Keeping the
  // previous balance on a failed refresh is right — a stale figure beats none —
  // but every banner below it is written in the present tense ("billing is
  // active", "no credit available"), and none of those survive a read nobody
  // could make.
  const staleBalance = ready && credits !== null && !creditsFresh;
  const wallet = ready ? walletState(credits, staleBalance) : null;
  const readRefusal = ready ? explainRefusal(lastError) : null;
  // A PURCHASE THIS ORGANIZATION CANNOT READ GETS NO CLAIM ABOUT MONEY. It is
  // most likely another tenant's — the return URL was still in the address bar
  // when the user switched — and "Checking your payment" forever would be a
  // promise this screen cannot keep.
  const landingBanner = (() => {
    if (dismissed || !landing) return null;
    if (landing.kind === "cancelled") return landingMessage(landing, undefined);
    // Not answered yet, or answered but the balance beside it not yet re-read.
    if (!currentAdoption?.settled) return landingMessage(landing, undefined);
    // A LATER READ OUTRANKS THE ADOPTION. The history sweep can bring back a
    // refund or a chargeback — or succeed where the adoption failed — and the
    // store only accepts a snapshot that is genuinely newer.
    const landedId = landing.depositId;
    // A ROW WHOSE LAST READ FAILED IS NOT A FRESH ANSWER. Using it anyway let an
    // old `credited` snapshot keep saying "Credit added" about a purchase that
    // may since have been refunded or charged back.
    const landedStale = landedId
      ? unreadableDepositIds.includes(landedId)
      : false;
    const newest =
      landedId && !landedStale ? depositsById[landedId] : undefined;

    if (!currentAdoption.ok && !newest) {
      return {
        kind: "unknown" as const,
        tone: "warning" as const,
        title: "That purchase is not visible here",
        detail:
          "This organization has no purchase with that id, or it could not be " +
          "read. If you made it in another organization, switch to it to see " +
          "the outcome." +
          (currentAdoption.balanceFresh
            ? " The balance below is this organization's, freshly read."
            : " The balance below could not be refreshed just now either."),
      };
    }
    // THE NEWEST ACCEPTED SNAPSHOT, never the one this visit happened to read
    // first: the banner would otherwise keep saying "Credit added" beside a row
    // the list already shows as refunded.
    const message = landingMessage(landing, newest ?? currentAdoption.deposit);
    if (!message) return null;
    if (landedStale) {
      // The purchase could not be re-read just now. Its last known outcome is
      // still reported — it is the backend's own word — but nothing here calls
      // it current.
      return {
        ...message,
        tone: message.tone === "ok" ? ("warning" as const) : message.tone,
        detail:
          message.detail +
          " This purchase could not be re-read just now, so its state may have " +
          "changed since.",
      };
    }
    if (currentAdoption.balanceFresh) return message;
    // The purchase was read; the balance beside it could not be refreshed. The
    // outcome is still reported — it is the backend's own word — but nothing
    // here calls the figure below it current.
    return {
      ...message,
      tone: message.tone === "ok" ? ("warning" as const) : message.tone,
      detail:
        message.detail +
        " The balance below could not be refreshed just now, so it may not yet " +
        "include this purchase.",
    };
  })();

  if (
    !organizationsLoaded ||
    activeOrgId === null ||
    !rbacAnswered ||
    (!canView && rbacLoading)
  ) {
    return (
      <div className="flex justify-center py-8">
        <Loader2 className="h-6 w-6 animate-spin text-muted-foreground" />
      </div>
    );
  }

  // THE ROUTE GATES ITSELF. The nav item is hidden without `org.billing.view`,
  // but a link, a bookmark or a typed URL reaches this component regardless, and
  // a hidden tab is not an authorization decision. The gateway refuses the read
  // too — this says so in words instead of rendering a screen whose every figure
  // is an error.
  if (!canView && rbacError) {
    return (
      <BillingBanner
        tone="warning"
        title="Your permissions could not be checked"
        detail={
          "This screen could not confirm whether you may view billing for this " +
          `organization (${rbacError}). That is not the same as being refused — ` +
          "try again in a moment."
        }
      >
        <button
          type="button"
          onClick={() => void loadPlatformAccessForce(true)}
          className="text-xs underline underline-offset-2"
        >
          Try again
        </button>
      </BillingBanner>
    );
  }

  if (!canView) {
    return (
      <BillingBanner
        tone="blocked"
        title={copy.cannotViewTitle}
        detail={
          "Viewing credit and purchases needs the org.billing.view permission " +
          `in ${copy.thisOwner}. An organization owner or admin can grant it.`
        }
      />
    );
  }

  // A read that has not completed is LOADING, never "no wallet". Inferring
  // absence from a null balance told every customer with a slow connection —
  // and every customer whose read failed — that they had no wallet at all.
  if (!ready || !creditsLoaded) {
    return (
      <div className="flex justify-center py-8">
        <Loader2 className="h-6 w-6 animate-spin text-muted-foreground" />
      </div>
    );
  }

  return (
    <div className="space-y-6">
      {landingBanner && (
        <BillingBanner
          tone={landingBanner.tone}
          title={landingBanner.title}
          detail={landingBanner.detail}
        >
          <button
            type="button"
            onClick={() => setPaymentRefresh((n) => n + 1)}
            className="mr-4 text-xs underline underline-offset-2"
          >
            Refresh payment status
          </button>
          <button
            type="button"
            onClick={() => setDismissed(true)}
            className="text-xs underline underline-offset-2"
          >
            Dismiss
          </button>
        </BillingBanner>
      )}

      {/*
        A FAILED READ IS NOT AN EMPTY WALLET. A billing refusal is rendered with
        its own code and its remedy; anything else — a transport failure, an
        unparseable body — gets a plain read-failure banner rather than being
        silently reported as "no wallet". The balance card below still shows the
        last figures we had, because a stale balance is more useful than none.
      */}
      {readRefusal ? (
        <BillingBanner
          tone={readRefusal.retryable ? "warning" : "blocked"}
          title={readRefusal.title}
          detail={readRefusal.detail}
        >
          {/*
            THE REMEDY IS A CONTROL ON THIS PAGE, not the pointer's URL. The
            envelope points at `/v1/billing/deposits`, which is POST-only — an
            anchor to it sent the browser on a GET to an endpoint that does not
            answer one, on this app's own origin, labelled "Add credit". What
            the pointer tells us is WHICH remedy applies; the control is ours.
          */}
          {readRefusal.action === "top_up" && (
            <a
              className="text-xs underline underline-offset-2"
              href={`#${ADD_CREDIT_ID}`}
            >
              {readRefusal.actionLabel}
            </a>
          )}
        </BillingBanner>
      ) : (
        lastError != null && (
          <BillingBanner
            tone="warning"
            title="Could not read your balance"
            detail={
              lastError instanceof Error
                ? lastError.message
                : "The billing service could not be reached. The figures below may be out of date."
            }
          >
            {/*
              A REMEDY ON THE ONE BRANCH THAT HAD NONE. The refusal branch above
              offers its own control, but a plain read failure left the customer
              looking at stale figures with nothing to do about it — and this is
              the branch a transient outage lands on, which is exactly the case a
              retry fixes. Reloading the page also works; not having to discover
              that is the point.
            */}
            <button
              type="button"
              className="text-xs underline underline-offset-2"
              onClick={() => {
                if (orgId) {
                  void fetchCredits(orgId, true);
                }
              }}
            >
              Try again
            </button>
          </BillingBanner>
        )
      )}

      {wallet && wallet.kind !== "ok" && (
        <BillingBanner
          tone={wallet.tone}
          title={wallet.title}
          detail={wallet.detail}
        />
      )}

      {/*
        A CONFIG THAT COULD NOT BE READ IS SAID, not defaulted. The purchase
        flow still works — which leg to run is decided by the deposit RESPONSE —
        but saved cards and auto top-up need the config and are not shown.
      */}
      {configLoaded && configError != null && (
        <BillingBanner
          tone="warning"
          title="Card settings could not be read"
          detail={
            (configError instanceof Error
              ? configError.message
              : "The billing service could not be reached.") +
            " Purchases still work; saved cards and auto top-up are hidden until it can be read."
          }
        >
          <button
            type="button"
            className="text-xs underline underline-offset-2"
            onClick={() => void fetchConfig(activeOrgId, true)}
          >
            Try again
          </button>
        </BillingBanner>
      )}
      {adapterError && (
        <BillingBanner
          tone="warning"
          title="The payment form could not be loaded"
          detail={`${adapterError} Reload the page to try again.`}
        />
      )}

      <BillingActions
        key={`actions:${activeOrgId}:${billingGeneration}`}
        orgId={activeOrgId}
        credits={credits}
        stale={staleBalance}
        active={wallet?.kind === "ok"}
        canManage={canManage}
        elements={config?.card_entry === "elements"}
        adapters={adapters}
        adapterReady={adapterReady}
        returnedFromSetup={returnedFromSetup}
        copy={copy}
      />

      {paymentsOff ? (
        <section className="space-y-1" data-testid="billing-history-not-offered">
          <h3 className="text-lg font-medium">Recent payments</h3>
          <p className="text-sm text-muted-foreground">
            Card payments are not enabled on this deployment, so there is no
            purchase history to show.
          </p>
        </section>
      ) : (
      <DepositHistory
        key={`history:${activeOrgId}:${billingGeneration}`}
        orgId={activeOrgId}
        deposits={deposits}
        isLoading={depositsLoading || !depositsLoaded}
        listError={depositsListError}
        fromLocalRecord={fromLocalRecord}
        unreadableIds={unreadableHere}
        // PAGING IS OFFERED ONLY OVER THE ACCOUNT'S LIST. The local record has
        // no pages — it is a bounded set of ids this browser wrote down — so
        // offering "show earlier" over it would promise history it cannot fetch.
        hasMore={!fromLocalRecord && depositsCursor !== null}
        isLoadingMore={depositsPaging}
        loadMoreError={depositsPagingError}
        onLoadMore={() => void loadMoreDeposits(activeOrgId)}
        onRetry={() => void loadDeposits(activeOrgId, { force: true })}
        copy={copy}
      />
      )}
    </div>
  );
}
