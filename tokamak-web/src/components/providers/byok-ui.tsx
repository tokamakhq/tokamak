import type { ReactNode } from "react";
import { AlertTriangle, Check, CircleCheck, Info, WalletCards } from "lucide-react";
import { cn } from "@/lib/utils";

import { kindMeta, type Tone } from "./byok-model";

// Presentational pieces the BYOK screens share. Colour identity is fixed on
// every screen: blue is "your key", the primary orange is Tokamak, amber is
// fallback.

export const SOURCE_COLOR = {
  tokamak: "var(--chart-1)",
  org_key: "var(--palette-blue)",
  org_key_fallback: "var(--palette-amber)",
} as const;

const TONE_COLOR: Record<Tone, string> = {
  green: "var(--success)",
  red: "var(--destructive)",
  amber: "var(--warning)",
  blue: "var(--palette-blue)",
  primary: "var(--primary)",
  gray: "var(--muted-foreground)",
  purple: "var(--palette-purple)",
};

export function Pill({ tone = "gray", dot, children, className }: { tone?: Tone; dot?: boolean; children: ReactNode; className?: string }) {
  const color = TONE_COLOR[tone];
  return (
    <span
      className={cn("inline-flex items-center gap-1.5 whitespace-nowrap rounded-full px-2 py-0.5 text-[11px] font-semibold", className)}
      style={{ color, background: `color-mix(in srgb, ${color} 13%, transparent)` }}
    >
      {dot && <span className="size-1.5 rounded-full bg-current" aria-hidden />}
      {children}
    </span>
  );
}

export function ProviderLogo({ kind, size = 28 }: { kind: string; size?: number }) {
  const meta = kindMeta(kind);
  return (
    <span
      aria-hidden
      className="grid shrink-0 place-items-center rounded-md font-semibold"
      style={{ width: size, height: size, fontSize: Math.round(size * 0.48), color: meta.color, background: `color-mix(in srgb, ${meta.color} 15%, transparent)` }}
    >
      {meta.letter}
    </span>
  );
}

type CalloutTone = "info" | "warn" | "danger" | "ok" | "primary";
const CALLOUT: Record<CalloutTone, { color: string; Icon: typeof Info }> = {
  info: { color: "var(--palette-blue)", Icon: Info },
  warn: { color: "var(--warning)", Icon: AlertTriangle },
  danger: { color: "var(--destructive)", Icon: AlertTriangle },
  ok: { color: "var(--success)", Icon: CircleCheck },
  primary: { color: "var(--primary)", Icon: WalletCards },
};

export function Callout({ tone = "info", title, children, actions, className, "data-testid": testId }: { tone?: CalloutTone; title: ReactNode; children?: ReactNode; actions?: ReactNode; className?: string; "data-testid"?: string }) {
  const { color, Icon } = CALLOUT[tone];
  return (
    <div
      role={tone === "danger" ? "alert" : "status"}
      data-testid={testId}
      className={cn("flex items-start gap-3 rounded-md border p-4", className)}
      style={{ borderColor: `color-mix(in srgb, ${color} 35%, transparent)`, background: `color-mix(in srgb, ${color} 7%, transparent)` }}
    >
      <Icon className="mt-0.5 size-4 shrink-0" style={{ color }} aria-hidden />
      <div className="min-w-0 flex-1">
        <p className="text-sm font-semibold" style={{ color }}>{title}</p>
        {children != null && <div className="mt-0.5 text-sm text-muted-foreground">{children}</div>}
        {actions != null && <div className="mt-2.5 flex flex-wrap items-center gap-2">{actions}</div>}
      </div>
    </div>
  );
}

/** A selectable card with a radio dot; a real radio input underneath for keyboard and screen readers. */
export function RadioCard({ name, value, checked, onSelect, title, description, badge, disabled, "data-testid": testId }: {
  name: string;
  value: string;
  checked: boolean;
  onSelect: (value: string) => void;
  title: ReactNode;
  description?: ReactNode;
  badge?: ReactNode;
  disabled?: boolean;
  "data-testid"?: string;
}) {
  return (
    <label
      data-testid={testId}
      className={cn(
        "flex items-start gap-3 rounded-lg border p-3 transition-colors",
        disabled ? "cursor-not-allowed opacity-60" : "cursor-pointer hover:bg-muted/40",
        checked && "border-primary bg-primary/5",
      )}
    >
      <input type="radio" className="peer sr-only" name={name} value={value} checked={checked} disabled={disabled} onChange={() => onSelect(value)} />
      <span
        aria-hidden
        className={cn("mt-0.5 grid size-4 shrink-0 place-items-center rounded-full border peer-focus-visible:ring-[3px] peer-focus-visible:ring-ring/50", checked ? "border-2 border-primary" : "border-border bg-background")}
      >
        {checked && <span className="size-2 rounded-full bg-primary" />}
      </span>
      <span className="min-w-0">
        <span className="flex flex-wrap items-center gap-2 text-sm font-medium">{title}{badge}</span>
        {description != null && <span className="mt-0.5 block text-xs text-muted-foreground">{description}</span>}
      </span>
    </label>
  );
}

