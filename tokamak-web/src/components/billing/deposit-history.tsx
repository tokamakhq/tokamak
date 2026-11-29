import { useState } from "react";
import { billingService } from "@/services/billing-service";
import { useOrganizationStore } from "@/stores/organization-store";
import { useBillingStore } from "@/stores/billing-store";
import { Loader2 } from "lucide-react";

import { ExternalLink } from "lucide-react";

import {
  cardLabel,
  receiptLink,
  type BillingCopy,
} from "./billing-account-presenters";
import {
  depositRow,
  explainRefusal,
  formatAmount,
  type WalletTone,
} from "./billing-presenters";

interface DepositHistoryProps {
  orgId: number;
  deposits: BillingDeposit[];
  isLoading: boolean;
  /**
   * The failure of the account's own list read, or null when it answered.
   *
   * It is the difference between "this account has no purchases" and "nobody
   * could ask", and rendering the first from the second is the single worst
   * thing this table can do: a customer looking for a payment they made reads an
   * empty list as proof it never happened.
   */
  listError?: unknown;
  /**
   * True when the rows below came from THIS BROWSER'S local record rather than
   * the account's list.
   *
   * The two are never blended, and the label is why: a list a customer cannot
   * attribute is a list they cannot reason about. When this is set the table
   * says, in as many words, that it is showing what this browser happens to know
   * and not what the account holds.
   */
  fromLocalRecord?: boolean;
  /**
   * Ids that are known but could NOT be read — a 403, a 503, a transport
   * failure. Some of them may already be ON this list from an earlier read, and
   * those rows are marked stale: a purchase that has since been refunded or
   * charged back would otherwise keep the green badge it was last seen with.
   */
  unreadableIds?: string[];
  /**
   * True when the service published a cursor.
   *
   * That is "there may be more", not "there are more": the service publishes
   * `next` for any page that came back FULL, so a history whose length happens
   * to be an exact multiple of the page size ends with a cursor that leads to an
   * empty page. Over-promising here would be a smaller lie than under-promising
   * — a customer who is not offered the control concludes they have seen
   * everything — so the control is shown and the copy stays vague about it.
   */
  hasMore?: boolean;
  isLoadingMore?: boolean;
  /**
   * The failure of the last "show earlier", SEPARATE from `listError`.
   *
   * The pages already on screen were read successfully and are still true; only
   * the attempt to reach further back failed. Reporting that as a list failure
   * would tell a customer the whole history is unreadable while they are looking
   * at it.
   */
  loadMoreError?: unknown;
  onLoadMore?: () => void;
  onRetry?: () => void;
  /** The nouns for whose purchases these are — "this account" or "this organization". */
  copy: BillingCopy;
}

const toneBadge: Record<WalletTone, string> = {
  ok: "bg-green-100 text-green-700 dark:bg-green-900/30 dark:text-green-400",
  warning:
    "bg-amber-100 text-amber-700 dark:bg-amber-900/30 dark:text-amber-400",
  blocked: "bg-red-100 text-red-700 dark:bg-red-900/30 dark:text-red-400",
};

/**
 * DepositHistory lists the purchases this ACCOUNT made.
 *
 * It used to list the purchases this BROWSER started, out of a local record,
 * and said so — because the billing service published a create and a by-id read
 * and no caller-facing list, so a complete history was not something this screen
 * could honestly render. `GET /v1/billing/deposits` (D2) is that list, scoped
 * server-side to the caller's billing subject, so the disclaimer is gone: a
 * purchase made on another device, by a colleague, or before a cache clear is
 * here now.
 *
 * WHAT SURVIVED THE CHANGE is the distinction between a purchase that could not
 * be READ and one that does not EXIST. It matters more with a real list, not
 * less: an outage on the list endpoint must never render as an empty table,
 * because "no purchases" is precisely the claim a customer hunting a missing
 * payment would act on.
 */
