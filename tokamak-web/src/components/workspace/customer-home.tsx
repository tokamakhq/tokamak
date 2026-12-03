import { useEffect, useMemo, useState } from "react";
import { Link, useLocation } from "@tanstack/react-router";
import { AlertTriangle, ArrowRight, Check, OctagonAlert } from "lucide-react";
import { Button, Card, CardContent, CardHeader, CardTitle, Progress } from "@tokamak/ui";
import {
  DayCalendar,
  DigestPanel,
  LivePill,
  SessionSheet,
  SessionsTable,
  formatCurrency,
  formatInt,
  fillSeries,
  formatPercent,
  localTZOffset,
  queryKey,
  useAnalyticsQuery,
  useDigest,
  useInsightsData,
  windowForPreset,
  type InsightsQuery,
  type InsightsSource,
  type InsightsViewState,
} from "@tokamak/analytics";
import {
  meAnalyticsSource,
  orgAnalyticsSource,
  teamAnalyticsSource,
  type AnalyticsIdentity,
  type MyTeam,
} from "@/services/analytics-service";
import { myInsightsSource } from "@/services/insights-service";
import { usageLimitService } from "@/services/admin-service";
import { organizationBudgetService } from "@/services/usage-limits-service";
import { useAuth } from "@/stores/auth-store";
import { resolveActiveOrganization, useOrganizationStore } from "@/stores/organization-store";
import { PlatformPermissions, useOrgPermission, usePlatformRbacStore } from "@/stores/platform-rbac-store";
import { useBillingStore } from "@/stores/billing-store";
import { useBillingAvailability } from "@/stores/deployment-store";
import { ORG_FEATURE_INSIGHTS, ORG_FEATURE_INSIGHTS_PROMPT_SUMMARIES, orgFeatureOn, useOrgFeatures } from "@/stores/org-features-store";
import { noticeSnoozed, useHomePreferences } from "@/stores/home-preferences-store";
import { useLoaded, useMyTeams, useOrgMembers } from "@/components/people/people-data";
import { homeScope, investigationSearch } from "./home-model";
import {
  budgetMeters,
  dailyBurn,
  formatHours,
  greeting,
  homeNotice,
  money,
  needsYou,
  num,
  resetText,
  setupSteps,
  unattributedShare,
  type HomeAction,
  type HomeMeter,
  type HomeSeverity,
} from "./home-v2-model";

// Home answers one question: where do I stand right now? What I can still
// spend, what I worked on today, what needs me. Analytics keeps the totals,
// Insights keeps who worked on what, People keeps who is here. Nothing on
// this page is a report: every number is present tense and second person,
// and every item in "Needs you" has a button.

export function CustomerHome() {
  const user = useAuth((s) => s.user);
  const orgId = useOrganizationStore((s) => s.activeOrganizationId);
  const orgs = useOrganizationStore((s) => s.organizations);
  const org = resolveActiveOrganization(orgs, orgId);
  const canManageLimits = useOrgPermission(PlatformPermissions.OrgUsageLimits, org?.id);
  const checked = usePlatformRbacStore((s) => s.lastCheckedAt !== null);
  const error = usePlatformRbacStore((s) => s.lastError);
  const retry = usePlatformRbacStore((s) => s.loadPlatformAccess);
  const switching = useOrganizationStore((s) => s.isSwitching);
  if (error)
    return (
      <div role="alert" className="space-y-3">
        <h1 className="text-2xl font-semibold">Home</h1>
        <p>Could not verify your access. Your budgets and sessions are unavailable until permissions load.</p>
        <Button onClick={() => void retry(true)}>Retry access</Button>
      </div>
    );
  if (!checked || !org || !user?.id || switching) return <p role="status">Loading your workspace…</p>;
  return (
    <ScopedHome
      key={`${user.id}:${org.id}`}
      orgId={org.id}
      orgName={org.name}
      personal={Boolean(org.is_personal)}
      userId={user.id}
      userName={user.name}
      canManageLimits={canManageLimits}
    />
  );
}

const EMPTY_FILTERS = {} as const;

