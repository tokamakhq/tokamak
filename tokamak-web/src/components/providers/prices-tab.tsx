import { useMemo, useState } from "react";
import { Download, Tag } from "lucide-react";
import {
  Button,
  Select,
  SelectContent,
  SelectItem,
  SelectTrigger,
  SelectValue,
  ToggleGroup,
  ToggleGroupItem,
} from "@tokamak/ui";
import { EmptyState, ErrorBanner, KpiTile, Panel, formatCurrency } from "@tokamak/analytics";

import { byokService, type ModelPriceRow, type ProviderCredential } from "@/services/byok-service";
import { errorMessage, useByokLoad } from "./byok-hooks";
import { formatCache, formatInOut, formatShortDate, formatSignedPct, internalVsList, kindMeta, modelTail, sourceLabel } from "./byok-model";
import { Callout, Cell, DataTable, ModelCell, Pill, Row } from "./byok-ui";
import { BulkDiscountDialog, PriceEditDialog } from "./price-edit-dialog";

const SOURCE_TONE = { list: "gray", discount: "blue", custom: "purple" } as const;

/**
 * Tokamak list vs the organization's internal price, per model its keys
 * serve. Internal prices apply only to key-served traffic; they are read and
 * written under org.models.manage.
 */
export function PricesTab({ orgId, canManagePrices, credentials, bulkOpen, onBulkOpenChange }: {
  orgId: number;
  canManagePrices: boolean;
  credentials: ProviderCredential[];
  bulkOpen: boolean;
  onBulkOpenChange: (open: boolean) => void;
}) {
  const prices = useByokLoad(canManagePrices ? `prices:${orgId}` : null, byokService.listModelPrices);
  const [keyFilter, setKeyFilter] = useState("all");
  const [customOnly, setCustomOnly] = useState(false);
  const [editing, setEditing] = useState<ModelPriceRow | null>(null);

  const rows = useMemo(
    () =>
      (prices.data?.models ?? []).filter(
        (r) => (keyFilter === "all" || r.served_by.some((s) => s.credential_id === keyFilter)) && (!customOnly || r.source !== "list"),
      ),
    [prices.data, keyFilter, customOnly],
  );

  if (!canManagePrices) {
    return (
      <Callout tone="info" title="Internal prices are managed separately">
        Internal prices need the model price permission (org.models.manage). Ask an organization owner if you need to change what your keys' traffic is priced at.
      </Callout>
    );
  }

  const kpis = prices.data?.kpis;
  const kinds = new Map<string, number>();
  for (const r of prices.data?.models ?? []) {
    for (const kind of new Set(r.served_by.map((s) => s.kind))) kinds.set(kind, (kinds.get(kind) ?? 0) + 1);
  }
  const latest = (prices.data?.models ?? [])
    .filter((r) => r.effective_from && r.source !== "list")
    .sort((a, b) => String(b.effective_from).localeCompare(String(a.effective_from)))[0];
  const gap = kpis ? internalVsList(kpis.internal_cost_usd, kpis.list_value_usd) : null;

  return (
    <>
      <Callout tone="info" title="Internal prices only apply to requests your keys serve">
        They are what Analytics, Insights, budgets and chargeback use for that traffic. Tokamak charges $0 for it. Requests served by Tokamak (including fallback) always use Tokamak's list price.
      </Callout>
      {prices.error ? <ErrorBanner message={errorMessage(prices.error, "Could not load internal prices.")} onRetry={prices.reload} /> : null}
      <div className="grid grid-cols-1 gap-3 sm:grid-cols-2 xl:grid-cols-4" data-testid="byok-price-kpis">
        <KpiTile label="Models on your keys" loading={!kpis} value={kpis?.models ?? "—"} hint={[...kinds].map(([k, n]) => `${n} ${kindMeta(k).label}`).join(" · ") || undefined} />
        <KpiTile label="Custom prices" loading={!kpis} value={kpis ? kpis.custom + kpis.discounted : "—"} hint={kpis ? `${kpis.discounted} discounted · ${kpis.custom} custom` : undefined} />
        <KpiTile label="Internal vs list" loading={!kpis} value={formatSignedPct(gap)} hint={kpis ? `${formatCurrency(kpis.internal_cost_usd)} vs ${formatCurrency(kpis.list_value_usd)} · 7 days` : undefined} />
        <KpiTile
          label="Last price change"
          loading={!kpis}
          value={latest ? formatShortDate(latest.effective_from) : "—"}
          hint={latest ? `${modelTail(latest.model_public_id)}${latest.updated_by_email ? ` by ${latest.updated_by_email}` : ""}` : "every model at list price"}
        />
      </div>
      <Panel
        data-testid="byok-prices"
        title={<span className="inline-flex items-center gap-1.5"><Tag className="size-4" aria-hidden />Models &amp; prices</span>}
        description="Price changes apply to new requests only — history keeps the price it was metered at"
        bodyClassName="p-0"
        actions={
          <>
            <Select value={keyFilter} onValueChange={setKeyFilter}>
              <SelectTrigger size="sm" aria-label="Key" className="min-w-[150px]">
                <SelectValue />
              </SelectTrigger>
              <SelectContent>
                <SelectItem value="all">All keys</SelectItem>
                {credentials.map((c) => <SelectItem key={c.id} value={c.id}>{c.alias}</SelectItem>)}
              </SelectContent>
            </Select>
            <ToggleGroup type="single" variant="segmented" size="sm" value={customOnly ? "custom" : "all"} onValueChange={(v) => v && setCustomOnly(v === "custom")} aria-label="Price filter">
              <ToggleGroupItem value="all">All</ToggleGroupItem>
              <ToggleGroupItem value="custom">Custom only</ToggleGroupItem>
            </ToggleGroup>
            <Button size="sm" variant="outline" disabled={!prices.data} onClick={() => prices.data && downloadPriceSheet(prices.data.models)}>
              <Download aria-hidden /> Export price sheet
            </Button>
          </>
        }
      >
        {prices.loading && !prices.data ? (
          <p role="status" className="p-4 text-sm text-muted-foreground">Loading prices…</p>
        ) : rows.length === 0 ? (
          <div className="p-4">
            <EmptyState title={customOnly ? "No custom prices" : "No models on your keys yet"} description={customOnly ? "Every model your keys serve uses Tokamak's list price." : "Add a key and enable models to set internal prices for them."} />
          </div>
        ) : (
          <DataTable
            data-testid="byok-prices-table"
            head={[{ label: "Model" }, { label: "Served by" }, { label: "Tokamak list · in / out per 1M" }, { label: "Your internal price" }, { label: "Source" }, { label: "Since" }, { label: <span className="sr-only">Edit</span>, right: true }]}
          >
            {rows.map((r) => {
              const own = r.source !== "list" && r.price;
              return (
                <Row key={r.model_public_id}>
                  <Cell><ModelCell name={modelTail(r.model_public_id)} sub={r.model_public_id} /></Cell>
                  <Cell className="text-xs text-muted-foreground">{r.served_by.map((s) => s.alias).join(", ") || "—"}</Cell>
                  <Cell className="whitespace-nowrap">
                    {formatInOut(r.list)}
                    <div className="text-[11px] text-muted-foreground">{formatCache(r.list)}</div>
                  </Cell>
                  <Cell className="whitespace-nowrap">
                    <span className={own ? "font-semibold" : undefined}>{formatInOut(own ? r.price : r.list)}</span>
                    <div className="text-[11px] text-muted-foreground">{formatCache(own ? r.price : r.list)}</div>
                  </Cell>
                  <Cell><Pill tone={SOURCE_TONE[r.source]}>{sourceLabel(r)}</Pill></Cell>
                  <Cell className="whitespace-nowrap text-xs text-muted-foreground">{formatShortDate(r.effective_from)}</Cell>
                  <Cell right>
                    <Button size="sm" variant="ghost" onClick={() => setEditing(r)} data-testid="byok-price-edit">Edit</Button>
                  </Cell>
                </Row>
              );
            })}
          </DataTable>
        )}
      </Panel>
      <PriceEditDialog
        row={editing}
        onOpenChange={(open) => !open && setEditing(null)}
        onSaved={() => {
          setEditing(null);
          prices.reload();
        }}
      />
      <BulkDiscountDialog
        open={bulkOpen}
        kinds={[...new Set(credentials.map((c) => c.kind))]}
        onOpenChange={onBulkOpenChange}
        onApplied={() => {
          onBulkOpenChange(false);
          prices.reload();
        }}
      />
    </>
  );
}

