import { Scale } from "lucide-react";
import { Skeleton } from "@tokamak/ui";
import type { CostToServe } from "../types";
import { formatCurrency, formatInt, formatPercent } from "../lib/format";
import { KpiGrid, KpiTile } from "./kpi-tiles";

// Cost to serve beside the price charged, and the margin between them.
//
// The platform charges the model's catalog price; the provider charged it by
// the serving provider model's price lines. This panel is the only place both
// figures sit together, so it says plainly how much of the window it can price:
// the margin is computed over PRICED requests only, and a low coverage means
// "we do not know", not "we are making money on those".

export interface CostToServePanelProps {
  data?: CostToServe;
  loading?: boolean;
  error?: boolean;
  onRetry?: () => void;
  /** True when the window is too wide for the fact-table query (same rule as reliability). */
  unavailable?: boolean;
  unavailableHint?: string;
}

function marginTone(
  pct: number | null | undefined,
): "good" | "bad" | "neutral" {
  if (pct == null) return "neutral";
  if (pct < 0) return "bad";
  if (pct < 0.1) return "neutral";
  return "good";
}

export function CostToServePanel({
  data,
  loading,
  error,
  onRetry,
  unavailable,
  unavailableHint,
}: CostToServePanelProps) {
  const coverage = data ? data.coverage : null;
  const partial = data != null && data.request_count > 0 && data.coverage < 1;
  return (
    <section className="space-y-3" data-testid="cost-to-serve">
      <div className="flex items-baseline justify-between gap-3">
        <div className="flex items-center gap-2">
          <Scale className="size-4 text-muted-foreground" aria-hidden />
          <h3 className="text-sm font-semibold">Cost to serve</h3>
        </div>
        {unavailable ? (
          <span className="text-xs text-muted-foreground">
            {unavailableHint ?? "Narrow the window"}
          </span>
        ) : data ? (
          <span className="text-xs text-muted-foreground tabular-nums">
            {formatInt(data.priced_requests)} of {formatInt(data.request_count)}{" "}
            requests priced · {formatPercent(coverage, 0)}
          </span>
        ) : null}
      </div>

      <p className="text-xs text-muted-foreground">
        Contribution compares committed customer charges with complete catalog
        supplier estimates for the same requests. Unbilled requests and unknown
        historical cost bases are excluded. Supplier estimates are not provider
        invoices.
      </p>
      {data?.committed_charge_usd != null && (
        <p className="text-xs text-muted-foreground">
          Committed charges: {formatCurrency(data.committed_charge_usd)} · Usage
          estimates: {formatCurrency(data.usage_estimate_usd)} · Unbilled
          estimates: {formatCurrency(data.not_billed_usd)} · Unknown basis:{" "}
          {formatCurrency(data.unknown_basis_usd)} · Supplier estimates:{" "}
          {formatCurrency(data.provider_estimate_usd)}
        </p>
      )}
      {error ? (
        <div className="rounded-lg border border-destructive/40 bg-destructive/10 p-3 text-sm">
          Could not load cost to serve.{" "}
          {onRetry ? (
            <button type="button" className="underline" onClick={onRetry}>
              Retry
            </button>
          ) : null}
        </div>
      ) : null}

      <KpiGrid>
        <KpiTile
          label="Comparable committed charge"
          value={
            unavailable
              ? "—"
              : data
                ? formatCurrency(data.priced_estimated_cost_usd)
                : "—"
          }
          hint={
            data && partial
              ? `${formatCurrency(data.estimated_cost_usd)} across all requests`
              : "over committed requests with complete supplier pricing"
          }
          loading={!unavailable && loading}
          data-testid="kpi-price-charged"
        />
        <KpiTile
          label="Cost to serve"
          value={
            unavailable
              ? "—"
              : data
                ? formatCurrency(data.provider_cost_usd)
                : "—"
          }
          hint="catalog price for the same tokens"
          loading={!unavailable && loading}
          data-testid="kpi-cost-to-serve"
        />
        <KpiTile
          label="Estimated contribution"
          value={
            unavailable ? "—" : data ? formatCurrency(data.margin_usd) : "—"
          }
          hint={
            data
              ? data.margin_pct == null
                ? "no comparable committed charge in this window"
                : `${formatPercent(data.margin_pct, 1)} of comparable committed charge`
              : undefined
          }
          loading={!unavailable && loading}
          className={
            data && marginTone(data.margin_pct) === "bad"
              ? "ring-1 ring-destructive/40"
              : undefined
          }
          data-testid="kpi-margin"
        />
      </KpiGrid>

      {data && data.by_model.length > 0 ? (
        <div className="rounded-lg border overflow-x-auto">
          {data.remainder ? (
            <p className="p-3 text-xs text-muted-foreground">
              Showing the top {data.by_model.length} of {data.model_count}{" "}
              model/provider combinations. Other models includes every remaining
              request and cost.
            </p>
          ) : null}
          <table className="w-full text-sm">
            <thead className="text-xs uppercase tracking-wide text-muted-foreground">
              <tr className="border-b">
                <th className="px-3 py-2 text-left font-medium">Model</th>
                <th className="px-3 py-2 text-right font-medium">
                  Priced requests
                </th>
                <th className="px-3 py-2 text-right font-medium">
                  Committed charge
                </th>
                <th className="px-3 py-2 text-right font-medium">
                  Cost to serve
                </th>
                <th className="px-3 py-2 text-right font-medium">
                  Contribution
                </th>
              </tr>
            </thead>
            <tbody>
              {[
                ...data.by_model,
                ...(data.remainder ? [data.remainder] : []),
              ].map((row) => (
                <tr
                  key={`${row.provider}/${row.model}`}
                  className="border-b last:border-b-0"
                >
                  <td className="px-3 py-2">
                    <div className="font-medium">{row.model}</div>
                    <div className="text-xs text-muted-foreground">
                      {row.provider}
                    </div>
                  </td>
                  <td className="px-3 py-2 text-right tabular-nums">
                    {formatInt(row.priced_requests)}
                    {row.priced_requests < row.request_count ? (
                      <span className="text-muted-foreground">
                        {" "}
                        / {formatInt(row.request_count)}
                      </span>
                    ) : null}
                  </td>
                  <td className="px-3 py-2 text-right tabular-nums">
                    {formatCurrency(row.estimated_cost_usd)}
                  </td>
                  <td className="px-3 py-2 text-right tabular-nums">
                    {formatCurrency(row.provider_cost_usd)}
                  </td>
                  <td
                    className={`px-3 py-2 text-right tabular-nums ${marginTone(row.margin_pct) === "bad" ? "text-destructive" : ""}`}
                  >
                    {formatCurrency(row.margin_usd)}
                    <span className="text-muted-foreground">
                      {" "}
                      {row.margin_pct == null
                        ? ""
                        : `(${formatPercent(row.margin_pct, 0)})`}
                    </span>
                  </td>
                </tr>
              ))}
            </tbody>
          </table>
        </div>
      ) : loading && !unavailable ? (
        <Skeleton className="h-24 w-full" />
      ) : null}

      {partial ? (
        <p className="text-xs text-muted-foreground max-w-prose">
          {formatPercent(1 - (coverage ?? 0), 0)} of requests in this window
          used a model with no price lines in the catalog, so they are excluded
          from estimated contribution. Add price lines under Models → Pricing to
          cover them.
        </p>
      ) : null}
    </section>
  );
}
