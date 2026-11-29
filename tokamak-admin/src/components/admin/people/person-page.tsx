// person-page.tsx — everything the platform knows about one person.
//
// Six tabs over one identity header. The activity timeline is the centre of
// it: five independent sources (logins, requests, Insights sessions, admin
// actions, memberships) merged server-side into one descending list, because
// an investigation is a question about time, not about tables.
//
// Two honesty rules the UI enforces:
//   * Usage is labelled metered. It is core's own token_usage, the billing
//     authority, and is never blended with client-reported Insights figures.
//   * A fact auth could not answer renders as a dash, never as zero.
import { useCallback, useEffect, useState } from "react";
import { Link } from "@tanstack/react-router";
import {
  ArrowLeft,
  Key,
  Loader2,
  LogIn,
  ShieldCheck,
  UserCog,
  UserX,
} from "lucide-react";
import { Button, toast } from "@tokamak/ui";

import { userManagementService } from "@/services/admin-service";
import {
  peopleService,
  type ActivityEvent,
  type PersonApiKey,
  type PersonDetailResponse,
  type PersonSessionsResponse,
} from "@/services/people-service";
import { useAuth } from "@/stores/auth-store";
import {
  activityLabel,
  compactNumber,
  formatCost,
  formatErrorRate,
  relativeTime,
} from "@/lib/people-status";
import { cn } from "@/lib/utils";
import {
  Avatar,
  Pill,
  Sparkline,
  StatusPill,
  Tile,
  Unknown,
} from "@/components/admin/people/shared";

type TabId = "activity" | "sessions" | "keys" | "usage" | "orgs";

const TABS: { id: TabId; label: string }[] = [
  { id: "activity", label: "Activity" },
  { id: "sessions", label: "Logins & sessions" },
  { id: "keys", label: "API keys" },
  { id: "usage", label: "Usage" },
  { id: "orgs", label: "Organizations & roles" },
];

const ACTIVITY_KINDS: { id: string; label: string }[] = [
  { id: "", label: "All" },
  { id: "login", label: "Logins" },
  { id: "request", label: "Requests" },
  { id: "session", label: "Sessions" },
  { id: "admin", label: "Admin actions" },
  { id: "membership", label: "Memberships" },
];

const WINDOWS = [
  { id: "7d", label: "Last 7 days" },
  { id: "30d", label: "Last 30 days" },
  { id: "90d", label: "Last 90 days" },
];