function ScopedHome({ orgId, orgName, personal, userId, userName, canManageLimits }: { orgId: number; orgName: string; personal: boolean; userId: string; userName?: string | null; canManageLimits: boolean }) {
  // The wallet needs both the permission and a deployment that ships billing
  // (not Tokamak Lite); nothing reads it until the deployment has answered.
  const billingAvailable = useBillingAvailability() === true;
  const canBill = useOrgPermission(PlatformPermissions.OrgBillingView, orgId) && billingAvailable;
  const canDirectory = useOrgPermission(PlatformPermissions.OrgMembersView, orgId);
  const location = useLocation();
  const orgFeatures = useOrgFeatures(orgId);
  // Unknown is not off: while the switches load (or if the read failed) the
  // Insights blocks show a loading state, never "switched off".
  const featuresKnown = orgFeatures.features !== undefined;
  const insightsOn = featuresKnown && orgFeatureOn(orgFeatures.features, ORG_FEATURE_INSIGHTS);
  const insightsOff = featuresKnown && !insightsOn;
  const summariesOn = insightsOn && orgFeatureOn(orgFeatures.features, ORG_FEATURE_INSIGHTS_PROMPT_SUMMARIES);
  const owner = canManageLimits && !personal;
  const identity = useMemo<AnalyticsIdentity>(() => ({ userId, organizationId: orgId }), [userId, orgId]);
  const now = useMemo(() => new Date(), []);
  const windows = useMemo(() => {
    const d7 = windowForPreset("7d", now);
    return {
      today: windowForPreset("today", now),
      week: windowForPreset("week", now),
      d7,
      // The 14 days ending today: the team card's spend trend, halved for "vs prior 7".
      d14: { start: windowForPreset("7d", new Date(now.getTime() - 7 * 86_400_000)).start, end: d7.end },
      d30: windowForPreset("30d", now),
      d90: windowForPreset("90d", now),
    };
  }, [now]);
  const tz = useMemo(() => localTZOffset(now), [now]);

  // ── the caller's usage (metered, from the me analytics surface) ──
  const me = useMemo(() => meAnalyticsSource(identity), [identity]);
  const usage30 = useAnalyticsQuery(queryKey(me.key, "home-usage", windows.d30), (signal) => me.summary({ window: windows.d30, filters: EMPTY_FILTERS }, signal));
  const usage7 = useAnalyticsQuery(queryKey(me.key, "home-usage", windows.d7), (signal) => me.summary({ window: windows.d7, filters: EMPTY_FILTERS }, signal));
  const agents = useAnalyticsQuery(queryKey(me.key, "home-agents", windows.d30), (signal) => me.breakdown({ window: windows.d30, filters: EMPTY_FILTERS }, "agent", { sort: "cost", limit: 10 }, signal));

  // ── the budgets that apply to my requests ──
  const limits = useLoaded(() => usageLimitService.getCurrentStatus(), [orgId, userId]);
  const myTeams = useMyTeams(orgId);
  const teamNames = useMemo(() => Object.fromEntries((myTeams.data ?? []).map((t) => [t.id, t.name])) as Record<number, string>, [myTeams.data]);
  const meters = useMemo(() => budgetMeters(limits.data, { you: "Your", organization: orgName, teams: teamNames }), [limits.data, orgName, teamNames]);
  const leadTeams = useMemo(() => (myTeams.data ?? []).filter((t) => t.role === "owner" || t.role === "admin"), [myTeams.data]);

  // ── the organization's wallet (owners who may see billing) ──
  const wallet = useWallet(orgId, identity, owner && canBill, windows.d7);
  const orgPolicies = useLoaded(() => organizationBudgetService(orgId).getWorkspace!().then((w) => [...w.policies, ...w.inherited].filter((p) => p.enabled).length), [orgId], owner);
  const orgMembers = useOrgMembers(owner && canDirectory ? orgId : null, owner && canDirectory);

  // ── my sessions (Insights, the member-facing mount) ──
  const my = useMemo(() => myInsightsSource(identity), [identity]);
  const weekQuery = useMemo<InsightsQuery>(() => ({ window: windows.week, filters: EMPTY_FILTERS }), [windows.week]);
  const weekActivity = useAnalyticsQuery(insightsOn ? queryKey(my.key, "home-week", weekQuery, tz) : null, (signal) => my.summary(weekQuery, tz, signal));
  const rhythm = useAnalyticsQuery(insightsOn ? queryKey(my.key, "home-rhythm", windows.d90, tz) : null, (signal) => my.heatmap({ window: windows.d90, filters: EMPTY_FILTERS }, "day", tz, signal), { ttlMs: 10 * 60_000 });

  // ── what needs me ──
  const actions = useMemo(
    () =>
      needsYou({
        meters,
        wallet: wallet.available != null && wallet.burnPerDay != null ? { available: wallet.available, burnPerDay: wallet.burnPerDay } : null,
        unattributedShare: unattributedShare(agents.data?.rows),
        canManageLimits,
        now,
      }),
    [meters, wallet.available, wallet.burnPerDay, agents.data, canManageLimits, now],
  );
  const snoozed = useHomePreferences((s) => s.noticesSnoozed);
  const snooze = useHomePreferences((s) => s.snoozeNotice);
  const notice = homeNotice(actions);
  const showNotice = notice && (notice.severity === "crit" || !noticeSnoozed(snoozed, notice.key, now));

  // ── setup ──
  const setupDismissed = useHomePreferences((s) => Boolean(s.setupDismissed[String(orgId)]));
  const dismissSetup = useHomePreferences((s) => s.dismissSetup);
  const factsKnown = featuresKnown && usage30.data !== undefined && !limits.loading && (!insightsOn || rhythm.data !== undefined);
  const steps = useMemo(
    () =>
      setupSteps({
        requests: usage30.data ? usage30.data.current.request_count : null,
        sessions: rhythm.data ? rhythm.data.total_sessions : null,
        budgets: limits.data ? meters.length : null,
        insights: featuresKnown ? insightsOn : null,
        owner,
        members: orgMembers.data ? orgMembers.data.length : null,
        orgPolicies: orgPolicies.data ?? null,
      }),
    [usage30.data, featuresKnown, insightsOn, rhythm.data, limits.data, meters.length, owner, orgMembers.data, orgPolicies.data],
  );
  const setupVisible = factsKnown && !setupDismissed && steps.some((s) => !s.done);

  const scope = homeScope(personal, canManageLimits);
  const tightest = meters[0];
  const liveNow = weekActivity.data?.live_now ?? 0;
  const dateLine = new Intl.DateTimeFormat(undefined, { weekday: "long", day: "numeric", month: "short" }).format(now);
  const memberships = [orgName, ...(myTeams.data ?? []).map((t) => (t.role === "owner" || t.role === "admin" ? `${t.name} · lead` : t.name))];

  return (
    <div className="min-w-0 space-y-4" data-testid="organization-home">
      {showNotice && notice ? <NoticeBar action={notice} onLater={notice.severity === "crit" ? undefined : () => snooze(notice.key, new Date())} /> : null}
      {(location.search as Record<string, unknown>).notice === "permission-required" ? (
        <p role="status" className="rounded-lg border p-3 text-sm">
          That page requires additional permission in this organization. Choose an available task below.
        </p>
      ) : null}

      <header className="flex flex-wrap items-start justify-between gap-3">
        <div className="min-w-0">
          <h1 className="text-2xl font-semibold tracking-tight">{greeting(now, userName)}</h1>
          <p className="mt-1 text-sm text-muted-foreground">
            {dateLine} · {memberships.join(" · ")}
          </p>
        </div>
        {insightsOn && liveNow > 0 ? (
          <span className="inline-flex items-center gap-2 rounded-lg border bg-card px-3 py-2 text-sm" data-testid="home-live">
            <LivePill />
            <b className="font-semibold">{liveNow}</b> of your sessions live now
          </span>
        ) : null}
      </header>

      {setupVisible ? <SetupCard steps={steps} onDismiss={() => dismissSetup(orgId)} /> : null}

      <Card className="min-w-0" data-testid="home-glance">
        <CardHeader className="pb-3"><div className="flex flex-wrap items-start justify-between gap-3">
          <div>
            <CardTitle className="text-sm">Today at a glance</CardTitle>
            <p className="mt-0.5 text-xs text-muted-foreground">Budget, hours and what is running. Totals live in Analytics.</p>
          </div>
          <Link to="/analytics" search={investigationSearch(orgId, scope, "7d")} aria-label="Open Analytics" className="text-xs text-muted-foreground hover:text-foreground hover:underline">
            Analytics
          </Link>
        </div></CardHeader>
        <CardContent className="grid gap-4 sm:grid-cols-2 xl:grid-cols-4 xl:gap-0 xl:divide-x">
          {owner && canBill ? (
            <GlanceTile label="Wallet" aside="credit" value={wallet.available != null ? money(num(wallet.available)) : wallet.loading ? "Loading…" : "Unavailable"} bar={wallet.runwayDays != null ? { pct: Math.min(100, Math.round((wallet.runwayDays / 60) * 100)), tone: wallet.runwayDays < 14 ? "crit" : wallet.runwayDays < 30 ? "warn" : "good" } : undefined} foot={wallet.runwayDays != null ? `${wallet.runwayDays} days of runway at the last 7 days' burn` : wallet.available == null ? (wallet.loading ? "Reading the balance…" : "Balance unavailable, or billing is not enforced here") : wallet.burnPerDay === 0 ? "No spend in the last 7 days" : "Runway needs the last 7 days' spend"} />
          ) : (
            <BudgetTile meter={tightest} loading={limits.loading || usage30.isLoading} failed={Boolean(usage30.error)} spent30={usage30.data ? usage30.data.current.estimated_cost_usd : null} />
          )}
          {!featuresKnown ? (
            <GlanceTile label="Hours worked" aside="this week" value="Loading…" foot="Checking the organization's Insights switch" />
          ) : insightsOn ? (
            <GlanceTile label="Hours worked" aside="this week" value={weekActivity.data ? formatHours(weekActivity.data.active_seconds) : weekActivity.isLoading ? "Loading…" : "—"} foot={weekActivity.data ? `${formatInt(weekActivity.data.sessions)} session${weekActivity.data.sessions === 1 ? "" : "s"} · ${formatInt(weekActivity.data.prompts)} prompts` : "Sessions launched through Tokamak"} />
          ) : (
            <GlanceTile label="Spent" aside="last 7 days" value={usage7.data ? formatCurrency(usage7.data.current.estimated_cost_usd) : usage7.error ? "Unavailable" : "Loading…"} foot={usage7.data ? `${formatInt(usage7.data.current.request_count)} requests` : "Metered request cost"} />
          )}
          {!featuresKnown ? (
            <GlanceTile label="Live now" value="Loading…" />
          ) : insightsOn ? (
            <GlanceTile label="Live now" aside={liveNow > 0 ? <LivePill /> : undefined} value={weekActivity.data ? `${liveNow} ${liveNow === 1 ? "session" : "sessions"}` : weekActivity.isLoading ? "Loading…" : "—"} foot={weekActivity.data?.by_client?.length ? weekActivity.data.by_client.map((c) => c.client).slice(0, 3).join(" · ") : "Coding tools connected this week"} />
          ) : (
            <GlanceTile label="Requests" aside="last 30 days" value={usage30.data ? formatInt(usage30.data.current.request_count) : usage30.error ? "Unavailable" : "Loading…"} foot={usage30.data ? `${formatCurrency(usage30.data.current.estimated_cost_usd)} metered` : "Metered by the gateway"} />
          )}
          <GlanceTile label="Needs you" aside={actions.length ? <SeverityIcon severity={actions[0].severity} /> : undefined} value={`${actions.length} ${actions.length === 1 ? "item" : "items"}`} foot={actions.length ? actions.map((a) => a.label.toLowerCase()).join(" · ") : "Nothing is waiting on you"} />
        </CardContent>
      </Card>

      <div className="grid gap-4 lg:grid-cols-12">
        <div className="min-w-0 lg:col-span-7">
          {insightsOn ? <YourDay source={my} query={{ window: windows.today, filters: EMPTY_FILTERS }} tz={tz} summaries={summariesOn} /> : insightsOff ? <UsageOnlyCard orgId={orgId} scope={scope} /> : <LoadingCard title="Your day so far" />}
        </div>
        <Card className="min-w-0 lg:col-span-5" data-testid="home-needs-you">
          <CardHeader className="pb-3">
            <CardTitle className="flex items-center gap-2 text-sm">
              Needs you
              {actions.length ? <span className="inline-grid h-5 min-w-5 place-items-center rounded-full bg-primary/10 px-1.5 text-[11px] font-semibold text-primary">{actions.length}</span> : null}
            </CardTitle>
            <p className="text-xs text-muted-foreground">Only things you can act on. Nothing here is a report.</p>
          </CardHeader>
          <CardContent>
            {actions.length === 0 ? (
              <p className="py-3 text-center text-sm text-muted-foreground">{limits.loading ? "Checking your budgets…" : "Nothing needs you. Enjoy it."}</p>
            ) : (
              <ul className="divide-y">
                {actions.map((a) => (
                  <li key={a.key} className="flex items-center gap-3 py-2.5 first:pt-0 last:pb-0">
                    <span aria-hidden className={`h-9 w-1 shrink-0 rounded-sm ${a.severity === "crit" ? "bg-destructive" : a.severity === "warn" ? "bg-warning" : "bg-primary"}`} />
                    <div className="min-w-0 flex-1">
                      <p className="text-sm font-medium">{a.title}</p>
                      <p className="text-xs text-muted-foreground">{a.detail}</p>
                    </div>
                    <Button asChild size="sm" variant={a.severity === "crit" ? "default" : "outline"}>
                      <Link to={a.to}>{a.label}</Link>
                    </Button>
                  </li>
                ))}
              </ul>
            )}
          </CardContent>
        </Card>
      </div>

      {leadTeams.length > 0 ? <TeamCard identity={identity} team={leadTeams[0]} meter={meters.find((m) => m.scope === "team" && m.scopeId === leadTeams[0].id)} more={leadTeams.length - 1} windows={windows} /> : null}

      {insightsOn ? (
        <Card className="min-w-0" data-testid="home-rhythm">
          <CardHeader className="pb-3"><div className="flex flex-wrap items-start justify-between gap-3">
            <div>
              <CardTitle className="text-sm">Your working rhythm</CardTitle>
              <p className="mt-0.5 text-xs text-muted-foreground">Days you had a coding session, last 90 days. Darker means more active time.</p>
            </div>
          </div></CardHeader>
          <CardContent>
            {rhythm.data ? <DayCalendar heatmap={rhythm.data} /> : rhythm.isLoading ? <p role="status" className="text-sm text-muted-foreground">Loading your rhythm…</p> : <p className="text-sm text-muted-foreground">Your rhythm is unavailable right now.</p>}
          </CardContent>
        </Card>
      ) : null}
    </div>
  );
}

