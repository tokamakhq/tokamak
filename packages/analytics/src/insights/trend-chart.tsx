import { useMemo } from "react";
import { Area, AreaChart, CartesianGrid, Line, ResponsiveContainer, Tooltip, XAxis, YAxis } from "recharts";
import { cn } from "../lib/cn";
import { formatActive } from "./format";
import type { InsightsActivitySeries } from "./types";

// Two series on ONE axis: this window in the accent hue, the previous window
// in the de-emphasis grey, aligned point for point (day 1 against day 1). A
// legend names both; the tooltip carries the exact figures.

interface Row {
  i: number;
  label: string;
  date: string;
  current: number;
  previous: number | null;
  sessions: number;
  prompts: number;
}

function dayLabel(date: string): string {
  const d = new Date(`${date}T00:00:00Z`);
  if (Number.isNaN(d.getTime())) return date;
  return d.toLocaleDateString("en-US", { weekday: "short", timeZone: "UTC" });
}

export function TrendChart({ series, loading, height = 160, className }: { series: InsightsActivitySeries | undefined; loading?: boolean; height?: number; className?: string }) {
  const rows = useMemo<Row[]>(() => {
    if (!series) return [];
    return series.current.map((p, i) => ({
      i,
      label: series.current.length <= 14 ? dayLabel(p.date) : p.date.slice(5),
      date: p.date,
      current: p.active_seconds / 3600,
      previous: series.previous[i] ? series.previous[i].active_seconds / 3600 : null,
      sessions: p.sessions,
      prompts: p.prompts,
    }));
  }, [series]);
  if (loading && !series) return <div className={cn("animate-pulse rounded-md bg-muted", className)} style={{ height }} aria-hidden />;
  if (rows.length === 0) return <p className={cn("text-sm text-muted-foreground", className)}>No activity in this range.</p>;
  const hasPrevious = rows.some((r) => r.previous != null);
  return (
    <div className={className} data-testid="insights-trend">
      <div style={{ height }}>
        <ResponsiveContainer width="100%" height="100%">
          <AreaChart data={rows} margin={{ top: 8, right: 12, bottom: 0, left: 0 }}>
            <CartesianGrid vertical={false} stroke="var(--border)" strokeWidth={1} />
            <XAxis dataKey="label" tickLine={false} axisLine={false} tick={{ fontSize: 10, fill: "var(--muted-foreground)" }} interval="preserveStartEnd" />
            <YAxis width={34} tickLine={false} axisLine={false} tick={{ fontSize: 10, fill: "var(--muted-foreground)" }} tickFormatter={(v: number) => `${v}h`} allowDecimals={false} />
            <Tooltip
              cursor={{ stroke: "var(--border)" }}
              content={({ active, payload }) => {
                if (!active || !payload?.length) return null;
                const r = payload[0].payload as Row;
                return (
                  <div className="rounded-md border border-border bg-card px-2.5 py-1.5 text-xs shadow-sm">
                    <p className="font-medium">{r.date}</p>
                    <p>Active {formatActive(r.current * 3600)} · {r.sessions} sessions · {r.prompts} prompts</p>
                    {r.previous != null && <p className="text-muted-foreground">Previous period {formatActive(r.previous * 3600)}</p>}
                  </div>
                );
              }}
            />
            {hasPrevious && <Line type="monotone" dataKey="previous" stroke="var(--muted-foreground)" strokeOpacity={0.55} strokeWidth={2} dot={false} isAnimationActive={false} connectNulls />}
            <Area type="monotone" dataKey="current" stroke="var(--chart-1)" strokeWidth={2} fill="var(--chart-1)" fillOpacity={0.08} dot={false} activeDot={{ r: 4, strokeWidth: 2, stroke: "var(--card)" }} isAnimationActive={false} />
          </AreaChart>
        </ResponsiveContainer>
      </div>
      <div className="mt-1 flex flex-wrap items-center gap-4 text-[11px] text-muted-foreground">
        <span><i className="mr-1.5 inline-block h-0.5 w-3.5 bg-[var(--chart-1)] align-middle" />This period</span>
        {hasPrevious && <span><i className="mr-1.5 inline-block h-0.5 w-3.5 bg-muted-foreground/60 align-middle" />Previous period</span>}
      </div>
    </div>
  );
}