export function PersonPage({ userId }: { userId: string }) {
  const startImpersonation = useAuth((s) => s.startImpersonation);

  const [detail, setDetail] = useState<PersonDetailResponse | null>(null);
  const [loading, setLoading] = useState(true);
  const [error, setError] = useState<string | null>(null);
  const [windowKey, setWindowKey] = useState("30d");
  const [tab, setTab] = useState<TabId>("activity");

  const [events, setEvents] = useState<ActivityEvent[]>([]);
  const [eventsLoading, setEventsLoading] = useState(false);
  const [kind, setKind] = useState("");

  const [sessions, setSessions] = useState<PersonSessionsResponse | null>(null);
  const [keys, setKeys] = useState<PersonApiKey[] | null>(null);
  const [keysUnavailable, setKeysUnavailable] = useState(false);

  // As in the directory: the effect only lowers `loading`. The window
  // selector raises it, which is where the change originates.
  const load = useCallback(async () => {
    try {
      setDetail(await peopleService.detail(userId, windowKey));
      setError(null);
    } catch (err) {
      console.error("Failed to load the person:", err);
      setError("Could not load this person.");
    } finally {
      setLoading(false);
    }
  }, [userId, windowKey]);

  useEffect(() => {
    void load();
  }, [load]);

  useEffect(() => {
    let alive = true;
    peopleService
      .activity(userId, {
        window: windowKey,
        kinds: kind ? [kind] : undefined,
        limit: 120,
      })
      .then((res) => {
        if (alive) setEvents(res.data ?? []);
      })
      .catch(() => {
        if (alive) setEvents([]);
      })
      .finally(() => {
        if (alive) setEventsLoading(false);
      });
    return () => {
      alive = false;
    };
  }, [userId, windowKey, kind]);

  useEffect(() => {
    let alive = true;
    peopleService
      .sessions(userId, windowKey)
      .then((res) => {
        if (alive) setSessions(res);
      })
      .catch(() => undefined);
    peopleService
      .apiKeys(userId)
      .then((res) => {
        if (alive) {
          setKeys(res.data ?? []);
          setKeysUnavailable(false);
        }
      })
      .catch(() => {
        // The keys tab has no core-owned half to fall back on, so an
        // unreachable auth is stated rather than shown as "no keys".
        if (alive) {
          setKeys(null);
          setKeysUnavailable(true);
        }
      });
    return () => {
      alive = false;
    };
  }, [userId, windowKey]);

  async function handleRevokeSessions() {
    if (
      !confirm(
        "Sign this person out of every device? Their API keys keep working; to stop those, suspend the account instead.",
      )
    ) {
      return;
    }
    try {
      const { revoked } = await peopleService.revokeSessions(userId);
      toast.success(
        revoked === 0
          ? "No live sessions to revoke"
          : `Revoked ${revoked} session${revoked === 1 ? "" : "s"}`,
      );
      const next = await peopleService.sessions(userId, windowKey);
      setSessions(next);
    } catch (err) {
      console.error("Failed to revoke sessions:", err);
      toast.error("Could not revoke the sessions");
    }
  }

  async function handleToggleEnabled() {
    if (!detail) return;
    const isEnabled = detail.user.enabled;
    if (!confirm(`${isEnabled ? "Suspend" : "Re-activate"} this account?`)) return;
    try {
      if (isEnabled) {
        await userManagementService.deactivateUser(userId);
      } else {
        await userManagementService.activateUser(userId);
      }
      toast.success(isEnabled ? "Account suspended" : "Account re-activated");
      void load();
    } catch (err) {
      console.error("Failed to change the account status:", err);
      toast.error("Could not change the account status");
    }
  }

  async function handleImpersonate() {
    const email = detail?.user.email;
    if (!email) return;
    if (!confirm(`Impersonate ${email}?`)) return;
    try {
      const result = await userManagementService.impersonateUser(email);
      startImpersonation(
        {
          access_token: result.access_token,
          refresh_token: result.refresh_token,
        },
        {
          id: result.user.id,
          email: result.user.email,
          name: result.user.name,
          picture: result.user.picture,
        },
      );
      toast.success(`Now acting as ${email}`);
    } catch (err) {
      console.error("Failed to impersonate:", err);
      toast.error("Could not impersonate this account");
    }
  }

  if (loading) {
    return (
      <div className="flex items-center justify-center gap-2 py-24 text-sm text-muted-foreground">
        <Loader2 className="size-4 animate-spin" />
        Loading…
      </div>
    );
  }

  if (error || !detail) {
    return (
      <div className="space-y-4 p-6">
        <Link to="/people" className="inline-flex items-center gap-1.5 text-sm text-muted-foreground hover:text-foreground">
          <ArrowLeft className="size-4" />
          Directory
        </Link>
        <div className="rounded-lg border border-destructive/40 bg-destructive/10 px-4 py-3 text-sm text-destructive">
          {error ?? "This person could not be found."}
        </div>
      </div>
    );
  }

  const person = detail.user;
  const displayName = person.name || person.username || person.email || "Unknown";
  const errorRate = person.errors?.rate ?? 0;
  const faulty = (person.errors?.failed ?? 0) > 0 && errorRate >= 0.25;

  return (
    <div className="space-y-5 p-6">
      <Link
        to="/people"
        className="inline-flex items-center gap-1.5 text-sm text-muted-foreground hover:text-foreground"
      >
        <ArrowLeft className="size-4" />
        Directory
      </Link>

      <div className="flex flex-col gap-4 lg:flex-row lg:items-start lg:justify-between">
        <div className="flex items-start gap-4">
          <Avatar
            name={person.name}
            email={person.email}
            picture={person.picture}
            size={48}
          />
          <div className="min-w-0">
            <div className="flex flex-wrap items-center gap-2">
              <h1 className="truncate text-2xl font-semibold">{displayName}</h1>
              <StatusPill person={person} />
              {person.is_admin && (
                <Pill tone="ok">
                  <ShieldCheck className="size-3" />
                  Platform admin
                </Pill>
              )}
            </div>
            <p className="mt-1 text-sm text-muted-foreground">
              {[
                person.email,
                person.provider ? `${person.provider} sign-in` : null,
                `joined ${relativeTime(person.created_at)}`,
                `id ${person.id}`,
              ]
                .filter(Boolean)
                .join(" · ")}
            </p>
            <div className="mt-2 flex flex-wrap gap-1.5">
              {detail.organizations?.length ? (
                detail.organizations.map((org) => (
                  <Pill key={org.organization_id} tone={org.is_personal ? "muted" : "ok"}>
                    {org.is_personal ? "Individual · " : ""}
                    {org.name}
                    {org.role ? ` · ${org.role}` : ""}
                    {org.is_owner ? " · owner" : ""}
                  </Pill>
                ))
              ) : (
                <Pill tone="muted">No organization membership</Pill>
              )}
            </div>
          </div>
        </div>

        <div className="flex flex-wrap items-center gap-2">
          <select
            value={windowKey}
            onChange={(e) => {
              setLoading(true);
              setEventsLoading(true);
              setWindowKey(e.target.value);
            }}
            className="rounded-md border border-border bg-background px-3 py-2 text-sm"
          >
            {WINDOWS.map((w) => (
              <option key={w.id} value={w.id}>
                {w.label}
              </option>
            ))}
          </select>
          {person.email && (
            <Button variant="outline" size="sm" onClick={() => void handleImpersonate()}>
              <UserCog className="size-4" />
              Impersonate
            </Button>
          )}
          <Button variant="outline" size="sm" onClick={() => void handleRevokeSessions()}>
            <LogIn className="size-4" />
            Revoke sessions
          </Button>
          <Button
            variant={person.enabled ? "destructive" : "default"}
            size="sm"
            onClick={() => void handleToggleEnabled()}
          >
            <UserX className="size-4" />
            {person.enabled ? "Suspend" : "Re-activate"}
          </Button>
        </div>
      </div>

      <div className="flex flex-wrap gap-3">
        <Tile
          label="Last login"
          value={relativeTime(person.last_login_at)}
          hint={person.provider || "provider unknown"}
        />
        <Tile
          label="Logins in window"
          value={person.login_count}
          hint={
            detail.login_history_from
              ? `history since ${new Date(detail.login_history_from).toLocaleDateString()}`
              : "no history kept yet"
          }
        />
        <Tile
          label="Live sessions"
          value={sessions ? sessions.live : <Unknown />}
          hint={sessions ? `${sessions.data.length} recorded` : "auth unavailable"}
        />
        <Tile
          label="API keys"
          value={person.keys?.known ? person.keys.live : <Unknown />}
          hint={
            person.keys?.known
              ? person.keys.last_used_at
                ? `used ${relativeTime(person.keys.last_used_at)}`
                : "never used"
              : "auth unavailable"
          }
        />
        <Tile
          label="Requests"
          value={compactNumber(person.usage?.requests ?? 0)}
          hint={`${compactNumber(person.usage?.tokens ?? 0)} tokens · ${formatCost(person.usage?.cost_usd ?? 0)}`}
        />
        <Tile
          label="Errors 24h"
          value={formatErrorRate(person.errors)}
          hint={
            person.errors?.total
              ? `${person.errors.failed} of ${person.errors.total}${person.errors.dominant_class ? ` · ${person.errors.dominant_class}` : ""}`
              : "nothing tried"
          }
          tone={faulty ? "bad" : "default"}
        />
        <Tile
          label="Active days"
          value={`${person.usage?.active_days ?? 0} / ${windowKey.replace("d", "")}`}
          hint={
            detail.breakdown?.by_client?.length
              ? detail.breakdown.by_client.map((c) => c.name).slice(0, 2).join(", ")
              : "no client reported"
          }
        />
      </div>

      <div className="flex gap-1 border-b border-border">
        {TABS.map((t) => (
          <button
            key={t.id}
            type="button"
            onClick={() => setTab(t.id)}
            className={cn(
              "px-3 py-2 text-sm transition-colors",
              tab === t.id
                ? "border-b-2 border-primary font-semibold text-foreground"
                : "text-muted-foreground hover:text-foreground",
            )}
          >
            {t.label}
          </button>
        ))}
      </div>

      {tab === "activity" && (
        <section className="rounded-lg border border-border bg-card">
          <header className="flex flex-wrap items-center justify-between gap-2 border-b border-border px-4 py-3">
            <h2 className="text-sm font-semibold">Activity timeline</h2>
            <div className="flex flex-wrap gap-1.5">
              {ACTIVITY_KINDS.map((k) => (
                <button
                  key={k.id || "all"}
                  type="button"
                  onClick={() => {
                    setEventsLoading(true);
                    setKind(k.id);
                  }}
                  className={cn(
                    "rounded-full border px-2.5 py-0.5 text-xs transition-colors",
                    kind === k.id
                      ? "border-foreground bg-foreground text-background"
                      : "border-border hover:bg-accent",
                  )}
                >
                  {k.label}
                </button>
              ))}
            </div>
          </header>
          <div className="px-4 py-3">
            {eventsLoading ? (
              <div className="flex items-center gap-2 py-8 text-sm text-muted-foreground">
                <Loader2 className="size-4 animate-spin" />
                Loading activity…
              </div>
            ) : events.length === 0 ? (
              <p className="py-8 text-center text-sm text-muted-foreground">
                Nothing recorded in this window.
              </p>
            ) : (
              <ol className="relative space-y-0 border-l border-border pl-5">
                {events.map((event, index) => (
                  <li key={`${event.at}-${index}`} className="relative py-2.5">
                    <span
                      className={cn(
                        "absolute -left-[23px] top-4 size-[7px] rounded-full",
                        event.severity === "error"
                          ? "bg-destructive"
                          : event.kind === "login"
                            ? "bg-info"
                            : event.kind === "session"
                              ? "bg-success"
                              : "bg-muted-foreground/50",
                      )}
                    />
                    <div className="flex flex-wrap items-baseline gap-x-3">
                      <time className="font-mono text-xs text-muted-foreground">
                        {new Date(event.at).toLocaleString()}
                      </time>
                      <span
                        className={cn(
                          "text-sm",
                          event.severity === "error" && "text-destructive",
                        )}
                      >
                        {event.title}
                      </span>
                      <Pill tone="muted">{event.kind}</Pill>
                    </div>
                    {event.detail && (
                      <p className="mt-0.5 text-xs text-muted-foreground">
                        {event.detail}
                      </p>
                    )}
                  </li>
                ))}
              </ol>
            )}
          </div>
        </section>
      )}

      {tab === "sessions" && (
        <div className="grid gap-4 lg:grid-cols-2">
          <section className="rounded-lg border border-border bg-card">
            <header className="border-b border-border px-4 py-3">
              <h2 className="text-sm font-semibold">Credential leases</h2>
              <p className="text-xs text-muted-foreground">
                One row per sign-in that produced a refresh token. Revoking
                stops new access tokens; API keys are unaffected.
              </p>
            </header>
            <div className="px-4 py-3">
              {!sessions ? (
                <p className="text-sm text-muted-foreground">
                  Sessions are unavailable right now.
                </p>
              ) : sessions.data.length === 0 ? (
                <p className="text-sm text-muted-foreground">No sessions on file.</p>
              ) : (
                <ul className="space-y-2 text-sm">
                  {sessions.data.map((session) => (
                    <li
                      key={session.id}
                      className="flex items-center justify-between gap-2"
                    >
                      <span>
                        Started {relativeTime(session.created_at)}
                        <span className="ml-2 text-xs text-muted-foreground">
                          expires {new Date(session.expires_at).toLocaleDateString()}
                        </span>
                      </span>
                      <Pill tone={session.live ? "ok" : "muted"} dot={session.live}>
                        {session.live
                          ? "Live"
                          : session.revoked_at
                            ? "Revoked"
                            : "Expired"}
                      </Pill>
                    </li>
                  ))}
                </ul>
              )}
              {sessions && sessions.cli_ephemeral && (
                <p className="mt-3 border-t border-border pt-3 text-xs text-muted-foreground">
                  {sessions.cli_logins.length === 0
                    ? "No command-line device logins in flight. These rows are swept shortly after they expire, so this is not a history."
                    : `${sessions.cli_logins.length} command-line device login(s) in flight.`}
                </p>
              )}
            </div>
          </section>

          <section className="rounded-lg border border-border bg-card">
            <header className="border-b border-border px-4 py-3">
              <h2 className="text-sm font-semibold">Login history</h2>
              <p className="text-xs text-muted-foreground">
                One row per distinct sign-in. Origins are hashed, never stored
                as addresses.
              </p>
            </header>
            <div className="px-4 py-3">
              {!sessions?.login_history?.length ? (
                <p className="text-sm text-muted-foreground">
                  {detail.login_history_from
                    ? "No sign-ins recorded in this window."
                    : "No login history has been kept yet. Recording started with this release."}
                </p>
              ) : (
                <ul className="space-y-2 text-sm">
                  {sessions.login_history.map((event, index) => (
                    <li key={`${event.at}-${index}`}>
                      <div className="flex items-baseline gap-2">
                        <span>{new Date(event.at).toLocaleString()}</span>
                        <Pill tone="muted">{event.method}</Pill>
                      </div>
                      <p className="text-xs text-muted-foreground">
                        {[event.provider, event.user_agent, event.ip_hash ? `origin ${event.ip_hash}` : null]
                          .filter(Boolean)
                          .join(" · ")}
                      </p>
                    </li>
                  ))}
                </ul>
              )}
            </div>
          </section>
        </div>
      )}

      {tab === "keys" && (
        <section className="overflow-hidden rounded-lg border border-border bg-card">
          <header className="border-b border-border px-4 py-3">
            <h2 className="text-sm font-semibold">API keys</h2>
            <p className="text-xs text-muted-foreground">
              Identity and lifecycle only. Secrets are never returned.
            </p>
          </header>
          {keysUnavailable ? (
            <p className="px-4 py-6 text-sm text-muted-foreground">
              The key list is unavailable right now, so this is not a statement
              that the person has none.
            </p>
          ) : !keys?.length ? (
            <p className="px-4 py-6 text-sm text-muted-foreground">
              This person has never created an API key.
            </p>
          ) : (
            <table className="w-full text-sm">
              <thead className="bg-muted/50 text-xs">
                <tr className="text-left">
                  <th className="px-4 py-2">Key</th>
                  <th className="px-4 py-2">Status</th>
                  <th className="px-4 py-2">Source</th>
                  <th className="px-4 py-2">Created</th>
                  <th className="px-4 py-2">Last used</th>
                </tr>
              </thead>
              <tbody className="divide-y">
                {keys.map((key) => (
                  <tr key={key.id}>
                    <td className="px-4 py-2">
                      <div className="flex items-center gap-2">
                        <Key className="size-3.5 text-muted-foreground" />
                        <div>
                          <div className="font-medium">{key.name || "unnamed"}</div>
                          <div className="font-mono text-xs text-muted-foreground">
                            {key.prefix}…{key.suffix}
                          </div>
                        </div>
                      </div>
                    </td>
                    <td className="px-4 py-2">
                      <Pill
                        tone={
                          key.status === "active"
                            ? "ok"
                            : key.revoked_at
                              ? "bad"
                              : "warn"
                        }
                      >
                        {key.status}
                      </Pill>
                    </td>
                    <td className="px-4 py-2 text-xs text-muted-foreground">
                      {[key.source, key.client_name, key.agent_type]
                        .filter(Boolean)
                        .join(" · ") || "—"}
                    </td>
                    <td className="px-4 py-2">{relativeTime(key.created_at)}</td>
                    <td className="px-4 py-2">
                      {key.last_used_at ? relativeTime(key.last_used_at) : "never"}
                    </td>
                  </tr>
                ))}
              </tbody>
            </table>
          )}
        </section>
      )}

      {tab === "usage" && (
        <div className="grid gap-4 lg:grid-cols-2">
          <section className="rounded-lg border border-border bg-card">
            <header className="flex items-center justify-between border-b border-border px-4 py-3">
              <h2 className="text-sm font-semibold">Daily usage</h2>
              <Pill tone="muted">metered</Pill>
            </header>
            <div className="px-4 py-4">
              {!detail.daily?.length ? (
                <p className="text-sm text-muted-foreground">
                  No metered requests in this window.
                </p>
              ) : (
                <>
                  <Sparkline
                    values={detail.daily.map((d) => d.requests)}
                    height={56}
                  />
                  <dl className="mt-4 grid grid-cols-2 gap-3 text-sm">
                    <div>
                      <dt className="text-xs text-muted-foreground">Requests</dt>
                      <dd className="tabular-nums">
                        {compactNumber(person.usage?.requests ?? 0)}
                      </dd>
                    </div>
                    <div>
                      <dt className="text-xs text-muted-foreground">Tokens</dt>
                      <dd className="tabular-nums">
                        {compactNumber(person.usage?.tokens ?? 0)}
                      </dd>
                    </div>
                    <div>
                      <dt className="text-xs text-muted-foreground">Cost</dt>
                      <dd className="tabular-nums">
                        {formatCost(person.usage?.cost_usd ?? 0)}
                      </dd>
                    </div>
                    <div>
                      <dt className="text-xs text-muted-foreground">Peak hour</dt>
                      <dd className="tabular-nums">
                        {detail.breakdown?.peak_hour != null
                          ? `${String(detail.breakdown.peak_hour).padStart(2, "0")}:00 UTC`
                          : "—"}
                      </dd>
                    </div>
                  </dl>
                </>
              )}
            </div>
          </section>

          <section className="rounded-lg border border-border bg-card">
            <header className="border-b border-border px-4 py-3">
              <h2 className="text-sm font-semibold">Breakdown</h2>
            </header>
            <div className="space-y-4 px-4 py-4 text-sm">
              {(
                [
                  ["Models", detail.breakdown?.by_model],
                  ["Clients", detail.breakdown?.by_client],
                  ["Keys", detail.breakdown?.by_key],
                ] as const
              ).map(([label, rows]) => (
                <div key={label}>
                  <p className="mb-1 text-xs font-medium text-muted-foreground">
                    {label}
                  </p>
                  {!rows?.length ? (
                    <p className="text-xs text-muted-foreground">Nothing recorded.</p>
                  ) : (
                    <ul className="space-y-1">
                      {rows.slice(0, 6).map((row) => (
                        <li
                          key={row.name}
                          className="flex items-center justify-between gap-3"
                        >
                          <span className="truncate font-mono text-xs">
                            {row.name}
                          </span>
                          <span className="shrink-0 tabular-nums text-xs text-muted-foreground">
                            {compactNumber(row.requests)} req
                          </span>
                        </li>
                      ))}
                    </ul>
                  )}
                </div>
              ))}
            </div>
          </section>
        </div>
      )}

      {tab === "orgs" && (
        <div className="grid gap-4 lg:grid-cols-2">
          <section className="rounded-lg border border-border bg-card">
            <header className="border-b border-border px-4 py-3">
              <h2 className="text-sm font-semibold">Memberships</h2>
              <p className="text-xs text-muted-foreground">
                As core records them. Core is the writer for membership.
              </p>
            </header>
            <div className="px-4 py-3 text-sm">
              {!detail.organizations?.length ? (
                <p className="text-muted-foreground">No memberships.</p>
              ) : (
                <ul className="space-y-2">
                  {detail.organizations.map((org) => (
                    <li key={org.organization_id} className="flex items-center justify-between gap-2">
                      <span className="truncate">
                        {org.name}
                        {org.is_personal && (
                          <span className="ml-2 text-xs text-muted-foreground">
                            personal
                          </span>
                        )}
                      </span>
                      <span className="shrink-0 text-xs capitalize text-muted-foreground">
                        {org.is_owner ? "owner" : org.role}
                        {org.joined_at ? ` · ${relativeTime(org.joined_at)}` : ""}
                      </span>
                    </li>
                  ))}
                </ul>
              )}
            </div>
          </section>

          <section className="rounded-lg border border-border bg-card">
            <header className="border-b border-border px-4 py-3">
              <h2 className="text-sm font-semibold">Auth mirror</h2>
              <p className="text-xs text-muted-foreground">
                What the authorization store believes. Shown separately so a
                sync gap between the two is visible rather than hidden.
              </p>
            </header>
            <div className="px-4 py-3 text-sm">
              {!detail.auth_organizations?.length ? (
                <p className="text-muted-foreground">
                  No memberships mirrored into auth.
                </p>
              ) : (
                <ul className="space-y-2">
                  {detail.auth_organizations.map((org) => (
                    <li key={org.id} className="flex items-center justify-between gap-2">
                      <span className="truncate">{org.name}</span>
                      <span className="shrink-0 text-xs capitalize text-muted-foreground">
                        {org.role}
                        {org.active ? " · active" : ""}
                      </span>
                    </li>
                  ))}
                </ul>
              )}
            </div>
          </section>
        </div>
      )}

      <p className="text-xs text-muted-foreground">
        Last activity: {relativeTime(person.last_activity?.at)}
        {activityLabel(person.last_activity)
          ? ` · ${activityLabel(person.last_activity)}`
          : ""}
      </p>
    </div>
  );
}