// ── pieces ──────────────────────────────────────────────────────────────────

function SeverityIcon({ severity }: { severity: HomeSeverity }) {
  if (severity === "crit") return <OctagonAlert className="size-3.5 text-destructive" aria-hidden />;
  if (severity === "warn") return <AlertTriangle className="size-3.5 text-warning" aria-hidden />;
  return null;
}

function NoticeBar({ action, onLater }: { action: HomeAction; onLater?: () => void }) {
  const crit = action.severity === "crit";
  return (
    <div role="alert" data-testid="home-notice" className={`flex flex-wrap items-center gap-3 rounded-lg border px-3.5 py-2.5 text-sm ${crit ? "border-destructive/50 bg-destructive/5" : "border-warning/50 bg-warning/5"}`}>
      <span className={`grid size-7 shrink-0 place-items-center rounded-md ${crit ? "bg-destructive/15 text-destructive" : "bg-warning/15 text-warning"}`}>
        <SeverityIcon severity={action.severity} />
      </span>
      <div className="min-w-0 flex-1">
        <p className="font-semibold">{action.title}</p>
        <p className="text-xs text-muted-foreground">{action.detail}</p>
      </div>
      <div className="flex items-center gap-2">
        {onLater ? (
          <Button size="sm" variant="ghost" onClick={onLater}>
            Later
          </Button>
        ) : null}
        <Button asChild size="sm" variant={crit ? "default" : "outline"}>
          <Link to={action.to}>{action.label}</Link>
        </Button>
      </div>
    </div>
  );
}

