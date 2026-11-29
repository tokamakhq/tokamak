import { useMemo, useState } from "react";
import { Download } from "lucide-react";
import {
  Badge,
  Button,
  Select,
  SelectContent,
  SelectItem,
  SelectTrigger,
  SelectValue,
  StatCard,
  Table,
  TableBody,
  TableCell,
  TableHead,
  TableHeader,
  TableRow,
  ToggleGroup,
  ToggleGroupItem,
  toast,
} from "@tokamak/ui";
import { ErrorBanner, formatCompact } from "@tokamak/analytics";

import { errorMessage } from "@/components/capture/capture-access";
import { useCursorList } from "@/components/capture/use-cursor-list";
import { useLoaded } from "@/components/people/people-data";
import {
  guardrailService,
  type GuardrailAction,
  type GuardrailEvent,
  type GuardrailPolicySummary,
  type GuardrailStage,
} from "@/services/guardrail-service";
import { useGuardrailSettings, useOrgKeys } from "./guardrail-data";
import { ACTIONS, ACTION_LABEL, STAGE_SHORT, type OrgKeyOption } from "./guardrail-model";
import { ActionBadge, Callout } from "./guardrail-ui";

// Guardrails → Matches: one row per rule match, newest first, with the window
// and filters, the window's counters, false-positive marks and a CSV export.
// Matched text is never stored unless the organization turned on content
// logging, so the Sample column is usually empty. Matches are never billing
// evidence: cost stays on usage.

const ALL = "__all__";
const PAGE = 50;
const DAYS: { value: string; label: string }[] = [
  { value: "1", label: "24 h" },
  { value: "7", label: "7 days" },
  { value: "30", label: "30 days" },
];

interface Filters {
  days: number;
  policy: string;
  action: GuardrailAction | "";
  stage: GuardrailStage | "";
  key: string;
}

