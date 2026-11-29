import { useMemo, useState } from "react";
import { Link } from "@tanstack/react-router";
import { Search } from "lucide-react";
import {
  Button,
  Input,
  PageHeader,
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
} from "@tokamak/ui";
import { EmptyState, ErrorBanner, formatCompact, formatCurrency } from "@tokamak/analytics";

import { useLoaded, useOrgMembers } from "@/components/people/people-data";
import { CAPTURE_MODE_LABEL, captureService, type CaptureListQuery, type CaptureRow, type CaptureSummary } from "@/services/capture-service";
import { CaptureGate } from "./capture-gate";
import { CAPTURE_RANGES, clockTime, formatMs, initials, parseRange, parseTagList, personLabel, rangeWindow, rowMarkers, stopLabel, type CaptureRange } from "./capture-model";
import { CaptureRecordDrawer } from "./capture-record-drawer";
import { ExportDialog } from "./capture-export-dialog";
import { InsightsTabs, Pill, StatusPill, TagChips, TagInput } from "./capture-ui";
import { useCursorList } from "./use-cursor-list";

// Insights → Captured data: every recorded request of the active organization,
// newest first, filtered in the URL so a narrowed view is a link:
//
//   /insights/captures?q=gripper&tags=task:pick,exp-42&user=31&model=claude-opus-5-5&client=claude-code&status=error&range=7d
//   /insights/captures?record=<execution id>      — the record drawer open
//
// Search is Postgres full-text over the first user turn and the last assistant
// text. Opening a record is audit-logged by the server.

export type CapturesSearch = Record<string, string>;

const ANY = "__any";

export function CapturesPage({ search, onSearch }: { search: CapturesSearch; onSearch: (patch: Record<string, string | undefined>) => void }) {
  return (
    <div className="min-w-0 space-y-6">
      <CaptureGate>{(access) => <CapturesBody orgId={access.orgId} orgName={access.orgName} search={search} onSearch={onSearch} />}</CaptureGate>
    </div>
  );
}

function CapturesBody({ orgId, orgName, search, onSearch }: { orgId: number | undefined; orgName: string | undefined; search: CapturesSearch; onSearch: (patch: Record<string, string | undefined>) => void }) {
  const range = parseRange(search.range);
  const tags = useMemo(() => parseTagList(search.tags), [search.tags]);
  const window = useMemo(() => rangeWindow(range), [range]);
  const query: CaptureListQuery = useMemo(
    () => ({ q: search.q, tags, user_id: search.user, model: search.model, client: search.client, status: search.status === "ok" || search.status === "error" ? search.status : undefined, ...window }),
    [search.q, tags, search.user, search.model, search.client, search.status, window],
  );
  const key = orgId ? `captures:${orgId}:${JSON.stringify(query)}` : null;
  const list = useCursorList<CaptureRow, CaptureSummary | null>(key, async (cursor) => {
    const page = await captureService.list({ ...query, cursor });
    return { rows: page.rows, nextCursor: page.nextCursor, extra: page.summary };
  });
  // The summary covers the whole filter, so only the first page's is kept.
  const summary = list.extra;
  const overview = useLoaded(() => captureService.getOverview(), [orgId], Boolean(orgId));
  const members = useOrgMembers(orgId, true);
  const [exportOpen, setExportOpen] = useState(false);

  // Model and client options: every value in the window (the facets route),
  // plus anything on screen and the current choice.
  const facets = useLoaded(() => captureService.facets(), [orgId]);
  const seen = useMemo(() => {
    const model = new Set<string>(facets.data?.models ?? []);
    const client = new Set<string>(facets.data?.clients ?? []);
    for (const r of list.rows) {
      if (r.model_requested) model.add(r.model_requested);
      if (r.client_name) client.add(r.client_name);
    }
    if (search.model) model.add(search.model);
    if (search.client) client.add(search.client);
    return { model: [...model].sort(), client: [...client].sort() };
  }, [facets.data, list.rows, search.model, search.client]);

  const ov = overview.data;
  const description = ov
    ? `Every request and response recorded through Tokamak for ${orgName ?? "this organization"}. ${CAPTURE_MODE_LABEL[ov.settings.mode]} capture · retention ${ov.settings.retention_days} days · destination ${ov.destination_kind === "org" && ov.destination ? ov.destination.bucket : "platform bucket"}. Opening a record is audit-logged.`
    : "Every request and response recorded through Tokamak. Opening a record is audit-logged.";

  return (
    <>
      <PageHeader
        as="h1"
        title="Captured data"
        description={description}
        actions={
          <div className="flex flex-wrap gap-2">
            <Button asChild variant="outline" size="sm"><Link to="/insights/captures/sessions">Sessions</Link></Button>
            <Button size="sm" onClick={() => setExportOpen(true)}>Export dataset…</Button>
          </div>
        }
      />
      <InsightsTabs active="captures" captureOn />
      <Filters
        search={search}
        tags={tags}
        onSearch={onSearch}
        people={(members.data ?? []).map((m) => ({ value: String(m.user_id), label: m.email || m.name || `user ${m.user_id}` }))}
        models={seen.model}
        clients={seen.client}
      />
      <div className="grid grid-cols-2 gap-3 lg:grid-cols-4">
        <StatCard label="Matching records" value={summary ? formatCompact(summary.records) : "—"} hint={summary ? `in ${formatCompact(summary.sessions)} sessions` : undefined} loading={list.loading && !summary} />
        <StatCard label="Tokens" value={summary ? formatCompact(summary.prompt_tokens + summary.completion_tokens) : "—"} hint={summary ? `in ${formatCompact(summary.prompt_tokens)} · out ${formatCompact(summary.completion_tokens)}` : undefined} loading={list.loading && !summary} />
        <StatCard label="Cost" value={summary ? formatCurrency(summary.cost_usd) : "—"} hint="metered, not billing evidence" loading={list.loading && !summary} />
        <StatCard label="Failed / partial" value={summary ? formatCompact(summary.failed) : "—"} hint="kept as first-class rows" loading={list.loading && !summary} />
      </div>
      {list.error ? <ErrorBanner message={`Could not load captured records: ${list.error}`} onRetry={list.reload} /> : null}
      <CapturesTable rows={list.rows} loading={list.loading} onOpen={(id) => onSearch({ record: id })} />
      <div className="flex flex-wrap items-center justify-between gap-3 text-xs text-muted-foreground">
        <span>
          Showing {list.rows.length.toLocaleString("en-US")}{summary ? ` of ${summary.records.toLocaleString("en-US")}` : ""} · search uses the first user turn and last assistant text
        </span>
        {list.hasMore ? <Button variant="outline" size="sm" onClick={list.loadMore} disabled={list.loading}>{list.loading ? "Loading…" : "Load more"}</Button> : null}
      </div>
      <CaptureRecordDrawer executionId={search.record ?? null} onClose={() => onSearch({ record: undefined })} />
      <ExportDialog open={exportOpen} onOpenChange={setExportOpen} defaults={{ ...window, tags, userIds: search.user ? [search.user] : [] }} />
    </>
  );
}