function SetupCard({ steps, onDismiss }: { steps: ReturnType<typeof setupSteps>; onDismiss: () => void }) {
  const done = steps.filter((s) => s.done).length;
  return (
    <Card className="min-w-0 bg-muted/30" data-testid="home-setup">
      <CardHeader className="pb-3"><div className="flex flex-wrap items-start justify-between gap-3">
        <div>
          <CardTitle className="text-sm">Finish setting up</CardTitle>
          <p className="mt-0.5 text-xs text-muted-foreground">
            {steps.length - done} step{steps.length - done === 1 ? "" : "s"} left. This card goes away once they are done, or when you dismiss it.
          </p>
        </div>
        <Button size="sm" variant="ghost" onClick={onDismiss}>
          Dismiss
        </Button>
      </div></CardHeader>
      <CardContent className="space-y-3">
        <ul className="grid gap-2 sm:grid-cols-2 xl:grid-cols-4">
          {steps.map((s) => (
            <li key={s.key}>
              <Link to={s.to} className={`flex h-full gap-2.5 rounded-lg border bg-card p-3 ${s.done ? "" : "hover:border-foreground/30"}`}>
                <span aria-hidden className={`mt-0.5 grid size-4.5 shrink-0 place-items-center rounded-full border ${s.done ? "border-success bg-success text-success-foreground" : "border-border"}`}>{s.done ? <Check className="size-3" /> : null}</span>
                <span className="min-w-0">
                  <span className={`block text-sm font-medium ${s.done ? "text-muted-foreground line-through" : ""}`}>{s.title}</span>
                  <span className="block text-xs text-muted-foreground">{s.detail}</span>
                </span>
              </Link>
            </li>
          ))}
        </ul>
        <Progress value={(done / steps.length) * 100} className="h-1" aria-label={`${done} of ${steps.length} steps done`} />
      </CardContent>
    </Card>
  );
}

