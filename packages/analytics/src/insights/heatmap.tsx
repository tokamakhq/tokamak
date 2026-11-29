import { useMemo, useState } from "react";
import { cn } from "../lib/cn";
import { formatInt } from "../lib/format";
import type { InsightsCell, InsightsHeatmap, InsightsMemberRow } from "./types";

// Sequential encoding: ONE hue (the brand primary), light -> dark, six steps.
// Cells read as magnitude, never identity, so no categorical palette is used
// here. Step 0 is "nothing recorded", drawn as a muted surface rather than a
// pale tint so an empty hour reads as empty, not as a small value.
const STEPS = [
  "bg-muted",
  "bg-primary/15",
  "bg-primary/30",
  "bg-primary/50",
  "bg-primary/70",
  "bg-primary",
] as const;

export function heatStep(share: number): number {
  if (!Number.isFinite(share) || share <= 0) return 0;
  return Math.min(5, 1 + Math.floor(share * 4.999));
}

export const WEEKDAYS = ["Mon", "Tue", "Wed", "Thu", "Fri", "Sat", "Sun"] as const;
const HOURS = Array.from({ length: 24 }, (_, i) => i);

export function hourLabel(hour: number): string {
  return `${String(hour).padStart(2, "0")}:00`;
}

function cellTitle(prefix: string, c: InsightsCell): string {
  return `${prefix} · ${formatInt(c.sessions)} ${c.sessions === 1 ? "session" : "sessions"} · ${formatInt(c.active_minutes)} active min`;
}

const CELL_BASE =
  "block rounded-[3px] outline-offset-1 hover:outline hover:outline-2 hover:outline-foreground/60 focus-visible:outline focus-visible:outline-2 focus-visible:outline-foreground";

/** One focusable, titled cell. A button so it is reachable without a pointer. */
function Cell({ title, step, className }: { title: string; step: number; className?: string }) {
  return <button type="button" title={title} aria-label={title} className={cn(CELL_BASE, STEPS[step], className)} />;
}

function HourHeaderRow({ leading, trailing }: { leading?: string; trailing?: string }) {
  return (
    <>
      <div aria-hidden>{leading ?? ""}</div>
      {HOURS.map((h) => (
        <div key={`h${h}`} className="pb-0.5 text-center" aria-hidden>
          {h % 3 === 0 ? String(h).padStart(2, "0") : ""}
        </div>
      ))}
      {trailing !== undefined ? <div className="pb-0.5 text-right" aria-hidden>{trailing}</div> : null}
    </>
  );
}

/** Legend for every Insights heat map: fewer -> more, in the map's own steps. */
export function HeatLegend({ className }: { className?: string }) {
  return (
    <div className={cn("flex items-center gap-1.5 text-[11px] text-muted-foreground", className)} aria-hidden>
      <span>Fewer</span>
      {STEPS.map((step) => (
        <i key={step} className={cn("inline-block h-2.5 w-3.5 rounded-[2px]", step)} />
      ))}
      <span>More active minutes</span>
    </div>
  );
}

/**
 * Hour-of-day × weekday grid: when the scope works. Rows are weekdays (Monday
 * first), columns the 24 local hours after the caller's offset.
 */
export function HourWeekdayHeatmap({ heatmap, className }: { heatmap: InsightsHeatmap; className?: string }) {
  const grid = useMemo(() => {
    const byKey = new Map<string, InsightsCell>();
    for (const c of heatmap.cells ?? []) byKey.set(`${c.weekday ?? 0}:${c.hour}`, c);
    return WEEKDAYS.map((day, d) => ({
      day,
      cells: HOURS.map((h) => byKey.get(`${d}:${h}`) ?? { weekday: d, hour: h, sessions: 0, active_minutes: 0, share: 0 }),
    }));
  }, [heatmap.cells]);
  return (
    <section className={cn("min-w-0 overflow-x-auto", className)} data-testid="insights-heatmap-hour-weekday" aria-label="Active sessions by hour and weekday">
      <div
        className="grid min-w-[340px] gap-[3px] font-mono text-[10px] text-muted-foreground"
        style={{ gridTemplateColumns: "2.4rem repeat(24, minmax(0, 1fr))" }}
      >
        <HourHeaderRow />
        {grid.map((row) => (
          <RowCells key={row.day} label={row.day} cells={row.cells} labelFor={(c) => `${row.day} ${hourLabel(c.hour)}`} />
        ))}
      </div>
      <HeatLegend className="mt-3" />
    </section>
  );
}

function RowCells({ label, cells, labelFor }: { label: string; cells: InsightsCell[]; labelFor: (c: InsightsCell) => string }) {
  return (
    <>
      <div className="self-center font-sans text-xs text-foreground/80">{label}</div>
      {cells.map((c) => (
        <Cell key={`c${c.hour}`} title={cellTitle(labelFor(c), c)} step={heatStep(c.share)} className="aspect-square w-full" />
      ))}
    </>
  );
}

/**
 * Member × hour grid: who works when. Rows with no telemetry are drawn but
 * labelled, never painted as zero activity. Members are already ordered by
 * the server (active first, then by minutes, then by name).
 */