export function MatchesTab({ orgId, policies }: { orgId: number; policies: GuardrailPolicySummary[] }) {
  const [f, setF] = useState<Filters>({ days: 7, policy: "", action: "", stage: "", key: "" });
  const set = (p: Partial<Filters>) => setF((x) => ({ ...x, ...p }));
  const query = { days: f.days, policy_id: f.policy, action: f.action, stage: f.stage, api_key_id: f.key };
  const listKey = JSON.stringify([orgId, query]);
  const list = useCursorList<GuardrailEvent>(listKey, async (cursor) => {
    const page = await guardrailService.events({ ...query, before: cursor ?? undefined, limit: PAGE });
    return { rows: page.events, nextCursor: page.nextCursor };
  });
  const stats = useLoaded(() => guardrailService.stats(f.days), [orgId, f.days]);
  const keys = useOrgKeys(orgId);
  const settings = useGuardrailSettings(orgId);
  // False-positive marks made on this list, keyed by the list they belong to.
  const [marks, setMarks] = useState<{ key: string; byId: Record<string, boolean> }>({ key: listKey, byId: {} });
  const marked = marks.key === listKey ? marks.byId : {};
  const [busy, setBusy] = useState<string | null>(null);
  const [exporting, setExporting] = useState(false);
  const keyById = useMemo(() => new Map((keys.data ?? []).map((k) => [k.id, k])), [keys.data]);

  const toggleFalsePositive = async (ev: GuardrailEvent, on: boolean) => {
    setBusy(ev.id);
    try {
      if (on) await guardrailService.markFalsePositive(ev.id);
      else await guardrailService.unmarkFalsePositive(ev.id);
      setMarks((m) => ({ key: listKey, byId: { ...(m.key === listKey ? m.byId : {}), [ev.id]: on } }));
      stats.reload();
    } catch (err) {
      toast.error(errorMessage(err, "The mark could not be saved."));
    } finally {
      setBusy(null);
    }
  };
  const exportCsv = async () => {
    setExporting(true);
    try {
      const { blob, filename } = await guardrailService.exportEvents(query);
      const url = URL.createObjectURL(blob);
      const a = document.createElement("a");
      a.href = url;
      a.download = filename;
      document.body.appendChild(a);
      a.click();
      a.remove();
      setTimeout(() => URL.revokeObjectURL(url), 1000);
    } catch (err) {
      toast.error(errorMessage(err, "The export failed."));
    } finally {
      setExporting(false);
    }
  };

  const s = stats.data;
  const top = s?.top_rules?.[0];
  const logging = settings.data?.settings.log_matched_content;

  return (
    <>
      <div className="flex flex-wrap items-center gap-2">
        <ToggleGroup type="single" variant="segmented" size="sm" value={String(f.days)} onValueChange={(v) => v && set({ days: Number(v) })} aria-label="Window">
          {DAYS.map((d) => <ToggleGroupItem key={d.value} value={d.value}>{d.label}</ToggleGroupItem>)}
        </ToggleGroup>
        <FilterSelect label="Policy" value={f.policy} onChange={(v) => set({ policy: v })} options={policies.map((p) => ({ value: p.id, label: p.name }))} />
        <FilterSelect label="Action" value={f.action} onChange={(v) => set({ action: v as GuardrailAction | "" })} options={ACTIONS.map((a) => ({ value: a, label: ACTION_LABEL[a] }))} />
        <FilterSelect label="Stage" value={f.stage} onChange={(v) => set({ stage: v as GuardrailStage | "" })} options={[{ value: "input", label: "Input" }, { value: "output", label: "Output" }]} />
        {keys.data?.length ? <FilterSelect label="Key" value={f.key} onChange={(v) => set({ key: v })} options={keys.data.map((k) => ({ value: k.id, label: k.name }))} /> : null}
        <Button className="ml-auto" size="sm" variant="outline" disabled={exporting} onClick={() => void exportCsv()}>
          <Download aria-hidden /> {exporting ? "Exporting…" : "Export CSV"}
        </Button>
      </div>

      {stats.error ? <ErrorBanner message={`Could not load the counters: ${stats.error}`} onRetry={stats.reload} /> : null}
      <div className="grid grid-cols-2 gap-3 lg:grid-cols-4">
        <StatCard label="Matches" value={s ? formatCompact(s.total) : "—"} hint={`last ${f.days === 1 ? "24 hours" : `${f.days} days`}`} loading={stats.loading && !s} />
        <StatCard label="Blocked requests" value={s ? formatCompact(s.blocked_requests) : "—"} hint="not sent to a provider, not charged" tone={s?.blocked_requests ? "destructive" : "default"} loading={stats.loading && !s} />
        <StatCard
          label="Top rule"
          value={top ? <span className="font-mono text-base">{top.rule_id}{top.entity ? ` · ${top.entity}` : ""}</span> : "—"}
          hint={top ? `${top.count.toLocaleString("en-US")} matches · ${top.policy}` : "no matches"}
          loading={stats.loading && !s}
        />
        <StatCard label="False positives" value={s ? formatCompact(s.false_positives) : "—"} hint="marked by admins" loading={stats.loading && !s} />
      </div>

      {list.error ? <ErrorBanner message={`Could not load matches: ${list.error}`} onRetry={list.reload} /> : null}
      <div className="overflow-x-auto rounded-lg border border-border">
        <Table>
          <TableHeader>
            <TableRow>
              <TableHead>Time (UTC)</TableHead>
              <TableHead>Policy</TableHead>
              <TableHead>Rule · entity</TableHead>
              <TableHead>Action</TableHead>
              <TableHead>Stage</TableHead>
              <TableHead>Where</TableHead>
              <TableHead>Key</TableHead>
              <TableHead>Member</TableHead>
              <TableHead>Client</TableHead>
              <TableHead>Sample</TableHead>
              <TableHead><span className="sr-only">False positive</span></TableHead>
            </TableRow>
          </TableHeader>
          <TableBody>
            {list.rows.map((ev) => {
              const fp = marked[ev.id] ?? ev.false_positive;
              return (
                <TableRow key={ev.id} className={fp ? "text-muted-foreground" : undefined}>
                  <TableCell className="whitespace-nowrap font-mono text-xs" title={ev.created_at}>{utc(ev.created_at)}</TableCell>
                  <TableCell className="font-mono text-xs">{ev.policy}<span className="text-muted-foreground"> v{ev.policy_version}</span></TableCell>
                  <TableCell className="text-sm">{ev.rule_id}{ev.entity ? ` · ${ev.entity}` : ""}{ev.match_count > 1 ? <span className="text-muted-foreground"> ×{ev.match_count}</span> : null}</TableCell>
                  <TableCell><ActionBadge action={ev.action} /></TableCell>
                  <TableCell>{STAGE_SHORT[ev.stage]}</TableCell>
                  <TableCell className="max-w-40 truncate font-mono text-xs" title={ev.path}>{ev.path || "—"}</TableCell>
                  <TableCell className="font-mono text-xs">{keyLabel(ev, keyById)}</TableCell>
                  <TableCell className="text-xs">{memberLabel(ev, keyById)}</TableCell>
                  <TableCell className="text-xs">{ev.client || "—"}</TableCell>
                  <TableCell className="max-w-48 truncate font-mono text-xs" title={ev.sample}>{ev.sample || "—"}</TableCell>
                  <TableCell className="text-right">
                    {fp ? (
                      <span className="inline-flex items-center gap-1.5">
                        <Badge variant="outline" className="bg-muted text-[11px] text-muted-foreground">False positive</Badge>
                        <Button size="xs" variant="link" disabled={busy === ev.id} onClick={() => void toggleFalsePositive(ev, false)}>Unmark</Button>
                      </span>
                    ) : (
                      <Button size="xs" variant="link" disabled={busy === ev.id} onClick={() => void toggleFalsePositive(ev, true)}>Mark false positive</Button>
                    )}
                  </TableCell>
                </TableRow>
              );
            })}
            {!list.loading && list.rows.length === 0 && !list.error ? (
              <TableRow>
                <TableCell colSpan={11} className="py-8 text-center text-sm text-muted-foreground">No matches in this window.</TableCell>
              </TableRow>
            ) : null}
          </TableBody>
        </Table>
      </div>
      <div className="flex items-center justify-center">
        {list.loading ? <p role="status" className="text-sm text-muted-foreground">Loading matches…</p> : list.hasMore ? <Button size="sm" variant="outline" onClick={list.loadMore}>Load more</Button> : null}
      </div>
      {settings.data && !logging ? (
        <Callout tone="muted" title="Content logging is off">
          Only the rule, entity, location and action are kept for {settings.data.settings.retention_days} days. Turn on “Log matched content” in Settings to keep a redacted excerpt of each match.
        </Callout>
      ) : null}
    </>
  );
}

