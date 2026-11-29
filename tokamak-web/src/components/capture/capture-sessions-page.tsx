import { useMemo } from "react";
import { Link, useNavigate } from "@tanstack/react-router";
import { Button, PageHeader, Select, SelectContent, SelectItem, SelectTrigger, SelectValue, Table, TableBody, TableCell, TableHead, TableHeader, TableRow } from "@tokamak/ui";
import { EmptyState, ErrorBanner, formatCompact, formatCurrency } from "@tokamak/analytics";

import type { SessionRow } from "@/services/capture-service";
import { captureService } from "@/services/capture-service";
import { CaptureGate } from "./capture-gate";
import { CAPTURE_RANGES, parseRange, parseTagList, personLabel, rangeWindow, shortDateTime, type CaptureRange } from "./capture-model";
import { InsightsTabs, TagChips, TagInput } from "./capture-ui";
import { SessionOutcome } from "./capture-session-page";
import { useCursorList } from "./use-cursor-list";

// Insights → Captured data → Sessions (/insights/captures/sessions): captured
// records grouped by (person, client session), with their post-hoc labels.
// Filters live in the URL: ?tags=a,b&user=31&range=7d&q=…

export function CaptureSessionsPage({ search, onSearch }: { search: Record<string, string>; onSearch: (patch: Record<string, string | undefined>) => void }) {
  return (
    <div className="min-w-0 space-y-6">
      <CaptureGate>{(access) => <SessionsBody orgId={access.orgId} search={search} onSearch={onSearch} />}</CaptureGate>
    </div>
  );
}

function SessionsBody({ orgId, search, onSearch }: { orgId: number | undefined; search: Record<string, string>; onSearch: (patch: Record<string, string | undefined>) => void }) {
  const navigate = useNavigate();
  const range = parseRange(search.range ?? "7d");
  const tags = useMemo(() => parseTagList(search.tags), [search.tags]);
  const window = useMemo(() => rangeWindow(range), [range]);
  const query = useMemo(() => ({ q: search.q, tags, user_id: search.user, ...window }), [search.q, tags, search.user, window]);
  const list = useCursorList<SessionRow>(orgId ? `capture-sessions:${orgId}:${JSON.stringify(query)}` : null, (cursor) => captureService.listSessions({ ...query, cursor }));
  const open = (key: string) => void navigate({ to: "/insights/captures/sessions/$sessionKey", params: { sessionKey: key } });

  return (
    <>
      <PageHeader
        as="h1"
        title="Captured sessions"
        description="Captured requests grouped into sessions, with their labels. A session is one person's run of a coding tool; exports write one trajectory per session."
        actions={<Button asChild variant="outline" size="sm"><Link to="/insights/captures">All records</Link></Button>}
      />
      <InsightsTabs active="sessions" captureOn />
      <div className="flex flex-wrap items-center gap-2">
        <TagInput value={tags} onChange={(next) => onSearch({ tags: next.join(",") || undefined })} placeholder="Tags or labels…" ariaLabel="Filter by tag" className="min-h-8 min-w-60 py-0.5" />
        <Select value={range} onValueChange={(v) => onSearch({ range: v === "7d" ? undefined : v })}>
          <SelectTrigger size="sm" aria-label="Time range"><SelectValue /></SelectTrigger>
          <SelectContent>
            {CAPTURE_RANGES.map((r) => <SelectItem key={r.value} value={r.value as CaptureRange}>{r.label}</SelectItem>)}
          </SelectContent>
        </Select>
        {search.user ? <Button variant="ghost" size="sm" onClick={() => onSearch({ user: undefined })}>Clear person filter</Button> : null}
      </div>
      {list.error ? <ErrorBanner message={`Could not load sessions: ${list.error}`} onRetry={list.reload} /> : null}
      {!list.rows.length ? (
        list.loading ? <p role="status" className="text-sm text-muted-foreground">Loading sessions…</p> : <EmptyState title="No captured sessions in this range" description="Widen the range or clear a tag." />
      ) : (
        <div className="overflow-hidden rounded-xl border border-border bg-card">
          <Table>
            <TableHeader>
              <TableRow>
                <TableHead>Session</TableHead>
                <TableHead>Person</TableHead>
                <TableHead>Client</TableHead>
                <TableHead>Tags · labels</TableHead>
                <TableHead>Outcome</TableHead>
                <TableHead className="text-right">Requests</TableHead>
                <TableHead className="text-right">Tokens</TableHead>
                <TableHead className="text-right">Cost</TableHead>
                <TableHead>When</TableHead>
              </TableRow>
            </TableHeader>
            <TableBody>
              {list.rows.map((s) => (
                <TableRow key={s.session_key} className="cursor-pointer" tabIndex={0} onClick={() => open(s.session_key)} onKeyDown={(e) => e.key === "Enter" && open(s.session_key)}>
                  <TableCell className="max-w-72">
                    <span className="block truncate text-sm font-medium">{s.title || "Untitled session"}</span>
                    <span className="block truncate font-mono text-[11px] text-muted-foreground">{s.models.join(", ")}</span>
                  </TableCell>
                  <TableCell className="text-sm">{personLabel(s)}</TableCell>
                  <TableCell className="text-sm">{s.client_name || "—"}</TableCell>
                  <TableCell>
                    <span className="flex flex-wrap gap-1">
                      <TagChips tags={s.tags} max={2} />
                      <TagChips tags={s.labels} tone="info" max={2} />
                    </span>
                  </TableCell>
                  <TableCell><SessionOutcome session={s} /></TableCell>
                  <TableCell className="text-right tabular-nums">{formatCompact(s.record_count)}</TableCell>
                  <TableCell className="text-right tabular-nums">{formatCompact(s.prompt_tokens + s.completion_tokens)}</TableCell>
                  <TableCell className="text-right tabular-nums">{s.cost_usd == null ? "—" : formatCurrency(s.cost_usd)}</TableCell>
                  <TableCell className="text-xs text-muted-foreground">{shortDateTime(s.first_at)} → {shortDateTime(s.last_at)}</TableCell>
                </TableRow>
              ))}
            </TableBody>
          </Table>
        </div>
      )}
      {list.hasMore ? (
        <div className="flex justify-end"><Button variant="outline" size="sm" onClick={list.loadMore} disabled={list.loading}>{list.loading ? "Loading…" : "Load more"}</Button></div>
      ) : null}
    </>
  );
}