export function MemberHourHeatmap({ heatmap, onMemberClick, className }: {
  heatmap: InsightsHeatmap;
  onMemberClick?: (member: InsightsMemberRow) => void;
  className?: string;
}) {
  const members = heatmap.members ?? [];
  return (
    <section className={cn("min-w-0 overflow-x-auto", className)} data-testid="insights-heatmap-member-hour" aria-label="Active minutes by member and hour">
      <div
        className="grid min-w-[560px] items-center gap-[3px] font-mono text-[10px] text-muted-foreground"
        style={{ gridTemplateColumns: "8.5rem repeat(24, minmax(0, 1fr)) 3.5rem" }}
      >
        <HourHeaderRow trailing="min" />
        {members.map((m) => (
          <MemberRowCells key={m.user_id} member={m} onMemberClick={onMemberClick} />
        ))}
      </div>
      {members.length === 0 ? (
        <p className="mt-3 text-sm text-muted-foreground">No sessions in this range.</p>
      ) : (
        <HeatLegend className="mt-3" />
      )}
    </section>
  );
}

function MemberRowCells({ member: m, onMemberClick }: { member: InsightsMemberRow; onMemberClick?: (member: InsightsMemberRow) => void }) {
  const name = m.name || m.email || `User ${m.user_id}`;
  return (
    <>
      <div className="min-w-0 pr-2 font-sans">
        {onMemberClick ? (
          <button type="button" onClick={() => onMemberClick(m)} className="block max-w-full truncate text-left text-xs font-medium text-foreground underline-offset-2 hover:underline">
            {name}
          </button>
        ) : (
          <span className="block truncate text-xs font-medium text-foreground">{name}</span>
        )}
        <span className="block truncate text-[11px] text-muted-foreground">
          {m.has_telemetry ? `${formatInt(m.sessions)} ${m.sessions === 1 ? "session" : "sessions"}` : "no telemetry"}
        </span>
      </div>
      {m.cells.map((c) =>
        m.has_telemetry ? (
          <Cell key={`c${c.hour}`} title={cellTitle(`${name} ${hourLabel(c.hour)}`, c)} step={heatStep(c.share)} className="h-5 w-full" />
        ) : (
          <span key={`c${c.hour}`} title={`${name}: no telemetry received`} className="block h-5 w-full rounded-[3px] border border-dashed border-border" />
        ),
      )}
      <div className="text-right text-xs tabular-nums text-foreground/80">{m.has_telemetry ? formatInt(m.total_active_minutes) : "—"}</div>
    </>
  );
}

interface CalendarSlot {
  key: string;
  cell: InsightsCell | null;
}

/**
 * Contribution calendar: one cell per local day, weeks as columns. Used on a
 * member's page (their 92-day rhythm) and as the compact org calendar.
 */
export function DayCalendar({ heatmap, className }: { heatmap: InsightsHeatmap; className?: string }) {
  const [hover, setHover] = useState<InsightsCell | null>(null);
  const weeks = useMemo(() => {
    const cells = [...(heatmap.cells ?? [])].sort((a, b) => (a.date ?? "").localeCompare(b.date ?? ""));
    if (cells.length === 0) return [] as { key: string; slots: CalendarSlot[] }[];
    // Pad the first week so Monday is always row 0.
    const first = new Date(`${cells[0].date}T00:00:00Z`);
    const lead = (first.getUTCDay() + 6) % 7;
    const slots: CalendarSlot[] = [];
    for (let i = 0; i < lead; i++) slots.push({ key: `lead-${i}`, cell: null });
    for (const c of cells) slots.push({ key: c.date ?? "", cell: c });
    const out: { key: string; slots: CalendarSlot[] }[] = [];
    for (let i = 0; i < slots.length; i += 7) {
      const week = slots.slice(i, i + 7);
      out.push({ key: week[0].key, slots: week });
    }
    return out;
  }, [heatmap.cells]);
  return (
    <section className={cn("min-w-0", className)} data-testid="insights-calendar" aria-label="Active minutes by day">
      <div className="flex gap-[3px] overflow-x-auto">
        <div className="grid grid-rows-7 gap-[3px] pr-1 font-sans text-[10px] text-muted-foreground" aria-hidden>
          {WEEKDAYS.map((d, i) => (
            <div key={d} className="flex h-3.5 items-center">{i % 2 === 0 ? d : ""}</div>
          ))}
        </div>
        {weeks.map((week) => (
          <div key={week.key} className="grid grid-rows-7 gap-[3px]">
            {week.slots.map((slot) =>
              slot.cell ? (
                <button
                  key={slot.key}
                  type="button"
                  onMouseEnter={() => setHover(slot.cell)}
                  onMouseLeave={() => setHover(null)}
                  onFocus={() => setHover(slot.cell)}
                  onBlur={() => setHover(null)}
                  title={cellTitle(slot.cell.date ?? "", slot.cell)}
                  aria-label={cellTitle(slot.cell.date ?? "", slot.cell)}
                  className={cn(CELL_BASE, "size-3.5", STEPS[heatStep(slot.cell.share)])}
                />
              ) : (
                <div key={slot.key} className="size-3.5" aria-hidden />
              ),
            )}
          </div>
        ))}
      </div>
      <div className="mt-2 flex flex-wrap items-center justify-between gap-2">
        <HeatLegend />
        <span className="text-[11px] text-muted-foreground" role="status">
          {hover ? cellTitle(hover.date ?? "", hover) : `${formatInt(heatmap.total_sessions)} sessions in range`}
        </span>
      </div>
    </section>
  );
}