function GlanceTile({ label, aside, value, foot, bar, testId }: { label: string; aside?: React.ReactNode; value: React.ReactNode; foot?: React.ReactNode; bar?: { pct: number; tone: "good" | "warn" | "crit" }; testId?: string }) {
  return (
    <div className="min-w-0 xl:px-4 xl:first:pl-0 xl:last:pr-0" data-testid={testId}>
      <div className="flex items-center justify-between gap-2 text-xs text-muted-foreground">
        <span>{label}</span>
        {aside ? <span>{aside}</span> : null}
      </div>
      <p className="mt-1 truncate text-2xl font-semibold tabular-nums tracking-tight">{value}</p>
      {bar ? <div className="mt-2 h-1.5 overflow-hidden rounded-full bg-muted"><div className={`h-full rounded-full ${bar.tone === "crit" ? "bg-destructive" : bar.tone === "warn" ? "bg-warning" : "bg-primary"}`} style={{ width: `${bar.pct}%` }} /></div> : null}
      {foot ? <p className="mt-1.5 truncate text-xs text-muted-foreground">{foot}</p> : null}
    </div>
  );
}

function BudgetTile({ meter, loading, failed, spent30 }: { meter: HomeMeter | undefined; loading: boolean; failed: boolean; spent30: string | number | null }) {
  if (!meter) {
    // An unreadable figure is "Unavailable", never zero and never a dash that could pass for "nothing spent".
    return <GlanceTile testId="home-spent" label="Spent" aside="last 30 days" value={spent30 != null ? formatCurrency(spent30) : failed ? "Unavailable" : loading ? "Loading…" : "—"} foot={failed ? "Your usage could not be read just now" : loading ? "Checking your budgets…" : "No budget applies to your requests"} />;
  }
  const tone = meter.pct >= 95 ? "crit" : meter.pct >= 85 ? "warn" : "good";
  return (
    <GlanceTile
      testId="home-spent"
      label={`${meter.label} budget`}
      aside={`${meter.pct}% used`}
      value={
        <>
          {money(meter.used)}
          <span className="ml-1 text-sm font-medium text-muted-foreground">of {money(meter.limit)}</span>
        </>
      }
      bar={{ pct: meter.pct, tone }}
      foot={`${money(meter.remaining)} left${resetText(meter.windowEnd) ? ` · ${resetText(meter.windowEnd)}` : ""}`}
    />
  );
}

