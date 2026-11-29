import { KeyRound, BarChart3 } from "lucide-react";
import { Bar, BarChart, CartesianGrid, ResponsiveContainer, Tooltip, XAxis, YAxis } from "recharts";
import { EmptyState, ErrorBanner, KpiTile, Panel, formatCurrency, formatCurrencyCompact, formatInt, formatPercent, parseNumber } from "@tokamak/analytics";

import { isForbidden } from "@/services/byok-service";
import { errorMessage, useByokUsage } from "./byok-hooks";
import { formatShortDate, modelTail, sourceRowLabel } from "./byok-model";
import { Cell, DataTable, ModelCell, Pill, Row, SOURCE_COLOR, ShareBar } from "./byok-ui";

const SERIES = [
  { key: "tokamak", label: "Billed by Tokamak", color: SOURCE_COLOR.tokamak },
  { key: "org_key", label: "Your keys · internal price", color: SOURCE_COLOR.org_key },
  { key: "fallback", label: "Fallback · charged at list", color: SOURCE_COLOR.org_key_fallback },
] as const;

/**
 * Who served the organization's requests (mock 09): usage cost at the
 * internal price for key-served requests and list price for the rest, next to
 * the one wallet figure — "Charged by Tokamak".
 */
export function CredentialSourcePanel({ orgId, days }: { orgId: number; days: number }) {
  const usage = useByokUsage(orgId, days);
  if (usage.error) {
    return isForbidden(usage.error) ? (
      <EmptyState title="Credential source needs billing or admin access" description="The split by credential source is available to organization owners, admins and billing administrators." />
    ) : (
      <ErrorBanner message={errorMessage(usage.error, "Could not load usage by credential source.")} onRetry={usage.reload} />
    );
  }
  const data = usage.data;
  const t = data?.totals;
  const loading = !data;
  const chargedForKeys = (data?.by_source ?? []).filter((r) => r.source === "org_key").reduce((sum, r) => sum + parseNumber(r.charged_usd), 0);
  const invalidKeys = new Set((data?.by_source ?? []).filter((r) => r.source === "org_key_fallback").map((r) => r.credential_id ?? r.alias ?? "")).size;
  const totalCost = (data?.by_source ?? []).reduce((sum, r) => sum + parseNumber(r.usage_cost_usd), 0);
  const chart = (data?.daily ?? []).map((d) => ({
    label: formatShortDate(`${d.date}T12:00:00Z`),
    tokamak: parseNumber(d.tokamak_usd),
    org_key: parseNumber(d.org_key_usd),
    fallback: parseNumber(d.fallback_usd),
  }));

  return (
    <div className="space-y-6" data-testid="byok-credential-source">
      <div className="grid grid-cols-1 gap-3 min-[400px]:grid-cols-2 md:grid-cols-3 xl:grid-cols-5">
        <KpiTile label="Usage cost" loading={loading} value={t ? formatCurrency(t.usage_cost_usd) : "—"} hint={`all traffic · ${days} ${days === 1 ? "day" : "days"}`} spark={chart.map((d) => d.tokamak + d.org_key + d.fallback)} sparkColor="var(--primary)" />
        <KpiTile label="Charged by Tokamak" loading={loading} value={t ? formatCurrency(t.charged_usd) : "—"} hint={t ? `incl. ${formatCurrency(t.fallback_usd)} fallback` : undefined} className="border-l-[3px] border-l-[color:var(--chart-1)]" />
        <KpiTile label="Via your keys" loading={loading} value={t ? formatCurrency(t.via_keys_cost_usd) : "—"} hint={`internal price · ${formatCurrency(chargedForKeys)} charged`} className="border-l-[3px] border-l-[color:var(--palette-blue)]" />
        <KpiTile
          label="Your-key share"
          loading={loading}
          value={t ? formatPercent(t.requests_total ? t.requests_via_keys / t.requests_total : 0) : "—"}
          hint={t ? `${formatInt(t.requests_via_keys)} of ${formatInt(t.requests_total)} requests` : undefined}
          className="border-l-[3px] border-l-[color:var(--palette-blue)]"
        />
        <KpiTile
          label="Fallback rate"
          loading={loading}
          value={t ? formatPercent(t.requests_total ? t.fallback_requests / t.requests_total : 0, 2) : "—"}
          hint={t ? `${formatInt(t.fallback_requests)} requests${invalidKeys ? ` · ${invalidKeys} ${invalidKeys === 1 ? "key" : "keys"} failed` : ""}` : undefined}
          className="border-l-[3px] border-l-[color:var(--palette-amber)]"
        />
      </div>

      <Panel title="Usage cost by source" description="Daily · stacked" data-testid="byok-source-chart">
        <div className="mb-2 flex flex-wrap gap-4">
          {SERIES.map((s) => (
            <span key={s.key} className="inline-flex items-center gap-1.5 text-xs">
              <span aria-hidden className="inline-block size-2 rounded-sm" style={{ background: s.color }} />
              {s.label}
            </span>
          ))}
        </div>
        {loading ? (
          <p role="status" className="h-[240px] text-sm text-muted-foreground">Loading…</p>
        ) : chart.length === 0 ? (
          <EmptyState title="No requests in this window" />
        ) : (
          <div className="h-[240px]">
            <ResponsiveContainer width="100%" height="100%">
              <BarChart data={chart} margin={{ top: 8, right: 8, bottom: 0, left: 0 }}>
                <CartesianGrid vertical={false} strokeDasharray="3 3" stroke="var(--border)" />
                <XAxis dataKey="label" tickLine={false} axisLine={false} tick={{ fontSize: 11, fill: "var(--muted-foreground)" }} />
                <YAxis tickLine={false} axisLine={false} width={56} tick={{ fontSize: 11, fill: "var(--muted-foreground)" }} tickFormatter={(v: number) => formatCurrencyCompact(v)} />
                <Tooltip cursor={{ fill: "var(--muted)" }} content={<SourceTooltip />} />
                {SERIES.map((s, i) => (
                  <Bar key={s.key} dataKey={s.key} name={s.label} stackId="cost" fill={s.color} radius={i === SERIES.length - 1 ? [2, 2, 0, 0] : undefined} isAnimationActive={false} />
                ))}
              </BarChart>
            </ResponsiveContainer>
          </div>
        )}
      </Panel>

      <Panel
        title={<span className="inline-flex items-center gap-1.5"><KeyRound className="size-4" aria-hidden />Cost by credential source</span>}
        description="Who served each request · internal price for your keys, list price for Tokamak"
        bodyClassName="p-0"
      >
        <DataTable data-testid="byok-by-source" head={[{ label: "Source" }, { label: "Requests", right: true }, { label: "Usage cost", right: true }, { label: "Charged by Tokamak", right: true }, { label: "Share of cost" }]}>
          {(data?.by_source ?? []).map((r, i) => {
            const label = sourceRowLabel(r);
            const color = SOURCE_COLOR[r.source] ?? "var(--muted-foreground)";
            return (
              <Row key={`${r.source}-${r.credential_id ?? i}`}>
                <Cell><ModelCell name={label.name} sub={label.sub} color={color} /></Cell>
                <Cell right>{formatInt(r.requests)}</Cell>
                <Cell right>{formatCurrency(r.usage_cost_usd)}</Cell>
                <Cell right>{formatCurrency(r.charged_usd)}</Cell>
                <Cell className="min-w-[160px]"><ShareBar share={totalCost ? parseNumber(r.usage_cost_usd) / totalCost : 0} color={color} /></Cell>
              </Row>
            );
          })}
        </DataTable>
        {data && data.by_source.length === 0 && <p className="p-4 text-sm text-muted-foreground">No requests in this window.</p>}
      </Panel>

      <Panel
        title={<span className="inline-flex items-center gap-1.5"><BarChart3 className="size-4" aria-hidden />Top models</span>}
        description="List value vs your internal price vs what Tokamak charged"
        bodyClassName="p-0"
      >
        <DataTable data-testid="byok-top-models" head={[{ label: "Model" }, { label: "Served by" }, { label: "Requests", right: true }, { label: "List value", right: true }, { label: "Usage cost", right: true }, { label: "Charged", right: true }]}>
          {(data?.top_models ?? []).map((m) => (
            <Row key={m.model}>
              <Cell><ModelCell name={modelTail(m.model)} sub={m.model} color={m.served_by === "org_key" ? SOURCE_COLOR.org_key : m.served_by === "tokamak" ? SOURCE_COLOR.tokamak : "var(--muted-foreground)"} /></Cell>
              <Cell>{m.served_by === "org_key" ? <Pill tone="blue">Your key</Pill> : m.served_by === "tokamak" ? <Pill tone="primary">Tokamak</Pill> : <Pill>Mixed</Pill>}</Cell>
              <Cell right>{formatInt(m.requests)}</Cell>
              <Cell right>{formatCurrency(m.list_value_usd)}</Cell>
              <Cell right>{formatCurrency(m.usage_cost_usd)}</Cell>
              <Cell right>{formatCurrency(m.charged_usd)}</Cell>
            </Row>
          ))}
        </DataTable>
        {data && data.top_models.length === 0 && <p className="p-4 text-sm text-muted-foreground">No requests in this window.</p>}
      </Panel>
    </div>
  );
}

