// shared.tsx — the small presentational pieces the directory list and the
// person page both use, so a status reads identically in a table row and in a
// page header.
import type { ReactNode } from "react";

import { cn } from "@/lib/utils";
import {
  compactNumber,
  orgLabel,
  personStatus,
  type StatusBadge,
} from "@/lib/people-status";
import type { Person } from "@/services/people-service";

const TONE: Record<StatusBadge["tone"], string> = {
  ok: "bg-success/10 text-success",
  warn: "bg-warning/10 text-warning",
  bad: "bg-destructive/10 text-destructive",
  muted: "bg-muted text-muted-foreground",
};

export function Pill({
  tone = "muted",
  children,
  dot = false,
  className,
}: {
  tone?: StatusBadge["tone"];
  children: ReactNode;
  dot?: boolean;
  className?: string;
}) {
  return (
    <span
      className={cn(
        "inline-flex items-center gap-1.5 whitespace-nowrap rounded-full px-2 py-0.5 text-xs font-medium",
        TONE[tone],
        className,
      )}
    >
      {dot && <span className="size-1.5 rounded-full bg-current" aria-hidden />}
      {children}
    </span>
  );
}

export function StatusPill({ person, now }: { person: Person; now?: number }) {
  const badge = personStatus(person, now);
  return (
    <Pill tone={badge.tone} dot>
      {badge.label}
    </Pill>
  );
}

/**
 * The organization cell. "Individual" is rendered as a muted pill rather than
 * a named one, because it is the absence of a company rather than the name of
 * an organization — showing the auto-provisioned personal org's generated
 * name here would read as a tenant that does not exist.
 */
export function OrgPill({ person }: { person: Person }) {
  const { label, individual } = orgLabel(person);
  const extra = person.org_count > 1 ? `+${person.org_count - 1} more` : "";
  return (
    <span className="flex flex-wrap items-center gap-1.5">
      <Pill tone={individual ? "muted" : "ok"}>{label}</Pill>
      {person.primary_org_role && !individual && (
        <span className="text-xs capitalize text-muted-foreground">
          {person.primary_org_role}
        </span>
      )}
      {extra && <span className="text-xs text-muted-foreground">{extra}</span>}
    </span>
  );
}

export function Avatar({
  name,
  email,
  picture,
  size = 30,
}: {
  name?: string;
  email?: string;
  picture?: string;
  size?: number;
}) {
  const source = name || email || "?";
  const initials = source
    .replace(/@.*$/, "")
    .split(/[\s._-]+/)
    .filter(Boolean)
    .slice(0, 2)
    .map((part) => part[0]?.toUpperCase() ?? "")
    .join("");

  if (picture) {
    return (
      <img
        src={picture}
        alt=""
        width={size}
        height={size}
        className="shrink-0 rounded-full object-cover"
        style={{ width: size, height: size }}
      />
    );
  }
  return (
    <span
      aria-hidden
      className="flex shrink-0 items-center justify-center rounded-full bg-primary/10 font-semibold text-primary"
      style={{ width: size, height: size, fontSize: Math.max(10, size / 2.7) }}
    >
      {initials || "?"}
    </span>
  );
}

/**
 * A seven-day request sparkline.
 *
 * Rendered as fixed-width bars with a floor of one pixel so a day with a
 * handful of requests is visibly different from a day with none — the whole
 * point of the column is spotting the day someone stopped.
 */
export function Sparkline({
  values,
  height = 18,
}: {
  values?: number[];
  height?: number;
}) {
  if (!values || values.length === 0 || values.every((v) => v === 0)) {
    return <span className="text-xs text-muted-foreground">—</span>;
  }
  const max = Math.max(...values, 1);
  return (
    <span
      className="inline-flex items-end gap-[2px]"
      style={{ height }}
      title={`${compactNumber(values.reduce((a, b) => a + b, 0))} requests over ${values.length} days`}
    >
      {values.map((value, index) => (
        <span
          key={index}
          className={cn(
            "w-1 rounded-sm",
            value > 0 ? "bg-primary/60" : "bg-muted",
          )}
          style={{
            height: value > 0 ? Math.max(2, (value / max) * height) : 2,
          }}
        />
      ))}
    </span>
  );
}

/** A labelled figure for the person page's tile row. */
export function Tile({
  label,
  value,
  hint,
  tone,
}: {
  label: string;
  value: ReactNode;
  hint?: ReactNode;
  tone?: "default" | "bad";
}) {
  return (
    <div
      className={cn(
        "min-w-0 flex-1 rounded-lg border border-border bg-card px-3.5 py-3",
        tone === "bad" && "border-destructive/40",
      )}
    >
      <p className="text-xs text-muted-foreground">{label}</p>
      <p
        className={cn(
          "mt-1 truncate text-xl font-semibold tabular-nums",
          tone === "bad" && "text-destructive",
        )}
      >
        {value}
      </p>
      {hint != null && (
        <p className="mt-0.5 truncate text-xs text-muted-foreground">{hint}</p>
      )}
    </div>
  );
}

/**
 * The value a column shows when auth could not be reached.
 *
 * A dash, never a zero: "we could not ask" and "the answer is none" are
 * different facts, and a directory that renders the first as the second is
 * quietly wrong at exactly the moment an operator is investigating.
 */
export function Unknown() {
  return (
    <span className="text-muted-foreground" title="Not available right now">
      —
    </span>
  );
}
