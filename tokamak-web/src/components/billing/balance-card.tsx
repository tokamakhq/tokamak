import type { ReactNode } from "react";
import {
  formatAmount,
  isPositiveAmount,
  reservedNote,
} from "./billing-presenters";

interface BalanceCardProps {
  credits: BillingCredits;
  /** A failed refresh must never present a cached balance as current. */
  stale?: boolean;
  active?: boolean;
  action?: ReactNode;
}

export function BalanceCard({
  credits,
  stale = false,
  active = false,
  action,
}: BalanceCardProps) {
  const note = reservedNote(credits);
  return (
    <div className="min-w-0 space-y-3">
      <div className="rounded-lg border p-5">
        <div className="flex flex-wrap items-center justify-between gap-4">
          <div className="min-w-0">
            <p className="text-sm font-medium">
              {stale ? "Last known available credit" : "Available credit"}
            </p>
            <p className="mt-1 break-all text-3xl font-semibold tabular-nums">
              {formatAmount(credits.available, credits.currency)}
            </p>
            {active && !stale && (
              <p className="mt-1 text-xs text-muted-foreground">
                Billing active
              </p>
            )}
          </div>
          {action}
        </div>
        {stale && (
          <p role="status" className="mt-2 text-sm text-muted-foreground">
            Current credit is unconfirmed. Last updated{" "}
            {formatInstant(credits.as_of)}.
          </p>
        )}
      </div>
      {note && <p className="text-sm text-muted-foreground">{note}</p>}
      {isPositiveAmount(credits.outstanding_debt) && (
        <p role="status" className="rounded-lg border p-3 text-sm">
          Outstanding debt:{" "}
          <strong>
            {formatAmount(credits.outstanding_debt, credits.currency)}
          </strong>
          . New deposits repay this before increasing available credit.
        </p>
      )}
      <details className="px-1">
        <summary className="cursor-pointer text-sm font-medium">
          Balance details
        </summary>
        <p className="mt-3 text-xs text-muted-foreground">
          Updated {formatInstant(credits.as_of)}. Available credit excludes
          pending requests and refunds. Account status, model access and usage
          budgets also govern requests.
        </p>
        <dl className="mt-4 grid gap-4 text-sm sm:grid-cols-2">
          <Figure
            label="Ledger balance"
            value={formatAmount(credits.ledger_balance, credits.currency)}
            hint="Wallet funds before subtracting pending requests and refunds."
          />
          <Figure
            label="Reserved"
            value={formatAmount(credits.reserved, credits.currency)}
            hint="Held for requests or refunds that have not settled yet."
          />
          <Figure
            label="Outstanding debt"
            value={formatAmount(credits.outstanding_debt, credits.currency)}
            hint="Owed after reversed payments; deposits repay this first."
          />
          <Figure
            label="Purchased credit · all time"
            value={formatAmount(credits.purchased_principal, credits.currency)}
          />
          <Figure
            label="Settled wallet charges · all time"
            value={formatAmount(
              credits.lifetime_settled_spend,
              credits.currency,
            )}
            hint="Settled charges recorded by the wallet, independent of the usage report's selected dates."
          />
          <Figure
            label="Balance version (support reference)"
            value={String(credits.version)}
          />
        </dl>
      </details>
    </div>
  );
}

function Figure({
  label,
  value,
  hint,
}: {
  label: string;
  value: string;
  hint?: string;
}) {
  return (
    <div className="min-w-0">
      <dt className="text-muted-foreground">{label}</dt>
      <dd className="break-all font-medium tabular-nums">{value}</dd>
      {hint && <dd className="mt-1 text-xs text-muted-foreground">{hint}</dd>}
    </div>
  );
}
function formatInstant(raw: string): string {
  const date = new Date(raw);
  return Number.isNaN(date.getTime()) ? raw : date.toLocaleString();
}
