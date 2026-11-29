import type { ReactNode } from "react";

// recharts' own tooltip styling is inline hex; this renders the tooltip on
// the design system instead. Passed as `content={<ChartTooltipContent … />}`;
// recharts injects active/payload/label at render time.

export interface TooltipPayloadItem {
  name?: string | number;
  dataKey?: string | number;
  value?: number | string;
  color?: string;
  stroke?: string;
  fill?: string;
  payload?: Record<string, unknown>;
}

export interface ChartTooltipContentProps {
  active?: boolean;
  payload?: TooltipPayloadItem[];
  label?: string | number;
  /** Formats one series value; receives the dataKey so a mixed chart can pick a formatter. */
  valueFormatter?: (value: number, dataKey: string, item: TooltipPayloadItem) => string;
  nameFormatter?: (dataKey: string, item: TooltipPayloadItem) => string;
  labelFormatter?: (label: string | number, payload: TooltipPayloadItem[]) => ReactNode;
  /** Adds a summed "Total" row when several series are shown. */
  showTotal?: boolean;
  totalFormatter?: (total: number) => string;
  /** Hides zero-valued series rows (grouped stacks get noisy otherwise). */
  hideZero?: boolean;
}

export function ChartTooltipContent({
  active,
  payload,
  label,
  valueFormatter = (v) => String(v),
  nameFormatter = (k) => k,
  labelFormatter,
  showTotal = false,
  totalFormatter,
  hideZero = false,
}: ChartTooltipContentProps) {
  if (!active || !payload || payload.length === 0) return null;
  const rows = payload.filter((p) => {
    const v = typeof p.value === "number" ? p.value : Number(p.value);
    return !hideZero || v !== 0;
  });
  if (rows.length === 0) return null;
  const total = rows.reduce((acc, p) => acc + (typeof p.value === "number" ? p.value : Number(p.value) || 0), 0);
  return (
    <div className="min-w-[160px] rounded-lg border border-border bg-popover px-3 py-2 text-xs text-popover-foreground shadow-md">
      <div className="mb-1.5 font-medium text-foreground">
        {labelFormatter && label != null ? labelFormatter(label, rows) : label}
      </div>
      <ul className="space-y-1">
        {rows.map((p) => {
          // Series keys are unique within one chart; recharts hands each
          // series' dataKey (or name for pies) through the payload.
          const key = String(p.dataKey ?? p.name ?? "");
          const v = typeof p.value === "number" ? p.value : Number(p.value) || 0;
          return (
            <li key={key} className="flex items-center justify-between gap-4">
              <span className="flex min-w-0 items-center gap-1.5 text-muted-foreground">
                <span
                  aria-hidden
                  className="inline-block size-2 shrink-0 rounded-sm"
                  style={{ background: p.color ?? p.stroke ?? p.fill ?? "var(--foreground)" }}
                />
                <span className="truncate">{nameFormatter(key, p)}</span>
              </span>
              <span className="font-medium tabular-nums">{valueFormatter(v, key, p)}</span>
            </li>
          );
        })}
      </ul>
      {showTotal && rows.length > 1 && (
        <div className="mt-1.5 flex items-center justify-between gap-4 border-t border-border pt-1.5">
          <span className="text-muted-foreground">Total</span>
          <span className="font-semibold tabular-nums">
            {totalFormatter ? totalFormatter(total) : valueFormatter(total, "total", rows[0])}
          </span>
        </div>
      )}
    </div>
  );
}