export function DepositHistory({
  orgId,
  deposits,
  isLoading,
  listError = null,
  fromLocalRecord = false,
  unreadableIds = [],
  hasMore = false,
  isLoadingMore = false,
  loadMoreError = null,
  onLoadMore,
  onRetry,
  copy,
}: DepositHistoryProps) {
  const [expanded, setExpanded] = useState(false);
  const unreadable = new Set(unreadableIds);
  const rows = deposits.map((d) => ({
    ...depositRow(d, unreadable.has(d.deposit_id)),
    receipt: receiptLink(d),
    quote: d.quote,
    paymentLabel: d.payment_status === "SUCCEEDED" ? "Payment" : "Quoted total",
    stale: unreadable.has(d.deposit_id),
    paymentMethod: d.payment_method
      ? `Card: ${cardLabel(d.payment_method)}`
      : null,
  }));
  const visibleRows = expanded ? rows : rows.slice(0, 5);
  const hiddenAttention =
    !expanded && rows.slice(5).some((row) => row.needsAttention);
  const unreadableCount = unreadableIds.length;
  // TWO INDEPENDENT REASONS THIS TABLE MAY BE SHORT, and they are reported
  // separately because they have different remedies: the account's list failed
  // (retry, or it is an outage), or individual purchases in the fallback record
  // could not be read (a 403 means it is not this organization's).
  const listFailed = listError != null;
  const incomplete = unreadableCount > 0;
  // A refusal carries a code and a message worth quoting; anything else — a
  // transport failure, a timeout — is reported as itself rather than dressed up
  // as a billing decision.
  const refusal = explainRefusal(listError);

  return (
    <section className="space-y-3">
      <div className="space-y-1">
        <div className="flex flex-wrap items-center justify-between gap-3">
          <h3 className="text-lg font-medium">
            {expanded ? "Payment history" : "Recent payments"}
          </h3>
          {(rows.length > 5 || hasMore) && (
            <button
              type="button"
              className="text-sm underline underline-offset-2"
              aria-expanded={expanded}
              onClick={() => setExpanded(!expanded)}
            >
              {expanded ? "Show recent payments" : "View all payments"}
            </button>
          )}
        </div>
        {hiddenAttention && (
          <p role="status" className="text-sm">
            An earlier payment needs attention.{" "}
            <button
              type="button"
              className="underline"
              onClick={() => setExpanded(true)}
            >
              Review payment history
            </button>
          </p>
        )}
        {/*
          THE SUBTITLE MAY NOT CLAIM COMPLETENESS IT DOES NOT HAVE. It said
          "every purchase for this organization", which is false the moment the
          list is paged — only the newest page is on screen. On a screen whose
          job is letting a customer rule out "you never took my money", telling
          them they are looking at everything while a cursor is outstanding is
          the one sentence that must not be there.
        */}
        <p className="text-sm text-muted-foreground">
          {fromLocalRecord
            ? "Only what this browser recorded — the full list for " +
              `${copy.thisOwner} could not be read just now.`
            : hasMore
              ? `${copy.historyHint} Earlier ones can be loaded below.`
              : copy.historyHint}
        </p>
      </div>

      {isLoading && (
        <p className="text-xs text-muted-foreground">
          Still loading — this list is incomplete.
        </p>
      )}

      {/*
        What is below, if anything, is this browser's own record — a different
        set from the account's, and one that must not be presented as it.
      */}
      {!isLoading && listFailed && (
        <div className="flex flex-wrap items-center gap-3 rounded-md border border-amber-200 bg-amber-50 p-3 text-xs text-amber-900 dark:border-amber-900/50 dark:bg-amber-900/20 dark:text-amber-200">
          <span className="flex-1">
            {`${copy.ownerPossessive} purchase list could not be read` +
              (refusal?.detail ? ` (${refusal.detail})` : "") +
              ". Purchases made on another device, or by anyone else, are not " +
              "shown below — that is a limit of this screen right now, not a " +
              "statement about your payments."}
          </span>
          {onRetry && (
            <button
              type="button"
              onClick={onRetry}
              className="underline underline-offset-2"
            >
              Try again
            </button>
          )}
        </div>
      )}

      {/*
        A READ THAT FAILED IS NOT AN ABSENT PURCHASE. Without this, a 503 on
        every known id rendered an empty table announcing "no purchases" — which
        is a claim, and a false one.
      */}
      {!isLoading && incomplete && (
        <div className="flex flex-wrap items-center gap-3 rounded-md border border-amber-200 bg-amber-50 p-3 text-xs text-amber-900 dark:border-amber-900/50 dark:bg-amber-900/20 dark:text-amber-200">
          <span className="flex-1">
            {unreadableCount === 1
              ? "One purchase could not be read, so this list is incomplete."
              : `${unreadableCount} purchases could not be read, so this list is incomplete.`}
          </span>
          {onRetry && (
            <button
              type="button"
              onClick={onRetry}
              className="underline underline-offset-2"
            >
              Try again
            </button>
          )}
        </div>
      )}

      <div className="rounded-md border">
        <div className="hidden md:grid grid-cols-12 gap-4 border-b bg-muted/50 p-4 text-xs font-medium uppercase tracking-wider text-muted-foreground">
          <div className="col-span-2">Date</div>
          <div className="col-span-2">Payment</div>
          <div className="col-span-2">Credit added</div>
          <div className="col-span-4">Status</div>
          <div className="col-span-2 text-right">Receipt</div>
        </div>

        {isLoading && rows.length === 0 ? (
          <div className="p-8 text-center text-sm text-muted-foreground">
            Loading purchases…
          </div>
        ) : rows.length === 0 ? (
          <div className="p-8 text-center text-sm text-muted-foreground">
            {/*
              "NO PURCHASES" IS ONLY SAID WHEN THE ACCOUNT'S OWN LIST SAID IT.
              Every other empty state names what went wrong instead — an empty
              table is the answer a customer acts on, so it may only be given by
              something that actually knows.
            */}
            {listFailed
              ? `${copy.ownerPossessive} purchases could not be read.`
              : incomplete
                ? "No purchases could be read."
                : `No purchases yet for ${copy.thisOwner}.`}
          </div>
        ) : (
          <div className="divide-y">
            {visibleRows.map((row) => (
              <div
                key={row.id}
                className="grid grid-cols-1 gap-3 p-4 text-sm items-start md:grid-cols-12 md:gap-4"
                data-testid="deposit-row"
                data-deposit-id={row.id}
              >
                <div className="min-w-0 md:col-span-2 text-muted-foreground">
                  <span className="md:hidden">Date: </span>
                  {formatDate(row.createdAt)}
                </div>
                <div className="min-w-0 break-words md:col-span-2 tabular-nums">
                  <span className="block text-xs text-muted-foreground">
                    {row.stale ? "Last known " : ""}
                    {row.paymentLabel}
                  </span>
                  {formatAmount(row.quote?.gross, row.quote?.currency)}
                </div>
                <div className="min-w-0 break-words md:col-span-2 tabular-nums">
                  <span className="md:hidden">Credit added: </span>
                  {row.creditedLabel}
                </div>
                <div className="min-w-0 break-words md:col-span-4">
                  <span className="md:hidden">Status: </span>
                  <span
                    className={`inline-flex items-center rounded-full px-2 py-1 text-xs font-medium ${toneBadge[row.tone]}`}
                  >
                    {row.status}
                  </span>
                  {/*
                    A SECOND BADGE, NOT A DIFFERENT STATUS. The backend's status
                    vocabulary is closed and this app does not get to invent a
                    value in it — but a parked purchase and a merely slow one
                    both say "pending", and only one of them is waiting on a
                    person. The row's note says how long.
                  */}
                  {row.needsAttention ? (
                    <span
                      data-testid="deposit-needs-attention"
                      className={`mt-1 inline-flex items-center rounded-full px-2 py-1 text-xs font-medium ${toneBadge.blocked}`}
                    >
                      needs attention
                    </span>
                  ) : null}
                  <div className="mt-2 text-xs text-muted-foreground">
                    {/*
                    The reductions are NAMED rather than netted off the credited
                    figure. "You bought $100 and hold $40" is not an explanation;
                    "$60 repaid debt" is.
                  */}
                    {row.reductionNote}
                    <details className="mt-1">
                      <summary className="cursor-pointer">
                        Purchase details
                      </summary>
                      {row.paymentMethod && (
                        <p className="mt-2">{row.paymentMethod}</p>
                      )}
                      <dl className="mt-2 grid grid-cols-2 gap-2">
                        <dt>Original credit</dt>
                        <dd>
                          {formatAmount(
                            row.quote?.principal,
                            row.quote?.currency,
                          )}
                        </dd>
                        <dt>Processing fee</dt>
                        <dd>
                          {formatAmount(row.quote?.fee, row.quote?.currency)}
                        </dd>
                        <dt>Tax</dt>
                        <dd>
                          {formatAmount(row.quote?.tax, row.quote?.currency)}
                        </dd>
                        <dt>{row.paymentLabel}</dt>
                        <dd>
                          {formatAmount(row.quote?.gross, row.quote?.currency)}
                        </dd>
                      </dl>
                      <p className="mt-2 break-all">
                        Support reference: {row.id}
                      </p>
                    </details>
                  </div>
                </div>
                <div className="min-w-0 md:col-span-2 md:text-right text-xs">
                  {/*
                    THE RECEIPT IS THE SERVICE'S, preferring Tokamak's own over
                    Stripe's when both exist, in a NEW TAB with no opener: the
                    receipt page must not be able to reach back into this one.
                    A purchase without one — a Checkout purchase before D2, or
                    one not yet paid — shows nothing rather than a dead link.
                  */}
                  {row.receipt?.source === "tokamak" ? (
                    <ReceiptDownload orgId={orgId} depositId={row.id} />
                  ) : row.receipt ? (
                    <a
                      href={row.receipt.href}
                      target="_blank"
                      rel="noopener noreferrer"
                      className="inline-flex items-center gap-1 underline underline-offset-2"
                      data-testid="deposit-receipt"
                    >
                      {row.receipt.label}
                      <ExternalLink className="h-3 w-3" />
                    </a>
                  ) : (
                    <span className="text-muted-foreground">—</span>
                  )}
                </div>
              </div>
            ))}
          </div>
        )}
      </div>

      {/*
        THE CONTROL FOLLOWS THE SERVICE'S CURSOR, never a row count this screen
        compared against a page size it asked for and may not have got. `next`
        means the page was full, which is "there may be more" — a full LAST page
        also carries one — so the button can lead to an empty page. That is the
        right way round: a customer not offered the control concludes they have
        seen everything.
      */}
      {expanded && hasMore && onLoadMore && (
        <div className="space-y-2">
          <button
            type="button"
            onClick={onLoadMore}
            disabled={isLoadingMore}
            className="inline-flex items-center rounded-md border px-3 py-2 text-sm hover:bg-muted disabled:opacity-60"
          >
            {isLoadingMore && <Loader2 className="mr-2 h-4 w-4 animate-spin" />}
            Show earlier purchases
          </button>
          {/*
            SAID ABOUT THE PAGE, not about the list. The rows above were read
            successfully; only the attempt to reach further back failed, and
            telling a customer their history is unreadable while they are looking
            at it would be false.
          */}
          {loadMoreError != null && !isLoadingMore && (
            <p className="text-xs text-amber-700 dark:text-amber-400">
              Earlier purchases could not be loaded just now. The ones above
              were read successfully.
            </p>
          )}
        </div>
      )}
    </section>
  );
}

