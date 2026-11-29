import type { ReactNode } from "react";
import { AlertTriangle, Info } from "lucide-react";
import { Badge } from "@tokamak/ui";

import { cn } from "@/lib/utils";
import type { GuardrailAction, GuardrailEnforcement, GuardrailRule } from "@/services/guardrail-service";
import { ACTION_CLASS, ACTION_LABEL, ENFORCEMENT_NOTICE, ruleChips, type RuleChip } from "./guardrail-model";

// Presentational pieces the guardrail tabs share: the action badge (one hue per
// action: block red, mask amber, cloak teal, flag blue), the rule chips on a
// policy card, the enforcement banner and a small callout.

export function ActionBadge({ action, children, className }: { action: GuardrailAction; children?: ReactNode; className?: string }) {
  return (
    <Badge variant="outline" className={cn("text-[11px]", ACTION_CLASS[action], className)}>
      {children ?? ACTION_LABEL[action]}
    </Badge>
  );
}

export function RuleChipList({ rules, muted, max = 6 }: { rules: GuardrailRule[]; muted?: boolean; max?: number }) {
  const chips: RuleChip[] = ruleChips(rules);
  if (!chips.length) return <p className="text-xs text-muted-foreground">No rules switched on.</p>;
  return (
    <div className={cn("flex flex-wrap gap-1.5", muted && "opacity-60")}>
      {chips.slice(0, max).map((c) => (
        <ActionBadge key={c.key} action={c.action}>{c.label}</ActionBadge>
      ))}
      {chips.length > max ? <span className="self-center text-[11px] text-muted-foreground">+{chips.length - max}</span> : null}
    </div>
  );
}

export function EnforcementBanner({ enforcement }: { enforcement: GuardrailEnforcement | undefined }) {
  if (!enforcement || enforcement === "enforce") return null;
  return (
    <Callout tone="warning" title={enforcement === "off" ? "Screening is off" : "Flag only"}>
      {ENFORCEMENT_NOTICE[enforcement]}
    </Callout>
  );
}

export function Callout({ tone = "info", title, children, className }: { tone?: "info" | "warning" | "muted"; title?: string; children: ReactNode; className?: string }) {
  const Icon = tone === "warning" ? AlertTriangle : Info;
  return (
    <div
      role={tone === "warning" ? "alert" : "note"}
      className={cn(
        "flex items-start gap-2 rounded-lg border px-3 py-2.5 text-sm",
        tone === "warning" && "border-warning/30 bg-warning/10",
        tone === "info" && "border-info/30 bg-info/10",
        tone === "muted" && "border-border bg-muted/60",
        className,
      )}
    >
      <Icon className={cn("mt-0.5 size-4 shrink-0", tone === "warning" ? "text-warning" : tone === "info" ? "text-info" : "text-muted-foreground")} aria-hidden />
      <p className="min-w-0">
        {title ? <span className="mr-1.5 font-semibold">{title}</span> : null}
        <span className="text-muted-foreground">{children}</span>
      </p>
    </div>
  );
}

/** A 7-day stacked bar of matches per action, from the overview's daily counts. */
export function DailyBars({ days, height = 36 }: { days: { day: string; block: number; mask: number; cloak: number; flag: number }[]; height?: number }) {
  if (!days.length) return null;
  const totals = days.map((d) => d.block + d.mask + d.cloak + d.flag);
  const max = Math.max(...totals, 1);
  const order: GuardrailAction[] = ["block", "mask", "cloak", "flag"];
  const fill: Record<GuardrailAction, string> = { block: "bg-destructive/70", mask: "bg-warning/70", cloak: "bg-chart-7/70", flag: "bg-info/70" };
  return (
    <div className="flex items-end gap-1" style={{ height }} aria-hidden>
      {days.map((d, i) => (
        <div key={d.day} className="flex flex-1 flex-col-reverse overflow-hidden rounded-sm bg-muted" style={{ height: "100%" }} title={`${d.day}: ${totals[i].toLocaleString("en-US")} matches`}>
          {order.map((a) => (d[a] ? <div key={a} className={fill[a]} style={{ height: `${(d[a] / max) * 100}%` }} /> : null))}
        </div>
      ))}
    </div>
  );
}

/** A labelled field row: label, control, optional hint. */
export function Field({ label, hint, children, htmlFor }: { label: string; hint?: ReactNode; children: ReactNode; htmlFor?: string }) {
  return (
    <div className="space-y-1.5">
      <label htmlFor={htmlFor} className="text-sm font-medium">{label}</label>
      {children}
      {hint ? <p className="text-xs text-muted-foreground">{hint}</p> : null}
    </div>
  );
}
