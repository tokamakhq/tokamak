import { useState, type ReactNode } from "react";
import { Link } from "@tanstack/react-router";
import { X } from "lucide-react";
import { cn } from "@/lib/utils";

import { normalizeTag, statusTone, type Tone } from "./capture-model";

// Small presentational pieces the capture pages share: tag chips, the status
// pill, link tabs, a tag editor and a key/value list. Kept apart from the
// pages so each page file stays about its data.

export function TagChip({ tag, tone = "muted", onRemove }: { tag: string; tone?: "muted" | "info"; onRemove?: () => void }) {
  return (
    <span
      className={cn(
        "inline-flex max-w-full items-center gap-1 rounded border px-1.5 py-px font-mono text-[11px] leading-4",
        tone === "info" ? "border-info/30 bg-info/10 text-info" : "border-border bg-muted text-muted-foreground",
      )}
    >
      <span className="truncate">{tag}</span>
      {onRemove ? (
        <button type="button" onClick={onRemove} aria-label={`Remove ${tag}`} className="shrink-0 cursor-pointer hover:text-foreground">
          <X className="size-3" aria-hidden />
        </button>
      ) : null}
    </span>
  );
}

export function TagChips({ tags, tone, max, className }: { tags: string[]; tone?: "muted" | "info"; max?: number; className?: string }) {
  if (!tags.length) return null;
  const shown = max ? tags.slice(0, max) : tags;
  return (
    <span className={cn("flex flex-wrap gap-1", className)}>
      {shown.map((t) => <TagChip key={t} tag={t} tone={tone} />)}
      {max && tags.length > max ? <span className="text-[11px] text-muted-foreground">+{tags.length - max}</span> : null}
    </span>
  );
}

const TONE_CLASS: Record<Tone, string> = {
  success: "border-success/30 bg-success/10 text-success",
  warning: "border-warning/30 bg-warning/10 text-warning",
  destructive: "border-destructive/30 bg-destructive/10 text-destructive",
  info: "border-info/30 bg-info/10 text-info",
  muted: "border-border bg-muted text-muted-foreground",
};

export function Pill({ tone = "muted", children, className, title }: { tone?: Tone; children: ReactNode; className?: string; title?: string }) {
  return (
    <span title={title} className={cn("inline-flex items-center gap-1 whitespace-nowrap rounded-full border px-2 py-px text-[11px] font-medium tabular-nums", TONE_CLASS[tone], className)}>
      {children}
    </span>
  );
}

export function StatusPill({ status, suffix }: { status: number; suffix?: string }) {
  return <Pill tone={statusTone(status)}>{status || "—"}{suffix ? ` · ${suffix}` : ""}</Pill>;
}

/**
 * Route tabs: a row of links styled like @tokamak/ui TabsList, for sibling
 * pages that read as one surface (Settings: General | Data capture).
 */
export function LinkTabs({ tabs, active, label }: { tabs: { id: string; label: string; to: string }[]; active: string; label: string }) {
  return (
    <nav aria-label={label} className="inline-flex w-fit max-w-full flex-wrap items-center gap-0.5 rounded-lg bg-muted/60 p-0.5">
      {tabs.map((t) => (
        <Link
          key={t.id}
          to={t.to as "/"}
          aria-current={t.id === active ? "page" : undefined}
          className={cn(
            "inline-flex items-center justify-center rounded-md px-3 py-1 text-[13px] font-medium text-muted-foreground transition-colors hover:text-foreground",
            t.id === active && "bg-background text-foreground shadow-sm",
          )}
        >
          {t.label}
        </Link>
      ))}
    </nav>
  );
}

/** Insights' sibling surfaces; "Captured data" only renders for admins with capture on. */
export function InsightsTabs({ active, captureOn }: { active: "overview" | "activities" | "captures" | "sessions" | "exports"; captureOn: boolean }) {
  const tabs = [
    { id: "overview", label: "Overview", to: "/insights" },
    { id: "activities", label: "Activities", to: "/activities" },
    ...(captureOn
      ? [
          { id: "captures", label: "Captured data", to: "/insights/captures" },
          { id: "sessions", label: "Captured sessions", to: "/insights/captures/sessions" },
          { id: "exports", label: "Exports", to: "/insights/captures/exports" },
        ]
      : []),
  ];
  return <LinkTabs tabs={tabs} active={active} label="Insights sections" />;
}

/**
 * Chips plus a free-text input: Enter or comma adds, Backspace on an empty
 * input removes the last. The value is the list; the draft stays local.
 */
export function TagInput({ value, onChange, placeholder = "Add tag…", disabled, ariaLabel, className }: {
  value: string[];
  onChange: (next: string[]) => void;
  placeholder?: string;
  disabled?: boolean;
  ariaLabel: string;
  className?: string;
}) {
  const [draft, setDraft] = useState("");
  const commit = () => {
    const tag = normalizeTag(draft.replace(/,$/, ""));
    setDraft("");
    if (tag && !value.includes(tag)) onChange([...value, tag]);
  };
  return (
    <div className={cn("flex min-h-9 flex-wrap items-center gap-1 rounded-md border border-input bg-background px-2 py-1 focus-within:ring-[3px] focus-within:ring-ring/50", disabled && "opacity-50", className)}>
      {value.map((t) => <TagChip key={t} tag={t} onRemove={disabled ? undefined : () => onChange(value.filter((x) => x !== t))} />)}
      <input
        aria-label={ariaLabel}
        disabled={disabled}
        value={draft}
        placeholder={value.length ? "" : placeholder}
        onChange={(e) => setDraft(e.target.value)}
        onKeyDown={(e) => {
          if (e.key === "Enter" || e.key === ",") {
            e.preventDefault();
            commit();
          } else if (e.key === "Backspace" && draft === "" && value.length) {
            onChange(value.slice(0, -1));
          }
        }}
        onBlur={commit}
        className="min-w-24 flex-1 bg-transparent py-0.5 text-sm outline-none placeholder:text-muted-foreground"
      />
    </div>
  );
}

/** A labelled key/value grid (the drawer's Metadata tab, the session meta). */
export function KeyValueList({ rows, className }: { rows: { label: string; value: ReactNode }[]; className?: string }) {
  return (
    <dl className={cn("grid grid-cols-[minmax(7rem,12rem)_1fr] gap-x-4 gap-y-2.5 text-sm", className)}>
      {rows.map((r) => (
        <div key={r.label} className="contents">
          <dt className="text-muted-foreground">{r.label}</dt>
          <dd className="min-w-0 break-words">{r.value}</dd>
        </div>
      ))}
    </dl>
  );
}

/** A radio card: title and one line of explanation (capture mode, destination, export format). */
export function Choice({ active, disabled, onClick, title, body }: { active: boolean; disabled?: boolean; onClick: () => void; title: string; body: string }) {
  return (
    <button
      type="button"
      role="radio"
      aria-checked={active}
      disabled={disabled}
      onClick={onClick}
      className={cn("cursor-pointer rounded-lg border p-3 text-left transition-colors disabled:cursor-not-allowed disabled:opacity-50", active ? "border-primary bg-primary/5 ring-1 ring-primary" : "border-border hover:bg-accent/50")}
    >
      <span className="block text-sm font-semibold">{title}</span>
      <span className="mt-1 block text-xs text-muted-foreground">{body}</span>
    </button>
  );
}
