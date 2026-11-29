import { cn } from "../lib/cn";

/**
 * A 7–90 point single-hue sparkline with a wash under the line and an end dot
 * (green when the member is live). Pure SVG: the People table renders one per
 * row, and a chart library per row would cost more than the table.
 */
export function Sparkline({ values, width = 120, height = 28, live, className, title }: {
  values: number[];
  width?: number;
  height?: number;
  live?: boolean;
  className?: string;
  title?: string;
}) {
  const n = values.length;
  if (n === 0) return <svg width={width} height={height} className={className} aria-hidden />;
  const max = Math.max(...values, 1);
  const stepX = n > 1 ? (width - 8) / (n - 1) : 0;
  const pts = values.map((v, i) => [4 + i * stepX, height - 4 - (v / max) * (height - 8)] as const);
  const line = pts.map(([x, y], i) => `${i ? "L" : "M"}${x.toFixed(1)} ${y.toFixed(1)}`).join(" ");
  const area = `${line} L${pts[n - 1][0].toFixed(1)} ${height - 2} L${pts[0][0].toFixed(1)} ${height - 2} Z`;
  const [ex, ey] = pts[n - 1];
  const flat = values.every((v) => v === 0);
  return (
    <svg width={width} height={height} viewBox={`0 0 ${width} ${height}`} className={cn("block", className)} role="img" aria-label={title ?? "Daily active time"} data-testid="insights-sparkline">
      {title ? <title>{title}</title> : null}
      {!flat && <path d={area} fill="var(--chart-1)" fillOpacity={0.1} />}
      <path d={line} fill="none" stroke={flat ? "var(--border)" : "var(--chart-1)"} strokeWidth={2} strokeLinejoin="round" strokeLinecap="round" />
      <circle cx={ex} cy={ey} r={4} fill={live ? "var(--palette-green)" : flat ? "var(--border)" : "var(--chart-1)"} stroke="var(--card)" strokeWidth={2} />
    </svg>
  );
}
