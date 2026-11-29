import { useEffect, useState } from "react";
import { Button } from "@tokamak/ui";
import type { PaymentAdapterRegistry } from "@/lib/payment-adapter";
import { useBillingStore } from "@/stores/billing-store";
import { BalanceCard } from "./balance-card";
import { DepositForm } from "./deposit-form";
import { CardsCard } from "./cards-card";
import { AutoTopupCard } from "./auto-topup-card";
import { purchaseBounds } from "./billing-presenters";
import type { BillingCopy } from "./billing-account-presenters";

const AUTO_RETURN = "tokamak.billing.auto-topup-return";
function isReturning(orgId: number) {
  try {
    return (
      sessionStorage.getItem(AUTO_RETURN) === String(orgId) &&
      new URLSearchParams(location.search).has("setup")
    );
  } catch {
    return false;
  }
}

/** Remounted on account/identity generation changes; provider work stays in the stores. */
export function BillingActions({
  orgId,
  credits,
  stale,
  active,
  canManage,
  elements,
  adapters,
  adapterReady,
  returnedFromSetup,
  copy,
}: {
  orgId: number;
  credits: BillingCredits | null;
  stale: boolean;
  active: boolean;
  canManage: boolean;
  elements: boolean;
  adapters: PaymentAdapterRegistry;
  adapterReady: boolean;
  returnedFromSetup: boolean;
  copy: BillingCopy;
}) {
  const [purchaseOpen, setPurchaseOpen] = useState(false);
  const [cardsOpen, setCardsOpen] = useState(returnedFromSetup);
  const [autoOpen, setAutoOpen] = useState(false);
  const [resumeAuto, setResumeAuto] = useState(() => isReturning(orgId));
  const pending = useBillingStore((s) => s.pendingPurchase);
  const unverified = useBillingStore((s) => s.unverifiedPurchase);

  useEffect(() => {
    function openAnchor() {
      if (location.hash === "#add-credit") setPurchaseOpen(true);
      if (location.hash === "#saved-cards") setCardsOpen(true);
      if (["#add-credit", "#saved-cards"].includes(location.hash)) {
        // Consume the entry action so switching accounts cannot reopen its form.
        history.replaceState(
          history.state,
          "",
          location.pathname + location.search,
        );
      }
    }
    openAnchor();
    window.addEventListener("hashchange", openAnchor);
    // Repeated clicks on the same anchor do not fire hashchange.
    function onAnchor(event: MouseEvent) {
      const target =
        event.target instanceof Element
          ? event.target.closest('a[href="#add-credit"],a[href="#saved-cards"]')
          : null;
      if (target?.getAttribute("href") === "#add-credit") setPurchaseOpen(true);
      if (target?.getAttribute("href") === "#saved-cards") setCardsOpen(true);
    }
    document.addEventListener("click", onAnchor);
    return () => {
      window.removeEventListener("hashchange", openAnchor);
      document.removeEventListener("click", onAnchor);
    };
  }, []);

  function manageCards() {
    setAutoOpen(false);
    setCardsOpen(true);
    setResumeAuto(true);
    try {
      sessionStorage.setItem(AUTO_RETURN, String(orgId));
    } catch {
      /* Inline return still works. */
    }
  }
  const purchaseButton = (
    <Button id="add-credit" onClick={() => setPurchaseOpen(true)}>
      {pending ? "Resume purchase" : "Add credit"}
    </Button>
  );
  return (
    <div className="space-y-4">
      {credits ? (
        <BalanceCard
          credits={credits}
          stale={stale}
          active={active}
          action={canManage ? purchaseButton : undefined}
        />
      ) : (
        canManage && purchaseButton
      )}
      {(pending || unverified) && (
        <div role="status" className="rounded-lg border p-3 text-sm">
          {unverified
            ? "A purchase needs its account verified before you buy again."
            : "You have an unfinished purchase. Resume it to check its status before buying again."}
          <Button variant="link" onClick={() => setPurchaseOpen(true)}>
            Review purchase status
          </Button>
        </div>
      )}
      {!canManage && (
        <p className="text-xs text-muted-foreground">
          You can view billing. An organization owner or billing administrator
          can add credit and manage payment settings.
        </p>
      )}
      <DepositForm
        orgId={orgId}
        disabled={!canManage}
        disabledReason="You do not have permission to buy credit for this account."
        adapters={adapters}
        adapterReady={adapterReady}
        open={purchaseOpen}
        onOpenChange={setPurchaseOpen}
        description={copy.addCreditHint}
      />
      {elements && (
        <>
          <CardsCard
            orgId={orgId}
            canManage={canManage}
            adapters={adapters}
            adapterReady={adapterReady}
            returnedFromSetup={returnedFromSetup}
            expanded={cardsOpen}
            onExpandedChange={setCardsOpen}
          />
          {resumeAuto && (
            <div className="flex flex-wrap items-center justify-between gap-3 rounded-lg border p-3 text-sm">
              <span>
                Choose a default card, then continue auto top-up setup.
              </span>
              <Button
                variant="outline"
                onClick={() => {
                  setCardsOpen(false);
                  setAutoOpen(true);
                  setResumeAuto(false);
                  try {
                    sessionStorage.removeItem(AUTO_RETURN);
                  } catch {
                    /* Optional navigation hint. */
                  }
                }}
              >
                Continue auto top-up
              </Button>
            </div>
          )}
          <AutoTopupCard
            orgId={orgId}
            canManage={canManage}
            bounds={purchaseBounds(credits)}
            currency={credits?.currency}
            open={autoOpen}
            onOpenChange={setAutoOpen}
            onManageCards={manageCards}
          />
        </>
      )}
    </div>
  );
}
