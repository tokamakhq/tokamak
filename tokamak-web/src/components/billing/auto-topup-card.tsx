import { useEffect, useState } from "react";
import { Button } from "@tokamak/ui";
import { useBillingAccountStore } from "@/stores/billing-account-store";
import { BillingBanner } from "./billing-banner";
import { BillingDialog } from "./billing-dialog";
import {
  autoTopupState,
  cardLabel,
  editableAmount,
  estimateGross,
  explainAutoTopupRefusal,
  validateAutoTopup,
  autoTopupUpdate,
  type AutoTopupAction,
} from "./billing-account-presenters";
import {
  currencySymbol,
  explainRefusal,
  formatAmount,
  type PurchaseBounds,
} from "./billing-presenters";

interface AutoTopupCardProps {
  orgId: number;
  canManage: boolean;
  bounds: PurchaseBounds | null;
  currency: string | null | undefined;
  open: boolean;
  onOpenChange: (open: boolean) => void;
  onManageCards: () => void;
}

export function AutoTopupCard({
  orgId,
  canManage,
  bounds,
  currency,
  open,
  onOpenChange,
  onManageCards,
}: AutoTopupCardProps) {
  const rule = useBillingAccountStore((s) => s.autoTopup);
  const loaded = useBillingAccountStore((s) => s.autoTopupLoaded);
  const loadError = useBillingAccountStore((s) => s.autoTopupError);
  const saving = useBillingAccountStore((s) => s.autoTopupSaving);
  const saveError = useBillingAccountStore((s) => s.autoTopupSaveError);
  const cards = useBillingAccountStore((s) => s.cards);
  const cardsLoaded = useBillingAccountStore((s) => s.cardsLoaded);
  const cardsError = useBillingAccountStore((s) => s.cardsError);
  const loadAutoTopup = useBillingAccountStore((s) => s.loadAutoTopup);
  const saveAutoTopup = useBillingAccountStore((s) => s.saveAutoTopup);
  const [draft, setDraft] = useState<{
    threshold: string;
    amount: string;
  } | null>(null);
  const [touched, setTouched] = useState({ threshold: false, amount: false });
  const [review, setReview] = useState<string | null>(null);
  const [wasEnabling, setWasEnabling] = useState(false);
  useEffect(() => {
    void loadAutoTopup(orgId);
  }, [orgId, loadAutoTopup]);

  const threshold = draft?.threshold ?? editableAmount(rule?.threshold);
  const amount = draft?.amount ?? editableAmount(rule?.amount);
  // An unsuccessful card read is not evidence of a usable default card.
  const defaultCard =
    cardsLoaded && !cardsError
      ? cards.find((card) => card.is_default)
      : undefined;
  const state = autoTopupState(rule, Boolean(defaultCard), currency);
  const validation = validateAutoTopup(threshold, amount, bounds);
  const quote = estimateGross(amount, bounds);
  const invalid = Boolean(validation.threshold || validation.amount);
  const refusal = explainAutoTopupRefusal(saveError, wasEnabling);
  const reviewKey = JSON.stringify([
    orgId,
    threshold,
    amount,
    defaultCard,
    bounds,
    rule?.enabled,
  ]);
  const reviewed = review === reviewKey;
  const unavailable = !loaded || Boolean(loadError) || !rule;

  function edit(field: "threshold" | "amount", value: string) {
    setDraft((previous) => ({
      ...(previous ?? { threshold, amount }),
      [field]: value,
    }));
    setTouched((previous) => ({ ...previous, [field]: true }));
    setReview(null);
  }
  function close(next: boolean) {
    onOpenChange(next);
    if (!next) {
      setReview(null);
      setDraft(null);
      setTouched({ threshold: false, amount: false });
    }
  }
  async function act(action: AutoTopupAction) {
    if (!canManage || saving) return;
    // Turning off must work even when current amounts/card/pricing are invalid.
    if (
      action !== "disable" &&
      (unavailable || invalid || !defaultCard || !reviewed || !quote)
    )
      return;
    setWasEnabling(action === "enable");
    try {
      await saveAutoTopup(
        orgId,
        autoTopupUpdate(action, { threshold, amount }, rule?.enabled ?? false),
      );
      close(false);
    } catch {
      /* The scoped store retains the error for recovery. */
    }
  }

  return (
    <section className="space-y-3 border-b py-3" data-testid="auto-topup">
      <div className="flex flex-wrap items-center justify-between gap-3">
        <div className="min-w-0 space-y-1">
          <h3 className="text-sm font-medium">
            Auto top-up{" "}
            <span className="font-normal text-muted-foreground">
              ·{" "}
              {unavailable
                ? "Unavailable"
                : state?.kind === "disabled_by_service"
                  ? "Needs attention"
                  : rule?.enabled
                    ? "On"
                    : "Off"}
            </span>
          </h3>
          <p className="text-sm text-muted-foreground">
            {rule?.enabled
              ? `Add ${formatAmount(rule.amount, currency)} when credit falls below ${formatAmount(rule.threshold, currency)}.`
              : "Automatically add credit when it runs low."}
          </p>
        </div>
        {canManage && (
          <div className="flex flex-wrap gap-2">
            {rule?.enabled && (
              <Button
                variant="ghost"
                size="sm"
                disabled={saving}
                onClick={() => void act("disable")}
                data-testid="auto-topup-disable"
              >
                Turn off
              </Button>
            )}
            <Button
              id="auto-topup-setup"
              variant="outline"
              size="sm"
              onClick={() => onOpenChange(true)}
            >
              {rule?.enabled || state?.kind === "disabled_by_service"
                ? "Edit"
                : "Set up"}
            </Button>
          </div>
        )}
      </div>
      {loadError != null && (
        <BillingBanner
          tone="warning"
          title="Auto top-up could not be loaded"
          detail={
            explainRefusal(loadError)?.detail ??
            "Try again to check your current settings."
          }
        >
          <Button
            variant="link"
            onClick={() => void loadAutoTopup(orgId, true)}
          >
            Try again
          </Button>
        </BillingBanner>
      )}
      {state?.kind === "disabled_by_service" && (
        <BillingBanner
          tone={state.tone}
          title={state.title}
          detail={state.detail}
        />
      )}
      {!open && refusal && (
        <BillingBanner
          tone="blocked"
          title={refusal.title}
          detail={refusal.detail}
        />
      )}

      <BillingDialog
        open={open}
        onOpenChange={close}
        title={rule?.enabled ? "Edit auto top-up" : "Set up auto top-up"}
        description="Choose a card and when to add credit automatically."
        busy={saving}
        returnFocusId="auto-topup-setup"
      >
        {unavailable ? (
          <div className="space-y-2">
            <p>Settings could not be confirmed yet.</p>
            <Button
              variant="outline"
              onClick={() => void loadAutoTopup(orgId, true)}
            >
              Try again
            </Button>
          </div>
        ) : (
          <>
            <div className="space-y-2">
              <h4 className="text-sm font-medium">Payment card</h4>
              <p className="text-sm text-muted-foreground">
                {!cardsLoaded
                  ? "Loading cards…"
                  : cardsError
                    ? "Cards could not be loaded. Check your saved cards before continuing."
                    : defaultCard
                      ? cardLabel(defaultCard)
                      : "Add a card or choose a saved card as your default."}
              </p>
              <Button variant="outline" onClick={onManageCards}>
                {defaultCard ? "Change card" : "Choose a card"}
              </Button>
            </div>
            {defaultCard && (
              <form
                className="space-y-4"
                onSubmit={(event) => {
                  event.preventDefault();
                  setTouched({ threshold: true, amount: true });
                  if (!invalid && quote) setReview(reviewKey);
                }}
              >
                <div className="grid gap-4 sm:grid-cols-2">
                  {(["threshold", "amount"] as const).map((field) => (
                    <div key={field} className="min-w-0 space-y-1">
                      <label
                        htmlFor={`auto-topup-${field}`}
                        className="text-sm font-medium"
                      >
                        {field === "threshold"
                          ? "When credit falls below"
                          : "Add this much credit"}{" "}
                        {currencySymbol(currency)}
                      </label>
                      <input
                        id={`auto-topup-${field}`}
                        inputMode="decimal"
                        value={field === "threshold" ? threshold : amount}
                        onChange={(event) => edit(field, event.target.value)}
                        onBlur={() =>
                          setTouched((previous) => ({
                            ...previous,
                            [field]: true,
                          }))
                        }
                        disabled={!canManage || saving || !bounds}
                        className="w-full rounded-md border bg-transparent px-3 py-2 text-base tabular-nums disabled:opacity-60"
                        aria-invalid={
                          touched[field] && Boolean(validation[field])
                        }
                        aria-describedby={`auto-topup-${field}-help`}
                        data-testid={`auto-topup-${field}`}
                      />
                      <p
                        id={`auto-topup-${field}-help`}
                        className="text-xs text-muted-foreground"
                        role={
                          touched[field] && validation[field]
                            ? "alert"
                            : undefined
                        }
                      >
                        {touched[field] ? validation[field] : null}
                      </p>
                    </div>
                  ))}
                </div>
                {!bounds && (
                  <p role="alert" className="text-sm">
                    Pricing is unavailable. Try again later to set up or change
                    auto top-up.
                  </p>
                )}
                {reviewed && quote && (
                  <div
                    role="status"
                    className="space-y-2 rounded-lg border p-4 text-sm"
                    data-testid="auto-topup-review"
                  >
                    <p>
                      When credit falls below{" "}
                      {formatAmount(threshold, currency)}, add{" "}
                      {formatAmount(amount, currency)} using{" "}
                      {cardLabel(defaultCard)}.
                    </p>
                    <p data-testid="auto-topup-gross">
                      Each top-up charges{" "}
                      <strong>{formatAmount(quote.gross, currency)}</strong>
                      {bounds?.collectsTax ? " before tax" : ""}, including a{" "}
                      {formatAmount(quote.fee, currency)} processing fee.
                    </p>
                    <p className="text-muted-foreground">
                      This repeats whenever credit falls below your threshold.
                      You can turn it off at any time.
                    </p>
                  </div>
                )}
                {refusal && (
                  <BillingBanner
                    tone="blocked"
                    title={refusal.title}
                    detail={refusal.detail}
                  />
                )}
                <div className="flex flex-wrap gap-2">
                  <Button
                    type="button"
                    variant="outline"
                    disabled={saving}
                    onClick={() => close(false)}
                  >
                    Cancel
                  </Button>
                  {reviewed ? (
                    <Button
                      type="button"
                      disabled={!canManage || saving || invalid}
                      onClick={() =>
                        void act(rule?.enabled ? "save_amounts" : "enable")
                      }
                      data-testid="auto-topup-save"
                    >
                      {saving
                        ? "Saving…"
                        : rule?.enabled
                          ? "Save changes"
                          : "Enable auto top-up"}
                    </Button>
                  ) : (
                    <Button
                      type="submit"
                      disabled={!canManage || saving || !bounds}
                    >
                      Review auto top-up
                    </Button>
                  )}
                </div>
              </form>
            )}
            {rule?.last_attempt_at && (
              <details className="text-xs text-muted-foreground">
                <summary className="cursor-pointer">
                  Last top-up attempt
                </summary>
                <p className="mt-2">
                  {new Date(rule.last_attempt_at).toLocaleString()} ·{" "}
                  {rule.failures} consecutive failures
                </p>
                {rule.last_deposit_id && (
                  <p className="break-all">Reference: {rule.last_deposit_id}</p>
                )}
              </details>
            )}
          </>
        )}
      </BillingDialog>
    </section>
  );
}
