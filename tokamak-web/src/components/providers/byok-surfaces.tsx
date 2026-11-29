import { Link } from "@tanstack/react-router";
import { KeyRound, List, Terminal, WalletCards } from "lucide-react";
import { Button } from "@tokamak/ui";
import { AgentBadge, KpiTile, Panel, formatCurrency, formatInt, formatPercent, parseNumber } from "@tokamak/analytics";

import { CodeBlock, CopyButton } from "@/components/common/code-block";
import { isByokDisabled, isForbidden, byokService, type MemberProviderModel, type Precedence } from "@/services/byok-service";
import { useByokAccess, useByokLoad, useByokUsage } from "./byok-hooks";
import { PROVIDERS_HREF } from "@/components/workspace/nav-model";
import { claudeCodeEnvLines, formatInOut, kindMeta, modelFallsBack, modelTail } from "./byok-model";
import { Callout, Cell, DataTable, ModelCell, Pill, Row, SOURCE_COLOR, ShareBar } from "./byok-ui";

// BYOK's footprint on pages it does not own: billing, budgets, the setup
// guide and Insights. Each renders nothing unless the active organization has
// `byok` on and the caller may read what it shows, so the host page is
// unchanged for everybody else.

/** Billing & credits (mock 10): where key-served traffic is billed, and what reached the credit. */
export function ByokBillingSection() {
  const access = useByokAccess();
  const show = access.enabled && access.canViewUsage;
  const usage = useByokUsage(access.orgId, 30, show);
  if (!show || isByokDisabled(usage.error) || isForbidden(usage.error)) return null;
  const rows = usage.data?.by_source ?? [];
  const sum = (source: string) => {
    const of = rows.filter((r) => r.source === source);
    return {
      requests: of.reduce((n, r) => n + r.requests, 0),
      cost: of.reduce((n, r) => n + parseNumber(r.usage_cost_usd), 0),
      charged: of.reduce((n, r) => n + parseNumber(r.charged_usd), 0),
      aliases: [...new Set(of.map((r) => r.alias).filter(Boolean))] as string[],
    };
  };
  const tokamak = sum("tokamak");
  const keys = sum("org_key");
  const fallback = sum("org_key_fallback");
  const listValue = parseNumber(usage.data?.totals.via_keys_list_value_usd ?? "0");
  return (
    <div className="space-y-6" data-testid="byok-billing">
      <div className="grid grid-cols-1 gap-3 sm:grid-cols-2" data-testid="byok-billing-kpis">
        <KpiTile
          label="Via your keys"
          loading={!usage.data}
          value={formatCurrency(keys.charged)}
          hint={`${formatInt(keys.requests)} requests · internal value ${formatCurrency(keys.cost)} · 30 days`}
          className="border-l-[3px] border-l-[color:var(--palette-blue)]"
        />
        <KpiTile label="Platform fee" value="0%" hint="On requests your keys serve · not charged" />
      </div>
      <Callout
        tone="info"
        title="Your provider keys are billed by your providers"
        actions={
          <Button size="sm" variant="outline" asChild>
            <Link to={PROVIDERS_HREF}><KeyRound aria-hidden /> Manage providers</Link>
          </Button>
        }
      >
        Requests served by {keys.aliases.length ? keys.aliases.join(" and ") : "your organization's keys"} appear on your provider invoices, not here. Tokamak only charges for requests it serves — including fallback when your key fails.
      </Callout>
      <Panel
        title={<span className="inline-flex items-center gap-1.5"><WalletCards className="size-4" aria-hidden />Charges by source · last 30 days</span>}
        description="What reached your credit"
        bodyClassName="p-0"
      >
        {usage.error ? (
          <p role="alert" className="p-4 text-sm text-destructive">The split by source could not be loaded.</p>
        ) : !usage.data ? (
          <p role="status" className="p-4 text-sm text-muted-foreground">Loading…</p>
        ) : (
          <DataTable data-testid="byok-billing-sources" head={[{ label: "Source" }, { label: "Requests", right: true }, { label: "Usage cost", right: true }, { label: "Charged", right: true }, { label: <span className="sr-only">Notes</span> }]}>
            <Row>
              <Cell><ModelCell name="Tokamak capacity" sub="list price" color={SOURCE_COLOR.tokamak} /></Cell>
              <Cell right>{formatInt(tokamak.requests)}</Cell>
              <Cell right>{formatCurrency(tokamak.cost)}</Cell>
              <Cell right>{formatCurrency(tokamak.charged)}</Cell>
              <Cell />
            </Row>
            <Row>
              <Cell><ModelCell name="Fallback from your keys" sub={fallback.aliases.length ? `${fallback.aliases.join(", ")} failed` : "list price when your key fails"} color={SOURCE_COLOR.org_key_fallback} /></Cell>
              <Cell right>{formatInt(fallback.requests)}</Cell>
              <Cell right>{formatCurrency(fallback.cost)}</Cell>
              <Cell right>{formatCurrency(fallback.charged)}</Cell>
              <Cell>
                {fallback.requests > 0 && (
                  <Button size="sm" variant="outline" asChild><Link to={PROVIDERS_HREF}>Fix key</Link></Button>
                )}
              </Cell>
            </Row>
            <Row>
              <Cell><ModelCell name="Your keys" sub={keys.aliases.join(", ") || "internal price"} color={SOURCE_COLOR.org_key} /></Cell>
              <Cell right>{formatInt(keys.requests)}</Cell>
              <Cell right>{formatCurrency(keys.cost)}</Cell>
              <Cell right>{formatCurrency(keys.charged)}</Cell>
              <Cell>{keys.charged === 0 ? <Pill tone="green">Not charged</Pill> : <Pill>Platform fee</Pill>}</Cell>
            </Row>
            <Row data-testid="byok-billing-fee">
              <Cell><ModelCell name="Platform fee on your keys" sub={`0% of list value ${formatCurrency(listValue)}`} color="var(--muted-foreground)" /></Cell>
              <Cell right>—</Cell>
              <Cell right>—</Cell>
              <Cell right>{formatCurrency(0)}</Cell>
              <Cell />
            </Row>
          </DataTable>
        )}
      </Panel>
    </div>
  );
}