function csvCell(value: string | number | null | undefined): string {
  const s = value == null ? "" : String(value);
  return /[",\n]/.test(s) ? `"${s.replace(/"/g, '""')}"` : s;
}

/** A CSV of the loaded price table (list vs internal, per line); built client-side from what is shown. */
function downloadPriceSheet(rows: ModelPriceRow[]) {
  const lines = [
    ["model", "served_by", "source", "discount_bps", "list_input_per_m", "list_output_per_m", "list_cache_write_per_m", "list_cache_read_per_m", "input_per_m", "output_per_m", "cache_write_per_m", "cache_read_per_m", "version", "effective_from"].join(","),
    ...rows.map((r) => {
      const price = r.price ?? r.list;
      return [
        r.model_public_id,
        r.served_by.map((s) => s.alias).join("; "),
        r.source,
        r.discount_bps ?? "",
        r.list?.input_per_m, r.list?.output_per_m, r.list?.cache_write_per_m, r.list?.cache_read_per_m,
        price?.input_per_m, price?.output_per_m, price?.cache_write_per_m, price?.cache_read_per_m,
        r.version, r.effective_from,
      ].map(csvCell).join(",");
    }),
  ];
  const url = URL.createObjectURL(new Blob([`${lines.join("\n")}\n`], { type: "text/csv" }));
  const a = document.createElement("a");
  a.href = url;
  a.download = "internal-prices.csv";
  a.click();
  URL.revokeObjectURL(url);
}