export function Stepper({ steps, current }: { steps: string[]; current: number }) {
  return (
    <ol className="flex items-center gap-2" aria-label="Steps">
      {steps.map((step, i) => (
        <li key={step} className={cn("flex items-center gap-2", i < steps.length - 1 && "flex-1")} aria-current={i === current ? "step" : undefined}>
          <span
            className={cn(
              "grid size-[22px] shrink-0 place-items-center rounded-full border text-[11px] font-semibold",
              i < current && "border-primary bg-primary text-primary-foreground",
              i === current && "border-primary text-primary",
              i > current && "border-border bg-background",
            )}
          >
            {i < current ? <Check className="size-3" aria-hidden /> : i + 1}
          </span>
          <span className={cn("text-xs", i === current ? "font-semibold" : i > current && "text-muted-foreground")}>{step}</span>
          {i < steps.length - 1 && <span aria-hidden className="h-px min-w-[18px] flex-1 bg-border" />}
        </li>
      ))}
    </ol>
  );
}

/** A Tokamak model id: short name over the full catalog id, with an optional colour swatch. */
export function ModelCell({ name, sub, color }: { name: ReactNode; sub?: ReactNode; color?: string }) {
  return (
    <div className="flex min-w-0 items-center gap-2">
      {color && <span aria-hidden className="inline-block size-2 shrink-0 rounded-sm" style={{ background: color }} />}
      <div className="min-w-0">
        <div className="truncate text-sm font-medium">{name}</div>
        {sub != null && <div className="truncate text-[11px] text-muted-foreground">{sub}</div>}
      </div>
    </div>
  );
}

export function ShareBar({ share, color }: { share: number; color: string }) {
  const pct = Math.max(0, Math.min(100, share * 100));
  return (
    <div className="flex items-center gap-2">
      <div className="h-1.5 w-full min-w-[60px] overflow-hidden rounded-full bg-muted">
        <div className="h-full rounded-full" style={{ width: `${pct}%`, background: color }} />
      </div>
      <span className="w-[42px] shrink-0 text-right text-xs tabular-nums text-muted-foreground">{pct.toFixed(1)}%</span>
    </div>
  );
}

/** Small table primitives matching the analytics tables (dense, uppercase headings). */
export function DataTable({ head, children, "data-testid": testId, className }: { head: { label: ReactNode; right?: boolean; className?: string }[]; children: ReactNode; "data-testid"?: string; className?: string }) {
  return (
    <div className={cn("min-w-0 overflow-x-auto", className)}>
      <table className="w-full text-sm tabular-nums" data-testid={testId}>
        <thead>
          <tr className="border-b border-border text-left text-[11px] uppercase tracking-wider text-muted-foreground">
            {head.map((h, i) => (
              <th key={i} scope="col" className={cn("whitespace-nowrap px-3 py-2 font-semibold", h.right && "text-right", h.className)}>{h.label}</th>
            ))}
          </tr>
        </thead>
        <tbody>{children}</tbody>
      </table>
    </div>
  );
}

export function Row({ children, onClick, className, "data-testid": testId }: { children: ReactNode; onClick?: () => void; className?: string; "data-testid"?: string }) {
  return (
    <tr data-testid={testId} onClick={onClick} className={cn("border-b border-border last:border-b-0 hover:bg-muted/60", onClick && "cursor-pointer", className)}>
      {children}
    </tr>
  );
}

export function Cell({ children, right, className, colSpan }: { children?: ReactNode; right?: boolean; className?: string; colSpan?: number }) {
  return <td colSpan={colSpan} className={cn("px-3 py-2.5 align-middle", right && "text-right", className)}>{children}</td>;
}