/** The organization's wallet and its 7-day burn, for the runway figure. Hooks are unconditional; `enabled` gates the reads. */
function useWallet(orgId: number, identity: AnalyticsIdentity, enabled: boolean, d7: { start: string; end: string }) {
  const { orgId: loadedOrg, credits, creditsLoaded, fetchCredits } = useBillingStore();
  const switching = useOrganizationStore((s) => s.isSwitching);
  useEffect(() => {
    if (enabled && !switching) void fetchCredits(orgId);
  }, [enabled, orgId, switching, fetchCredits]);
  const org = useMemo(() => orgAnalyticsSource(identity, { admin: true }), [identity]);
  const series = useAnalyticsQuery(enabled ? queryKey(org.key, "home-burn", d7) : null, (signal) => org.series({ window: d7, filters: EMPTY_FILTERS }, "day", undefined, undefined, signal));
  const current = enabled && loadedOrg === orgId && !switching ? credits : null;
  const enforced = (current?.activation_state ?? "").toUpperCase() === "ENFORCED";
  const burnPerDay = series.data ? dailyBurn(series.data.points, 7) : null;
  const available = current && enforced ? current.available : null;
  const runwayDays = available != null && burnPerDay != null && burnPerDay > 0 ? Math.floor(num(available) / burnPerDay) : null;
  return { available, burnPerDay, runwayDays, loading: enabled && !creditsLoaded };
}

