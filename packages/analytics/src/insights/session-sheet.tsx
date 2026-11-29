import { useCallback, type KeyboardEvent } from "react";
import { ChevronDown, ChevronUp } from "lucide-react";
import { Button } from "@tokamak/ui";
import { formatDateTime } from "../lib/format";
import { InsightsSheet } from "./insights-sheet";
import { SessionDetail } from "./session-detail";
import { clientLabel, sessionDisplayName } from "./sessions-table";
import type { InsightsSession, InsightsSessionSummary, InsightsTimeline } from "./types";

/**
 * A session's details in the side panel. `sessions` is the list the reader
 * opened it from (newest first); the panel steps through it with the
 * Newer/Older buttons or `k` / `j`, the way a mail client steps messages.
 */
export function SessionSheet({ sessionId, sessions, timeline, loading, error, summary, summaryError, summaryLoading, depth, hideMember, onSelect }: {
  sessionId: string | undefined;
  sessions: InsightsSession[];
  timeline: InsightsTimeline | undefined;
  loading?: boolean;
  error?: string | null;
  summary?: InsightsSessionSummary;
  summaryError?: unknown;
  summaryLoading?: boolean;
  depth: "simple" | "advanced";
  /** One person's page: the title names the client, not the person. */
  hideMember?: boolean;
  /** Opens another session, or closes the panel with undefined. */
  onSelect: (id: string | undefined) => void;
}) {
  const index = sessions.findIndex((s) => s.id === sessionId);
  const newer = index > 0 ? sessions[index - 1] : undefined;
  const older = index >= 0 && index < sessions.length - 1 ? sessions[index + 1] : undefined;
  // The row the reader clicked names the panel before the timeline arrives.
  const known = sessions[index] ?? (timeline?.session.id === sessionId ? timeline?.session : undefined);
  const title = known ? (hideMember ? clientLabel(known.client) : sessionDisplayName(known)) : "Session";
  const description = known ? [hideMember ? null : clientLabel(known.client), known.repository || null, formatDateTime(known.started_at)].filter(Boolean).join(" · ") : undefined;
  const onKeyDown = useCallback((e: KeyboardEvent<HTMLDivElement>) => {
    if (e.target instanceof HTMLInputElement || e.target instanceof HTMLTextAreaElement || e.metaKey || e.ctrlKey || e.altKey) return;
    if (e.key === "k" && newer) { e.preventDefault(); onSelect(newer.id); }
    if (e.key === "j" && older) { e.preventDefault(); onSelect(older.id); }
  }, [newer, older, onSelect]);
  return (
    <InsightsSheet
      open={Boolean(sessionId)}
      onClose={() => onSelect(undefined)}
      title={title}
      description={description}
      onKeyDown={onKeyDown}
      data-testid="insights-session-sheet"
      actions={index >= 0 && sessions.length > 1 ? (
        <>
          <span className="mr-1 text-[11px] tabular-nums text-muted-foreground">{index + 1} / {sessions.length}</span>
          <Button variant="outline" size="xs" onClick={() => newer && onSelect(newer.id)} disabled={!newer} aria-label="Newer session (k)" title="Newer session (k)" data-testid="insights-session-newer"><ChevronUp className="size-3.5" aria-hidden /></Button>
          <Button variant="outline" size="xs" onClick={() => older && onSelect(older.id)} disabled={!older} aria-label="Older session (j)" title="Older session (j)" data-testid="insights-session-older"><ChevronDown className="size-3.5" aria-hidden /></Button>
        </>
      ) : undefined}
    >
      <SessionDetail variant="sheet" timeline={timeline} loading={loading} error={error} summary={summary} summaryError={summaryError} summaryLoading={summaryLoading} depth={depth} />
    </InsightsSheet>
  );
}
