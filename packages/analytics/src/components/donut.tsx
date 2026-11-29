import { useMemo } from "react";
import { Cell, Pie, PieChart, ResponsiveContainer, Tooltip } from "recharts";
import { cn } from "../lib/cn";
import { GROUP_COLORS, OTHER_KEY, SERIES_COLOR } from "../lib/colors";
import { ChartTooltipContent } from "./chart-tooltip";

export interface DonutSlice {
  key: string;
  label: string;
  value: number;
}

export interface DonutProps {
  slices: DonutSlice[];
  /** Slices past this rank fold into "Other". */
  top?: number;
  valueFormatter: (v: number) => string;
  /** Centre text: usually the total. */
  centerLabel?: string;
  centerValue?: string;
  size?: number;
  className?: string;
  onSliceClick?: (key: string) => void;
}

/** Share of a whole, top-N plus "Other", coloured by the group palette. */
export function Donut({
  slices,
  top = 8,
  valueFormatter,
  centerLabel,
  centerValue,
  size = 180,
  className,
  onSliceClick,
}: DonutProps) {
  const data = useMemo(() => {
    const sorted = [...slices].filter((s) => s.value > 0).sort((a, b) => b.value - a.value);
    const head = sorted.slice(0, top);
    const tail = sorted.slice(top);
    const otherTotal = tail.reduce((acc, s) => acc + s.value, 0);
    return otherTotal > 0
      ? [...head, { key: OTHER_KEY, label: `Other (${tail.length})`, value: otherTotal }]
      : head;
  }, [slices, top]);
  const total = data.reduce((acc, s) => acc + s.value, 0);

  if (total === 0) {
    return (
      <div
        className={cn("flex items-center justify-center text-xs text-muted-foreground", className)}
        style={{ height: size }}
      >
        No data
      </div>
    );
  }

  return (
    <div className={cn("relative", className)} style={{ height: size }}>
      <ResponsiveContainer width="100%" height="100%">
        <PieChart>
          <Pie
            data={data}
            dataKey="value"
            nameKey="label"
            innerRadius="62%"
            outerRadius="92%"
            paddingAngle={data.length > 1 ? 2 : 0}
            stroke="var(--card)"
            strokeWidth={1}
            isAnimationActive={false}
            onClick={
              onSliceClick
                ? (entry) => {
                    const key = (entry as DonutSlice).key;
                    // "Other" is a synthetic fold of the tail, not a row; there
                    // is nothing to drill into.
                    if (key !== OTHER_KEY) onSliceClick(key);
                  }
                : undefined
            }
          >
            {data.map((s, i) => (
              <Cell
                key={s.key}
                fill={s.key === OTHER_KEY ? SERIES_COLOR.other : GROUP_COLORS[i % GROUP_COLORS.length]}
                cursor={onSliceClick && s.key !== OTHER_KEY ? "pointer" : "default"}
              />
            ))}
          </Pie>
          <Tooltip
            content={
              <ChartTooltipContent
                valueFormatter={(v) => `${valueFormatter(v)} · ${((v / total) * 100).toFixed(1)}%`}
                nameFormatter={(_k, item) => String(item.name ?? "")}
                labelFormatter={() => null}
              />
            }
          />
        </PieChart>
      </ResponsiveContainer>
      {(centerLabel || centerValue) && (
        <div className="pointer-events-none absolute inset-0 flex flex-col items-center justify-center text-center">
          {centerValue && <span className="text-lg font-semibold tabular-nums leading-none">{centerValue}</span>}
          {centerLabel && <span className="mt-1 text-[11px] text-muted-foreground">{centerLabel}</span>}
        </div>
      )}
    </div>
  );
}
