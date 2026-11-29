import type { ReactNode } from "react";
import { cn } from "../lib/cn";

export interface BarRow {
  key: string;
  label: ReactNode;
  /** Secondary text under or beside the label. */
  hint?: ReactNode;
  value: number;
  /** Right-hand figure(s); the first is what the bar encodes. */
  figures: ReactNode[];
  onClick?: () => void;
}

/**
 * A horizontal bar list in ONE hue: rows are one series (teams, models,
 * tools), so every bar takes the primary colour and length alone carries the
 * value (no value-ramp on nominal categories).
 */
export function BarList({ rows, max, columns = 1, className, emptyText = "Nothing in this range." }: {
  rows: BarRow[];
  max?: number;
  /** How many figure columns to reserve so rows align. */
  columns?: number;
  className?: string;
  emptyText?: string;
}) {
  if (rows.length === 0) return <p className={cn("text-sm text-muted-foreground", className)}>{emptyText}</p>;
  const top = max ?? Math.max(...rows.map((r) => r.value), 1);
  return (
    <ul className={cn("space-y-2", className)} data-testid="insights-bar-list">
      {rows.map((r) => {
        const width = top > 0 ? Math.max(r.value > 0 ? 1 : 0, Math.round((r.value / top) * 100)) : 0;
        const body = (
          <>
            <span className="min-w-0 truncate text-xs">
              <span className="font-medium text-foreground">{r.label}</span>
              {r.hint != null && <span className="ml-1.5 text-muted-foreground">{r.hint}</span>}
            </span>
            <span className="h-3 overflow-hidden rounded-r-[4px] bg-muted" aria-hidden>
              <span className="block h-full rounded-r-[4px] bg-primary" style={{ width: `${width}%` }} />
            </span>
            {r.figures.map((f, i) => (
              <span key={i} className="text-right text-xs tabular-nums text-muted-foreground">{f}</span>
            ))}
          </>
        );
        const grid = { gridTemplateColumns: `minmax(0, 8.5rem) 1fr repeat(${Math.max(columns, r.figures.length)}, 3.5rem)` };
        return (
          <li key={r.key}>
            {r.onClick ? (
              <button type="button" onClick={r.onClick} className="grid w-full items-center gap-2 rounded px-1 py-0.5 text-left hover:bg-muted/60 focus-visible:outline focus-visible:outline-2 focus-visible:outline-foreground" style={grid}>
                {body}
              </button>
            ) : (
              <div className="grid items-center gap-2 px-1 py-0.5" style={grid}>{body}</div>
            )}
          </li>
        );
      })}
    </ul>
  );
}

/** A compact 24-column column chart of one hour-of-day profile, single hue. */
export function HourOfDayBars({ profile, className }: { profile: number[]; className?: string }) {
  const max = Math.max(...profile, 1);
  return (
    <div className={className} data-testid="insights-hour-of-day">
      <div className="grid h-11 grid-cols-24 items-end gap-[2px]" role="img" aria-label="Active minutes by local hour">
        {profile.map((v, h) => (
          <span key={h} title={`${String(h).padStart(2, "0")}:00 · ${Math.round(v)} active min`} className="block min-h-[2px] rounded-t-[3px] bg-primary/85" style={{ height: `${Math.max(2, Math.round((v / max) * 100))}%` }} />
        ))}
      </div>
      <div className="mt-0.5 grid grid-cols-24 font-mono text-[9px] text-muted-foreground" aria-hidden>
        {profile.map((_, h) => (
          <span key={h}>{h % 3 === 0 ? String(h).padStart(2, "0") : ""}</span>
        ))}
      </div>
    </div>
  );
}

/** A small column histogram with the count on each cap, single hue. */
export function Histogram({ buckets, className, title, unit = "sessions" }: { buckets: { label: string; sessions: number }[]; className?: string; title: string; unit?: string }) {
  const max = Math.max(...buckets.map((b) => b.sessions), 1);
  return (
    <div className={className} data-testid="insights-histogram">
      <p className="text-[11px] font-medium uppercase tracking-wide text-muted-foreground">{title}</p>
      <div className="mt-2 grid items-end gap-2" style={{ gridTemplateColumns: `repeat(${buckets.length}, minmax(0, 1fr))`, height: 96 }} role="img" aria-label={title}>
        {buckets.map((b) => (
          <div key={b.label} className="flex h-full flex-col items-center justify-end gap-1" title={`${b.label}: ${b.sessions} ${unit}`}>
            <span className="font-mono text-[10px] tabular-nums text-foreground">{b.sessions}</span>
            <span className="block w-full max-w-6 rounded-t-[4px] bg-primary" style={{ height: `${Math.max(2, Math.round((b.sessions / max) * 70))}%` }} />
          </div>
        ))}
      </div>
      <div className="mt-1 grid gap-2 text-center text-[10px] text-muted-foreground" style={{ gridTemplateColumns: `repeat(${buckets.length}, minmax(0, 1fr))` }} aria-hidden>
        {buckets.map((b) => (
          <span key={b.label}>{b.label}</span>
        ))}
      </div>
    </div>
  );
}