function FilterSelect({ label, value, options, onChange }: { label: string; value: string | undefined; options: { value: string; label: string }[]; onChange: (v: string | undefined) => void }) {
  return (
    <Select value={value ?? ANY} onValueChange={(v) => onChange(v === ANY ? undefined : v)}>
      <SelectTrigger size="sm" aria-label={label} className="min-w-32">
        <span className="text-muted-foreground">{label}</span>
        <SelectValue />
      </SelectTrigger>
      <SelectContent>
        <SelectItem value={ANY}>Any</SelectItem>
        {options.map((o) => <SelectItem key={o.value} value={o.value}>{o.label}</SelectItem>)}
      </SelectContent>
    </Select>
  );
}

function Filters({ search, tags, onSearch, people, models, clients }: {
  search: CapturesSearch;
  tags: string[];
  onSearch: (patch: Record<string, string | undefined>) => void;
  people: { value: string; label: string }[];
  models: string[];
  clients: string[];
}) {
  return (
    <div className="flex flex-wrap items-center gap-2">
      <SearchBox key={search.q ?? ""} value={search.q ?? ""} onCommit={(q) => onSearch({ q: q || undefined, record: undefined })} />
      <TagInput value={tags} onChange={(next) => onSearch({ tags: next.join(",") || undefined, record: undefined })} placeholder="Tags…" ariaLabel="Filter by tag" className="min-h-8 min-w-48 py-0.5" />
      <FilterSelect label="Person" value={search.user} options={people} onChange={(v) => onSearch({ user: v, record: undefined })} />
      <FilterSelect label="Model" value={search.model} options={models.map((m) => ({ value: m, label: m }))} onChange={(v) => onSearch({ model: v, record: undefined })} />
      <FilterSelect label="Client" value={search.client} options={clients.map((c) => ({ value: c, label: c }))} onChange={(v) => onSearch({ client: v, record: undefined })} />
      <FilterSelect label="Status" value={search.status} options={[{ value: "ok", label: "Succeeded" }, { value: "error", label: "Failed" }]} onChange={(v) => onSearch({ status: v, record: undefined })} />
      <Select value={parseRange(search.range)} onValueChange={(v) => onSearch({ range: v === "24h" ? undefined : v, record: undefined })}>
        <SelectTrigger size="sm" aria-label="Time range"><SelectValue /></SelectTrigger>
        <SelectContent>
          {CAPTURE_RANGES.map((r) => <SelectItem key={r.value} value={r.value as CaptureRange}>{r.label}</SelectItem>)}
        </SelectContent>
      </Select>
    </div>
  );
}