function FilterSelect({ label, value, onChange, options }: { label: string; value: string; onChange: (v: string) => void; options: { value: string; label: string }[] }) {
  return (
    <Select value={value || ALL} onValueChange={(v) => onChange(v === ALL ? "" : v)}>
      <SelectTrigger size="sm" className="min-w-32" aria-label={label}>
        <SelectValue />
      </SelectTrigger>
      <SelectContent>
        <SelectItem value={ALL}>{label}: all</SelectItem>
        {options.map((o) => <SelectItem key={o.value} value={o.value}>{o.label}</SelectItem>)}
      </SelectContent>
    </Select>
  );
}

/** "10-02 09:41:07" in UTC. */
function utc(iso: string): string {
  const d = new Date(iso);
  if (Number.isNaN(d.getTime())) return iso;
  return d.toISOString().slice(5, 19).replace("T", " ");
}

function keyLabel(ev: GuardrailEvent, keys: Map<string, OrgKeyOption>): string {
  if (!ev.api_key_id) return "—";
  return keys.get(ev.api_key_id)?.name ?? ev.api_key_id;
}

function memberLabel(ev: GuardrailEvent, keys: Map<string, OrgKeyOption>) {
  const k = ev.api_key_id ? keys.get(ev.api_key_id) : undefined;
  if (k?.ownerEmail && (!ev.user_id || String(k.ownerUserId) === ev.user_id)) return k.ownerEmail;
  if (ev.user_id) return <span className="font-mono">{ev.user_id}</span>;
  return <span className="text-muted-foreground">service account</span>;
}
