import type { ReactNode } from "react";
import { ArrowDownRight, ArrowUpRight, Minus, Sparkles } from "lucide-react";
import { Area, AreaChart, ResponsiveContainer } from "recharts";
import { Skeleton } from "@tokamak/ui";
import { cn } from "../lib/cn";
import { type Delta, computeDelta, formatDelta } from "../lib/format";

/** Which direction of change is good news for this figure. */
export type DeltaPolarity = "higher-is-good" | "lower-is-good" | "neutral";

export interface KpiTileProps {
  label: string;
  value: ReactNode;
  /** Secondary line under the value: "vs 1.2K previous", a unit, a breakdown. */
  hint?: ReactNode;
  delta?: Delta;
  polarity?: DeltaPolarity;
  /** Points for the mini sparkline (already ordered in time). */
  spark?: number[];
  sparkColor?: string;
  loading?: boolean;
  className?: string;
  "data-testid"?: string;
}

function deltaTone(delta: Delta, polarity: DeltaPolarity): "good" | "bad" | "neutral" {
  if (delta.direction === "flat" || polarity === "neutral") return "neutral";
  if (delta.direction === "new") return polarity === "lower-is-good" ? "bad" : "good";
  const up = delta.direction === "up";
  if (polarity === "higher-is-good") return up ? "good" : "bad";
  return up ? "bad" : "good";
}

/** One figure with its change against the previous window and a sparkline. */
export function KpiTile({
  label,
  value,
  hint,
  delta,
  polarity = "neutral",
  spark,
  sparkColor = "var(--chart-1)",
  loading,
  className,
  "data-testid": testId,
}: KpiTileProps) {
  const tone = delta ? deltaTone(delta, polarity) : "neutral";
  const DeltaIcon =
    delta?.direction === "up" || delta?.direction === "new"
      ? ArrowUpRight
      : delta?.direction === "down"
        ? ArrowDownRight
        : Minus;
  const sparkData = spark?.map((v, i) => ({ i, v })) ?? [];
  const hasSpark = sparkData.length > 1 && sparkData.some((p) => p.v !== 0);

  return (
    <div
      data-testid={testId}
      className={cn(
        "relative flex min-w-0 flex-col justify-between overflow-hidden rounded-xl border border-border bg-card p-4",
        // Reserve the strip the sparkline paints in, so the hint never sits on it.
        hasSpark && !loading && "pb-9",
        className,
      )}
    >
      <div className="flex flex-wrap items-start justify-between gap-2">
        <p className="text-xs font-medium uppercase tracking-wide text-muted-foreground">{label}</p>
        {delta && !loading && (
          <span
            className={cn(
              "inline-flex shrink-0 items-center gap-0.5 rounded-full px-1.5 py-0.5 text-[11px] font-medium tabular-nums",
              tone === "good" && "bg-success/10 text-success",
              tone === "bad" && "bg-destructive/10 text-destructive",
              tone === "neutral" && "bg-muted text-muted-foreground",
            )}
            title="Change against the previous period of the same length"
          >
            {delta.direction === "new" ? (
              <Sparkles className="size-3" aria-hidden />
            ) : (
              <DeltaIcon className="size-3" aria-hidden />
            )}
            {formatDelta(delta)}
          </span>
        )}
      </div>
      <div className="mt-2">
        {loading ? (
          <Skeleton className="h-7 w-24" />
        ) : (
          <p className="text-2xl font-semibold tabular-nums leading-none">{value}</p>
        )}
        {hint != null && !loading && (
          <p className="mt-1.5 truncate text-xs text-muted-foreground">{hint}</p>
        )}
      </div>
      {hasSpark && !loading && (
        <div className="pointer-events-none absolute inset-x-0 bottom-0 h-8 opacity-60" aria-hidden>
          <ResponsiveContainer width="100%" height="100%">
            <AreaChart data={sparkData} margin={{ top: 4, right: 0, bottom: 0, left: 0 }}>
              <defs>
                <linearGradient id={`spark-${label.replace(/\W+/g, "-")}`} x1="0" y1="0" x2="0" y2="1">
                  <stop offset="0%" stopColor={sparkColor} stopOpacity={0.35} />
                  <stop offset="100%" stopColor={sparkColor} stopOpacity={0} />
                </linearGradient>
              </defs>
              <Area
                type="monotone"
                dataKey="v"
                stroke={sparkColor}
                strokeWidth={1.5}
                fill={`url(#spark-${label.replace(/\W+/g, "-")})`}
                isAnimationActive={false}
                dot={false}
              />
            </AreaChart>
          </ResponsiveContainer>
        </div>
      )}
    </div>
  );
}

/** Convenience: a delta from two raw numbers. */
export function deltaOf(current: number, previous: number): Delta {
  return computeDelta(current, previous);
}

export function KpiGrid({ children, className }: { children: ReactNode; className?: string }) {
  return (
    <div
      className={cn("grid grid-cols-1 gap-3 min-[400px]:grid-cols-2 md:grid-cols-3 xl:grid-cols-6", className)}
      data-testid="analytics-kpis"
    >
      {children}
    </div>
  );
}