/** Today's digest and sessions from the member-facing Insights mount; Details opens the session sheet. */
function YourDay({ source, query, tz, summaries }: { source: InsightsSource; query: InsightsQuery; tz: number; summaries: boolean }) {
  const [session, setSession] = useState<string | undefined>();
  const state = useMemo<InsightsViewState>(() => ({ range: "today", filters: EMPTY_FILTERS, grain: "day", session }), [session]);
  const data = useInsightsData(source, query, state, tz, { summaries, live: true });
  const digest = useDigest(source, query, tz, summaries);
  const sessions = data.list.data?.sessions;
  return (
    <Card className="min-w-0" data-testid="home-your-day">
      <CardHeader className="pb-3"><div className="flex flex-wrap items-start justify-between gap-3">
        <div>
          <CardTitle className="text-sm">Your day so far</CardTitle>
          <p className="mt-0.5 text-xs text-muted-foreground">{summaries ? "Generated from your sessions. Prompts are summarised, then forgotten." : "Your coding sessions today, newest first."}</p>
        </div>
      </div></CardHeader>
      <CardContent className="space-y-4">
        {summaries ? <DigestPanel title="Today" digest={digest.data} loading={digest.isLoading} fetching={digest.isFetching} error={digest.error} depth="simple" compact className="rounded-lg border bg-muted/30 p-3" /> : null}
        {data.list.isLoading ? (
          <p role="status" className="text-sm text-muted-foreground">Loading your sessions…</p>
        ) : data.list.error ? (
          <p className="text-sm text-muted-foreground">Your sessions are unavailable right now.</p>
        ) : sessions && sessions.length === 0 ? (
          <p className="text-sm text-muted-foreground">
            No session yet today. Start one with <code className="rounded border bg-muted px-1 py-0.5 text-xs">tokamak launch</code> and it appears here.
          </p>
        ) : (
          <SessionsTable sessions={sessions} hideMember selectedId={session} onSelect={(s) => setSession(s.id)} />
        )}
        <p className="text-xs text-muted-foreground">Details opens the session: timeline, tools, cost. Sessions cannot be resumed from here; they live in your terminal.</p>
      </CardContent>
      <SessionSheet sessionId={session} sessions={sessions ?? []} timeline={data.timeline.data} loading={data.timeline.isLoading} error={data.timeline.error?.message ?? null} summary={data.sessionSummary.data} summaryError={data.sessionSummary.error} summaryLoading={data.sessionSummary.isLoading} depth="simple" hideMember onSelect={setSession} />
    </Card>
  );
}

function LoadingCard({ title }: { title: string }) {
  return (
    <Card className="min-w-0">
      <CardHeader className="pb-3">
        <CardTitle className="text-sm">{title}</CardTitle>
      </CardHeader>
      <CardContent>
        <p role="status" className="text-sm text-muted-foreground">Loading…</p>
      </CardContent>
    </Card>
  );
}

function UsageOnlyCard({ orgId, scope }: { orgId: number; scope: "me" | "org" }) {
  return (
    <Card className="min-w-0">
      <CardHeader className="pb-3">
        <CardTitle className="text-sm">Your day so far</CardTitle>
        <p className="text-xs text-muted-foreground">Insights is switched off for this organization, so Home cannot show your sessions.</p>
      </CardHeader>
      <CardContent>
        <p className="text-sm text-muted-foreground">Your metered usage is still in Analytics: requests, models and cost over time.</p>
        <Button asChild variant="outline" size="sm" className="mt-3">
          <Link to="/analytics" search={investigationSearch(orgId, scope, "7d")}>
            See your usage in Analytics
            <ArrowRight aria-hidden />
          </Link>
        </Button>
      </CardContent>
    </Card>
  );
}