// recharts injects active/payload/label; styled like the analytics tooltip.
function SourceTooltip({ active, payload, label }: { active?: boolean; payload?: { dataKey?: string | number; value?: number | string; color?: string; fill?: string }[]; label?: string }) {
  if (!active || !payload?.length) return null;
  const total = payload.reduce((sum, p) => sum + (Number(p.value) || 0), 0);
  return (
    <div className="min-w-[180px] rounded-lg border border-border bg-popover px-3 py-2 text-xs text-popover-foreground shadow-md">
      <div className="mb-1.5 font-medium text-foreground">{label}</div>
      <ul className="space-y-1">
        {payload.map((p) => {
          const series = SERIES.find((s) => s.key === p.dataKey);
          return (
            <li key={String(p.dataKey)} className="flex items-center justify-between gap-4">
              <span className="flex items-center gap-1.5 text-muted-foreground">
                <span aria-hidden className="inline-block size-2 rounded-sm" style={{ background: p.fill ?? p.color }} />
                {series?.label ?? String(p.dataKey)}
              </span>
              <span className="font-medium tabular-nums">{formatCurrency(Number(p.value) || 0)}</span>
            </li>
          );
        })}
      </ul>
      <div className="mt-1.5 flex items-center justify-between gap-4 border-t border-border pt-1.5">
        <span className="text-muted-foreground">Total</span>
        <span className="font-semibold tabular-nums">{formatCurrency(total)}</span>
      </div>
    </div>
  );
}