/** Budgets & limits (mock 11): budgets see key-served traffic at the internal price. */
export function ByokBudgetsCallout() {
  const access = useByokAccess();
  if (!access.enabled) return null;
  return (
    <Callout tone="info" title="Budgets count requests served by your own keys at your internal price" data-testid="byok-budgets-callout">
      So a team cannot bypass its budget by routing through a provider key.
    </Callout>
  );
}

function servedPill(model: MemberProviderModel, precedence: Precedence) {
  if (model.status === "active") return <Pill tone="blue">Your key</Pill>;
  return modelFallsBack(model, precedence) ? <Pill tone="amber">Tokamak (fallback)</Pill> : <Pill tone="red">Unavailable</Pill>;
}

/**
 * Setup guide (mock 12): the models the organization's keys serve, and the
 * template's Claude Code tier defaults. Model ids stay Tokamak ids, so a tool
 * needs no change; the lines are for configuring Claude Code by hand.
 */
export function ByokSetupCards({ cli }: { cli: string }) {
  const access = useByokAccess();
  const models = useByokLoad(access.enabled && access.orgId ? `setup-models:${access.orgId}` : null, byokService.memberModels);
  const data = models.data;
  if (!access.enabled || !data || !data.byok_enabled || data.models.length === 0) return null;
  const anthropic = data.models.filter((m) => m.kind === "anthropic");
  const openai = data.models.filter((m) => m.kind === "openai");
  const kinds = [...new Set(data.models.filter((m) => m.status === "active").map((m) => kindMeta(m.kind).label))];
  const envLines = claudeCodeEnvLines(anthropic);
  const anthropicKey = anthropic[0];
  const codexModel =
    openai.find((m) => m.codex_default && m.status === "active") ??
    openai.find((m) => m.status === "active") ??
    openai[0];
  const route = data.precedence === "org_only" ? "your key only" : data.precedence === "platform_first" ? "Tokamak first, your key as the fallback" : "your key first, Tokamak fallback";
  const claude = anthropicKey
    ? [`# Claude Code through Tokamak, served by ${anthropicKey.alias} (${route})`, `${cli} launch claude`, ...(envLines.length ? ["", "# Template defaults, if you configure Claude Code by hand:", ...envLines] : [])].join("\n")
    : null;
  const codexNote =
    codexModel && codexModel.status !== "active"
      ? data.precedence === "org_only"
        ? [`# ${codexModel.alias} is ${codexModel.status} — requests fail until an admin rotates it.`]
        : [`# ${codexModel.alias} is ${codexModel.status} — requests fall back to Tokamak at list price.`]
      : [];
  const codex = codexModel ? [`# Codex through Tokamak, served by ${codexModel.alias}`, `${cli} launch codex --model ${codexModel.model_public_id}`, ...codexNote].join("\n") : null;
  return (
    <section className="min-w-0 space-y-4" data-testid="byok-setup">
      {kinds.length > 0 && (
        <Callout tone="primary" title={`Your org routes ${kinds.join(" and ")} models through its own key`}>
          Model ids stay Tokamak ids, so nothing changes in your tool. The template picked these defaults; admins can change them under Providers.
        </Callout>
      )}
      {claude && (
        <Panel title={<span className="inline-flex items-center gap-1.5"><Terminal className="size-4" aria-hidden />Claude Code</span>} description="Tier defaults from your organization's template" actions={<CopyButton text={claude} />}>
          <CodeBlock copyable={false}>{claude}</CodeBlock>
        </Panel>
      )}
      {codex && (
        <Panel title={<span className="inline-flex items-center gap-1.5"><Terminal className="size-4" aria-hidden />Codex</span>} description="Served by your organization's OpenAI key" actions={<CopyButton text={codex} />}>
          <CodeBlock copyable={false}>{codex}</CodeBlock>
        </Panel>
      )}
      <Panel title={<span className="inline-flex items-center gap-1.5"><List className="size-4" aria-hidden />Models your org can use</span>} description="Tokamak ids · where each is served" bodyClassName="p-0">
        <DataTable data-testid="byok-setup-models" head={[{ label: "Model" }, { label: "Served by" }, { label: "Your price in / out", right: true }]}>
          {data.models.map((m) => (
            <Row key={`${m.model_public_id}-${m.alias}`}>
              <Cell><ModelCell name={modelTail(m.model_public_id)} sub={m.model_public_id} /></Cell>
              <Cell>{servedPill(m, data.precedence)}</Cell>
              <Cell right className="whitespace-nowrap">{m.price ? formatInOut(m.price) : "list"}</Cell>
            </Row>
          ))}
        </DataTable>
      </Panel>
    </section>
  );
}