/** Usage only, for a team owner or admin: budget, 14-day spend trend, requests and errors. Who worked on what stays in Insights. */
function TeamCard({ identity, team, meter, more, windows }: { identity: AnalyticsIdentity; team: MyTeam; meter: HomeMeter | undefined; more: number; windows: { d14: { start: string; end: string }; d30: { start: string; end: string } } }) {
  const source = useMemo(() => teamAnalyticsSource(identity, { id: team.id, name: team.name }, { admin: false }), [identity, team.id, team.name]);
  const trendWindow = windows.d14;
  const summary = useAnalyticsQuery(queryKey(source.key, "home-team-summary", windows.d30), (signal) => source.summary({ window: windows.d30, filters: EMPTY_FILTERS }, signal));
  const series = useAnalyticsQuery(queryKey(source.key, "home-team-series", trendWindow), (signal) => source.series({ window: trendWindow, filters: EMPTY_FILTERS }, "day", undefined, undefined, signal));
  const reliability = useAnalyticsQuery(queryKey(source.key, "home-team-reliability", windows.d30), (signal) => source.reliability({ window: windows.d30, filters: EMPTY_FILTERS }, signal));
  // Zero-filled against the 14-day window, so a quiet day is a zero bar and
  // the halves really are the last 7 days and the 7 before.
  const points = useMemo(() => (series.data ? fillSeries(series.data.points, trendWindow, "day") : []), [series.data, trendWindow]);
  const half = Math.floor(points.length / 2);
  const recent = points.slice(half).reduce((a, p) => a + p.cost, 0);
  const prior = points.slice(0, half).reduce((a, p) => a + p.cost, 0);
  const delta = prior > 0 ? Math.round(((recent - prior) / prior) * 100) : null;
  const max = Math.max(1, ...points.map((p) => p.cost));
  const tone = meter ? (meter.pct >= 95 ? "crit" : meter.pct >= 85 ? "warn" : "good") : "good";
  return (
    <Card className="min-w-0" data-testid="home-team">
      <CardHeader className="pb-3"><div className="flex flex-wrap items-start justify-between gap-3">
        <div>
          <CardTitle className="text-sm">Your team · {team.name}</CardTitle>
          <p className="mt-0.5 text-xs text-muted-foreground">
            Usage only. Who worked on what is in Insights, for organization admins.{more > 0 ? ` You also lead ${more} other team${more === 1 ? "" : "s"}.` : ""}
          </p>
        </div>
        <Link to="/analytics" search={{ scope: "team", team: team.id, range: "30d", metric: "cost", sort: "cost" }} className="text-xs text-muted-foreground hover:text-foreground hover:underline">
          Team analytics
        </Link>
      </div></CardHeader>
      <CardContent className="grid gap-4 sm:grid-cols-3 sm:gap-0 sm:divide-x">
        <div className="min-w-0 sm:pr-4">
          {meter ? (
            <GlanceTile label="Team budget" aside={`${meter.pct}% used`} value={<>{money(meter.remaining)}<span className="ml-1 text-sm font-medium text-muted-foreground">left of {money(meter.limit)}</span></>} bar={{ pct: meter.pct, tone }} foot={resetText(meter.windowEnd) || "window has ended"} />
          ) : (
            <GlanceTile label="Team budget" value="None" foot="No cost limit applies to this team" />
          )}
        </div>
        <div className="min-w-0 sm:px-4">
          <div className="flex items-center justify-between gap-2 text-xs text-muted-foreground">
            <span>Spend, last 14 days</span>
            {delta != null ? <span className={delta > 0 ? "text-warning" : "text-success"}>{delta > 0 ? "+" : ""}{delta}% vs prior 7</span> : null}
          </div>
          <p className="mt-1 truncate text-2xl font-semibold tabular-nums tracking-tight">{summary.data ? formatCurrency(summary.data.current.estimated_cost_usd) : summary.isLoading ? "Loading…" : "—"}<span className="ml-1 text-sm font-medium text-muted-foreground">last 30 days</span></p>
          <div className="mt-2 flex h-8 items-end gap-[3px]" aria-hidden>
            {points.map((p, i) => (
              <span key={p.iso} className={`block flex-1 rounded-[2px] ${i === points.length - 1 ? "bg-primary" : "bg-primary/40"}`} style={{ height: `${Math.max(6, Math.round((p.cost / max) * 100))}%` }} />
            ))}
          </div>
        </div>
        <div className="min-w-0 sm:pl-4">
          <GlanceTile label="Requests" aside="last 30 days" value={summary.data ? formatInt(summary.data.current.request_count) : summary.isLoading ? "Loading…" : "—"} foot={reliability.data ? `${formatPercent(reliability.data.error_rate)} errors · ${formatInt(summary.data?.current.active_users ?? 0)} people active` : "Error rate from retained requests"} />
        </div>
      </CardContent>
    </Card>
  );
}