/** The full-text box; remounted when the URL's q changes, so back/forward resets the draft. */
function SearchBox({ value, onCommit }: { value: string; onCommit: (q: string) => void }) {
  const [draft, setDraft] = useState(value);
  const commit = () => {
    if (value !== draft.trim()) onCommit(draft.trim());
  };
  return (
    <form
      className="relative min-w-60 flex-1 sm:max-w-sm"
      onSubmit={(e) => {
        e.preventDefault();
        commit();
      }}
    >
      <Search className="pointer-events-none absolute top-1/2 left-2.5 size-3.5 -translate-y-1/2 text-muted-foreground" aria-hidden />
      <Input value={draft} onChange={(e) => setDraft(e.target.value)} onBlur={commit} placeholder="Search prompts and answers…" aria-label="Search captured text" className="h-8 pl-8" />
    </form>
  );
}

export function CapturesTable({ rows, loading, onOpen, timeFormat = clockTime }: { rows: CaptureRow[]; loading: boolean; onOpen: (executionId: string) => void; timeFormat?: (iso: string) => string }) {
  if (!rows.length) {
    return loading ? <p role="status" className="text-sm text-muted-foreground">Loading captured records…</p> : <EmptyState title="No captured records match" description="Widen the time range or clear a filter. Records appear within a minute of the request." />;
  }
  return (
    <div className="overflow-x-auto rounded-xl border border-border bg-card">
      <Table>
        <TableHeader>
          <TableRow>
            <TableHead>Time</TableHead>
            <TableHead>Person</TableHead>
            <TableHead>Model</TableHead>
            <TableHead>Client</TableHead>
            <TableHead>Tags</TableHead>
            <TableHead>Status</TableHead>
            <TableHead className="text-right">Tokens in/out</TableHead>
            <TableHead className="text-right">Cost</TableHead>
            <TableHead className="text-right">Duration</TableHead>
            <TableHead>Stop</TableHead>
          </TableRow>
        </TableHeader>
        <TableBody>
          {rows.map((r) => {
            const person = personLabel(r);
            return (
              <TableRow
                key={r.execution_id}
                className="cursor-pointer"
                tabIndex={0}
                onClick={() => onOpen(r.execution_id)}
                onKeyDown={(e) => {
                  if (e.key === "Enter") onOpen(r.execution_id);
                }}
                aria-label={`Open record ${r.execution_id}`}
              >
                <TableCell className="font-mono text-xs tabular-nums">{timeFormat(r.created_at)}</TableCell>
                <TableCell>
                  <span className="flex items-center gap-2">
                    <span aria-hidden className="flex size-7 shrink-0 items-center justify-center rounded-full bg-muted text-[10px] font-semibold">{initials(person)}</span>
                    <span className="min-w-0">
                      <span className="block truncate text-sm">{person}</span>
                      {r.user_name && r.user_email ? <span className="block truncate text-xs text-muted-foreground">{r.user_name}</span> : null}
                    </span>
                  </span>
                </TableCell>
                <TableCell className="max-w-40 truncate font-mono text-xs" title={r.model_upstream ? `upstream ${r.model_upstream}` : undefined}>{r.model_requested || "—"}</TableCell>
                <TableCell className="text-sm">{r.client_name || "—"}</TableCell>
                <TableCell><TagChips tags={r.tags} max={3} /></TableCell>
                <TableCell>
                  <span className="flex flex-wrap gap-1">
                    <StatusPill status={r.status} />
                    {rowMarkers(r).map((m) => <Pill key={m} tone="warning">{m}</Pill>)}
                  </span>
                </TableCell>
                <TableCell className="text-right font-mono text-xs tabular-nums">{r.prompt_tokens || r.completion_tokens ? `${formatCompact(r.prompt_tokens)} / ${formatCompact(r.completion_tokens)}` : "—"}</TableCell>
                <TableCell className="text-right tabular-nums">{r.cost_usd == null ? "—" : formatCurrency(r.cost_usd)}</TableCell>
                <TableCell className="text-right tabular-nums">{formatMs(r.duration_ms)}</TableCell>
                <TableCell className="font-mono text-xs text-muted-foreground">{stopLabel(r)}</TableCell>
              </TableRow>
            );
          })}
        </TableBody>
      </Table>
    </div>
  );
}