/**
 * Insights (mock 13): the share of metered requests the organization's keys
 * served. One strip above the workspace; cost there already uses the
 * internal price for key-served requests.
 */
export function ByokInsightsStrip({ days }: { days: number }) {
  const access = useByokAccess();
  const show = access.enabled && access.canViewUsage;
  const usage = useByokUsage(access.orgId, days, show);
  const t = usage.data?.totals;
  if (!show || !t || t.requests_via_keys === 0) return null;
  const members = (usage.data?.by_member ?? []).filter((m) => m.requests > 0).slice(0, 8);
  return (
    <div className="space-y-3" data-testid="byok-insights">
      <div
        className="flex flex-wrap items-baseline gap-x-6 gap-y-1 rounded-xl border border-l-[3px] border-border border-l-[color:var(--palette-blue)] bg-card px-4 py-3"
        data-testid="byok-insights-share"
      >
        <p className="text-xs font-medium uppercase tracking-wide text-muted-foreground">Your-key share</p>
        <p className="text-lg font-semibold tabular-nums">{formatPercent(t.requests_total ? t.requests_via_keys / t.requests_total : 0)}</p>
        <p className="text-xs text-muted-foreground">
          of metered requests · {formatCurrency(t.tokamak_usd)} Tokamak · {formatCurrency(t.via_keys_cost_usd)} your keys at internal price · last {days} {days === 1 ? "day" : "days"}
        </p>
      </div>
      {members.length > 0 && (
        <Panel title="Your-key share by member" description="Most metered cost first · cost uses your internal price for your-key requests" bodyClassName="p-0">
          <DataTable data-testid="byok-insights-members" head={[{ label: "Member" }, { label: "Requests", right: true }, { label: "Metered cost", right: true }, { label: "Via your key" }]}>
            {members.map((m) => {
              const share = m.requests ? m.via_key_requests / m.requests : 0;
              return (
                <Row key={m.user_id}>
                  <Cell>
                    {m.principal_kind === "agent" ? (
                      <span className="inline-flex items-center gap-1.5">{m.name || `Agent ${m.user_id}`}<AgentBadge /></span>
                    ) : m.email || (m.user_id === "0" ? "Service accounts" : `Member ${m.user_id}`)}
                  </Cell>
                  <Cell right>{formatInt(m.requests)}</Cell>
                  <Cell right>{formatCurrency(m.usage_cost_usd)}</Cell>
                  <Cell className="min-w-[160px]"><ShareBar share={share} color={SOURCE_COLOR.org_key} /></Cell>
                </Row>
              );
            })}
          </DataTable>
        </Panel>
      )}
    </div>
  );
}
