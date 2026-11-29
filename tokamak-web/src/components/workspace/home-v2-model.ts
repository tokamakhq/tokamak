// Home v2: the few numbers Home shows, and the things it asks you to do.
//
// Home answers "where do I stand right now?": what I can still spend, what I
// worked on today, what needs me. Everything here is pure so it can be tested
// without a DOM; the page only renders these results. Analytics keeps the
// totals, Insights keeps who worked on what.

export type HomeSeverity = "crit" | "warn" | "info";

/** The pages Home links to; a literal union so the router can type-check every button. */
export type HomeRoute = "/settings/usage" | "/admin/organization/limits" | "/settings/billing" | "/agents" | "/cli" | "/admin/organization/members";

export interface HomeMeter {
  key: string;
  label: string;
  scope: UsageLimitScopeKind;
  scopeId: number | null;
  /** USD figures as numbers for the bar; the page formats them. */
  used: number;
  limit: number;
  remaining: number;
  /** 0..100, capped. */
  pct: number;
  windowEnd: string;
  blocking: boolean;
}

export function num(value: string | number | undefined | null): number {
  if (value === undefined || value === null) return 0;
  const n = typeof value === "number" ? value : Number(value);
  return Number.isFinite(n) ? n : 0;
}

/**
 * The cost budgets that apply to the caller's requests right now, tightest
 * first. Only policies with a USD limit become meters: a request cap is a
 * control, not headroom you can spend.
 */
export function budgetMeters(
  status: UsageLimitStatus | null | undefined,
  names: { you: string; organization: string; teams: Record<number, string> },
): HomeMeter[] {
  if (!status) return [];
  const meters: HomeMeter[] = [];
  for (const d of status.decisions ?? []) {
    const limit = num(d.limit?.cost_usd);
    if (limit <= 0) continue;
    const cents = (n: number) => Math.round(n * 100) / 100;
    const used = cents(num(d.used?.cost_usd) + num(d.reserved?.cost_usd));
    const remaining = cents(Math.max(0, d.remaining?.cost_usd != null ? num(d.remaining.cost_usd) : limit - used));
    const scope = d.policy.scope_kind;
    const scopeId = d.policy.scope_id ?? null;
    const label =
      scope === "user"
        ? names.you
        : scope === "team"
          ? (scopeId != null && names.teams[scopeId]) || "Your team"
          : scope === "organization"
            ? names.organization
            : "Platform";
    meters.push({
      key: `${scope}:${scopeId ?? 0}:${d.policy.id}`,
      label,
      scope,
      scopeId,
      used,
      limit,
      remaining,
      pct: Math.min(100, Math.round((used / limit) * 100)),
      windowEnd: d.window.window_end,
      blocking: d.policy.enforcement_mode === "block",
    });
  }
  return meters.sort((a, b) => b.pct - a.pct);
}

/** Whole days from now until an ISO instant; 0 when it has passed or is unreadable. */
export function daysUntil(iso: string, now: Date = new Date()): number {
  const t = Date.parse(iso);
  if (!Number.isFinite(t)) return 0;
  return Math.max(0, Math.ceil((t - now.getTime()) / 86_400_000));
}

/** Credit ÷ daily burn; null when there is no burn to divide by. */
export function runwayDays(available: string | number, spendPerDay: number): number | null {
  if (!Number.isFinite(spendPerDay) || spendPerDay <= 0) return null;
  return Math.floor(num(available) / spendPerDay);
}

export interface HomeAction {
  key: string;
  severity: HomeSeverity;
  title: string;
  detail: string;
  /** Where the button goes. */
  to: HomeRoute;
  label: string;
}

export interface NeedsYouInput {
  meters: HomeMeter[];
  /** The organization's wallet, when the caller may see billing and billing is enforced. */
  wallet?: { available: string | number; burnPerDay: number } | null;
  /** Share (0..1) of the caller's usage cost with no agent attributed, when known. */
  unattributedShare?: number | null;
  canManageLimits: boolean;
  now?: Date;
}

export const money = (n: number): string =>
  `$${n.toLocaleString("en-US", { minimumFractionDigits: 2, maximumFractionDigits: 2 })}`;

/**
 * Only things the reader can act on, most urgent first, at most four. A
 * meter past 85% is a warning; past 95% and blocking, it is critical because
 * the next request may be refused. A wallet under 30 days of runway warns,
 * under 14 is critical. Nothing here is a report.
 */