function formatDate(raw: string): string {
  // THE CATCH WAS UNREACHABLE. `new Date("not-a-date")` returns an Invalid Date
  // rather than throwing, so the fallback never ran and the Date column rendered
  // the literal string "Invalid Date" — worse than showing the raw value, because
  // it looks like a rendering bug rather than data the server sent.
  const date = new Date(raw);
  if (Number.isNaN(date.getTime())) {
    return raw;
  }
  return date.toLocaleDateString("en-US", {
    month: "short",
    day: "numeric",
    year: "numeric",
  });
}

function ReceiptDownload({
  orgId,
  depositId,
}: {
  orgId: number;
  depositId: string;
}) {
  const [loading, setLoading] = useState(false);
  const [error, setError] = useState<string | null>(null);
  async function download() {
    const generation = useBillingStore.getState().generation;
    const owns = () =>
      useOrganizationStore.getState().activeOrganizationId === orgId &&
      !useOrganizationStore.getState().isSwitching &&
      useBillingStore.getState().generation === generation;
    if (!owns() || loading) return;
    setLoading(true);
    setError(null);
    try {
      const blob = await billingService.getReceipt(orgId, depositId);
      if (!owns()) return;
      const url = URL.createObjectURL(blob);
      const link = document.createElement("a");
      link.href = url;
      link.download = `tokamak-receipt-${depositId}.html`;
      link.click();
      setTimeout(() => URL.revokeObjectURL(url), 10000);
    } catch (err) {
      if (owns())
        setError(
          err instanceof Error
            ? err.message
            : "Receipt could not be downloaded. Try again.",
        );
    } finally {
      setLoading(false);
    }
  }
  return (
    <div className="space-y-1">
      <button
        type="button"
        disabled={loading}
        onClick={() => void download()}
        className="underline underline-offset-2"
        data-testid="deposit-receipt"
      >
        {loading ? "Loading receipt..." : "Download receipt"}
      </button>
      {error && (
        <p role="alert" className="text-destructive">
          {error}
        </p>
      )}
    </div>
  );
}