export function needsYou(input: NeedsYouInput): HomeAction[] {
  const now = input.now ?? new Date();
  const out: HomeAction[] = [];
  for (const m of input.meters) {
    if (m.pct < 85) continue;
    const crit = m.pct >= 95 && m.blocking;
    const days = daysUntil(m.windowEnd, now);
    out.push({
      key: `meter:${m.key}`,
      severity: crit ? "crit" : "warn",
      title: `${m.label} budget is at ${m.pct}%`,
      detail: `${money(m.remaining)} left of ${money(m.limit)}${days > 0 ? ` until it resets in ${days} day${days === 1 ? "" : "s"}` : ""}.${crit ? " Requests stop at the cap." : ""}`,
      to: input.canManageLimits ? "/admin/organization/limits" : "/settings/usage",
      label: input.canManageLimits ? "Review limit" : "See budget",
    });
  }
  if (input.wallet) {
    const days = runwayDays(input.wallet.available, input.wallet.burnPerDay);
    if (days !== null && days < 30) {
      out.push({
        key: "wallet:runway",
        severity: days < 14 ? "crit" : "warn",
        title: `Wallet runway is ${days} day${days === 1 ? "" : "s"}`,
        detail: `${money(num(input.wallet.available))} left at the last 7 days' burn of ${money(input.wallet.burnPerDay)} a day. Every request is refused at zero.`,
        to: "/settings/billing",
        label: "Add credit",
      });
    }
  }
  if (input.unattributedShare != null && input.unattributedShare >= 0.5) {
    out.push({
      key: "agents:unattributed",
      severity: "info",
      title: `${Math.round(input.unattributedShare * 100)}% of your usage has no agent`,
      detail: "Assign an agent to the keys you use so the spend is attributed. It applies to future requests only.",
      to: "/agents",
      label: "Assign agents",
    });
  }
  const rank: Record<HomeSeverity, number> = { crit: 0, warn: 1, info: 2 };
  return out.sort((a, b) => rank[a.severity] - rank[b.severity]).slice(0, 4);
}

/** The one thing worth a banner: the most urgent warning or critical item, if any. */
export function homeNotice(actions: HomeAction[]): HomeAction | null {
  return actions.find((a) => a.severity !== "info") ?? null;
}

export interface SetupStep {
  key: string;
  title: string;
  detail: string;
  done: boolean;
  to: HomeRoute;
}

export interface SetupFacts {
  /** Requests the caller made in the last 30 days; null while unknown. */
  requests: number | null;
  /** Coding sessions seen in the last 90 days; null while unknown. */
  sessions: number | null;
  /** Whether the organization has Insights on; false drops the launch step (it could never complete), null while unknown keeps it undone. */
  insights: boolean | null;
  /** Cost budgets applying to the caller; null while unknown. */
  budgets: number | null;
  owner: boolean;
  /** Members of the organization (owner only); null while unknown. */
  members: number | null;
  /** Enabled budget policies in the organization (owner only); null while unknown. */
  orgPolicies: number | null;
}

/** The checklist; an unknown fact is an undone step, never a done one. */
export function setupSteps(f: SetupFacts): SetupStep[] {
  const steps: SetupStep[] = [
    { key: "request", title: "Make your first request", detail: "Point a tool at Tokamak with your API key.", done: (f.requests ?? 0) > 0, to: "/cli" },
  ];
  if (f.insights !== false) {
    steps.push({ key: "launch", title: "Launch a coding tool through Tokamak", detail: "tokamak launch records the session, so Home can show your day.", done: (f.sessions ?? 0) > 0, to: "/cli" });
  }
  steps.push({ key: "budget", title: "Know your budgets", detail: "See which limits apply to your requests.", done: (f.budgets ?? 0) > 0, to: "/settings/usage" });
  if (f.owner) {
    steps.push(
      { key: "org-budget", title: "Set a budget", detail: "A limit on the organization or a team before the wallet decides.", done: (f.orgPolicies ?? 0) > 0, to: "/admin/organization/limits" },
      { key: "invite", title: "Invite teammates", detail: "Usage is attributed to people from their first request.", done: (f.members ?? 0) > 1, to: "/admin/organization/members" },
    );
  }
  return steps;
}

/** "resets in 8 days", "resets in 1 day", or "" once the window has passed. */
export function resetText(windowEnd: string, now: Date = new Date()): string {
  const days = daysUntil(windowEnd, now);
  return days > 0 ? `resets in ${days} day${days === 1 ? "" : "s"}` : "";
}

export function greeting(now: Date, name: string | undefined | null): string {
  const h = now.getHours();
  const part = h < 5 ? "evening" : h < 12 ? "morning" : h < 18 ? "afternoon" : "evening";
  const first = (name ?? "").trim().split(/\s+/)[0];
  return first ? `Good ${part}, ${first}` : `Good ${part}`;
}

/** Average USD per day over a series of daily points (the last-7-day burn). */
export function dailyBurn(points: { estimated_cost_usd: string | number }[], days: number): number {
  if (days <= 0) return 0;
  return points.reduce((acc, p) => acc + num(p.estimated_cost_usd), 0) / days;
}

/** Seconds → "3h 40m", "12m", "0m". */
export function formatHours(seconds: number | null | undefined): string {
  if (seconds == null || !Number.isFinite(seconds) || seconds <= 0) return "0m";
  // Round to whole minutes first so 3570 s is "1h 00m", never "60m".
  const total = Math.round(seconds / 60);
  const h = Math.floor(total / 60);
  const m = total % 60;
  return h > 0 ? `${h}h ${String(m).padStart(2, "0")}m` : `${m}m`;
}

/** Share of a breakdown's cost carried by the "unassigned" agent row, or null when there is no cost. */
export function unattributedShare(rows: { key: string; estimated_cost_usd: string | number }[] | undefined): number | null {
  if (!rows) return null;
  const total = rows.reduce((acc, r) => acc + num(r.estimated_cost_usd), 0);
  if (total <= 0) return null;
  const none = rows.filter((r) => r.key === "none" || r.key === "" || r.key === "0").reduce((acc, r) => acc + num(r.estimated_cost_usd), 0);
  return none / total;
}
