// people-directory.tsx — the platform People list.
//
// Replaces the five-column table that could only say who existed and when
// they were created. Every column here answers an operator question: where
// does this person belong, are they working right now, how often do they come
// back, what are they running, and is any of it failing.
//
// The row actions (activate / suspend / make platform admin / impersonate)
// are carried over unchanged; opening a row is the new part.
import { useCallback, useEffect, useMemo, useRef, useState } from "react";
import { useNavigate } from "@tanstack/react-router";
import {
  AlertTriangle,
  ChevronLeft,
  ChevronRight,
  ChevronRight as Chevron,
  Loader2,
  MoreVertical,
  Search,
  ShieldCheck,
  UserCheck,
  UserCog,
  UserX,
  Users,
} from "lucide-react";
import {
  Button,
  DropdownMenu,
  DropdownMenuContent,
  DropdownMenuItem,
  DropdownMenuTrigger,
  PageHeader,
  StatCard,
  toast,
} from "@tokamak/ui";

import { userManagementService } from "@/services/admin-service";
import {
  peopleService,
  type DirectoryStats,
  type Person,
} from "@/services/people-service";
import { useAuth } from "@/stores/auth-store";
import {
  activityLabel,
  compactNumber,
  formatCost,
  formatErrorRate,
  hasErrorFault,
  relativeTime,
} from "@/lib/people-status";
import { cn } from "@/lib/utils";
import {
  ORG_ROLE_LABELS,
  PEOPLE_QUERY_MAX,
  isFiltered,
  isPlatformStaff,
  normalizePeopleQuery,
  patchSearch,
  platformRoleLabel,
  sameSearch,
  toListParams,
  togglePlatformStaff,
  type OrgRoleFilter,
  type PeopleSearch,
} from "@/lib/people-filters";
import { PeopleAdvancedFilters } from "@/components/admin/people/people-advanced-filters";
import {
  Avatar,
  Pill,
  OrgPill,
  Sparkline,
  StatusPill,
  Unknown,
} from "@/components/admin/people/shared";

const PAGE_SIZE = 20;

/**
 * The quick filters.
 *
 * Every one of these is answerable by core alone, from its own tables,
 * BEFORE pagination. A filter that needed auth's key data could only narrow a
 * page already chosen, which would report wrong totals and skip rows — so
 * "never used a key" is deliberately absent and "never made a request" is
 * here instead. It is also the more useful operational question.
 */
const QUICK_FILTERS: { id: string; label: string; hint: string }[] = [
  { id: "active_today", label: "Active today", hint: "Signed in or made a request today" },
  { id: "idle_14d", label: "Idle 14d+", hint: "No sign of life for a fortnight" },
  { id: "never_logged_in", label: "Never logged in", hint: "Invited, never took it up" },
  { id: "never_requested", label: "Never made a request", hint: "Signed up, no inference yet" },
  { id: "errors_24h", label: "Errors 24h", hint: "A quarter or more of their traffic failing" },
];

const SORTS: { id: string; label: string }[] = [
  { id: "last_active", label: "Last active" },
  { id: "requests", label: "Requests" },
  { id: "created", label: "Newest" },
  { id: "name", label: "Name" },
];

const WINDOWS: { id: string; label: string }[] = [
  { id: "7d", label: "Last 7 days" },
  { id: "30d", label: "Last 30 days" },
  { id: "90d", label: "Last 90 days" },
];

export function PeopleDirectory({
  search,
  onSearchChange,
}: {
  /** The filter state, from the /people route's search params. */
  search: PeopleSearch;
  /** Writes a new filter state back to the URL. */
  onSearchChange: (next: PeopleSearch) => void;
}) {
  const navigate = useNavigate();
  const startImpersonation = useAuth((s) => s.startImpersonation);

  const [people, setPeople] = useState<Person[]>([]);
  const [total, setTotal] = useState(0);
  const [stats, setStats] = useState<DirectoryStats | null>(null);
  const [loading, setLoading] = useState(true);
  const [error, setError] = useState<string | null>(null);
  const [searchInput, setSearchInput] = useState(search.q ?? "");

  const page = search.page ?? 0;
  const activity = search.activity ?? "";
  const sort = search.sort ?? "last_active";
  const windowKey = search.window ?? "30d";
  const enabled = search.status === undefined ? undefined : search.status === "enabled";
  const orgSelected = Boolean(search.org);

  // Every filter change goes through here: raise the spinner where the
  // change originates, then write the URL; `load` lowers it. A change that
  // leaves the search as it is (the same org, team or role re-applied) starts
  // no load, so it must not raise the spinner either.
  const update = useCallback(
    (next: PeopleSearch) => {
      if (sameSearch(next, search)) return;
      setLoading(true);
      onSearchChange(next);
    },
    [onSearchChange, search],
  );
  const set = (patch: Partial<PeopleSearch>) => update(patchSearch(search, patch));

  // Keep the box in step when the URL changes underneath it (back button,
  // Clear all), without clobbering what is being typed.
  const lastQ = useRef(search.q ?? "");
  useEffect(() => {
    if ((search.q ?? "") !== lastQ.current) {
      lastQ.current = search.q ?? "";
      setSearchInput(search.q ?? "");
    }
  }, [search.q]);

  // Debounced so typing an email does not fire a query per keystroke.
  useEffect(() => {
    const value = normalizePeopleQuery(searchInput);
    if (value === (search.q ?? "")) return;
    const handle = setTimeout(() => {
      lastQ.current = value;
      update(patchSearch(search, { q: value || undefined }));
    }, 300);
    return () => clearTimeout(handle);
  }, [searchInput, search, update]);

  // Responses can arrive out of order when filters change quickly; only the
  // latest request may write the table.
  const requestSeq = useRef(0);
  const params = useMemo(() => toListParams(search, PAGE_SIZE), [search]);
  const load = useCallback(async () => {
    const seq = ++requestSeq.current;
    try {
      const response = await peopleService.list(params);
      if (seq !== requestSeq.current) return;
      setPeople(response.data ?? []);
      setTotal(response.total ?? 0);
      // Cleared on success rather than at the top of the call: clearing it up
      // front is a synchronous state change inside the effect, which costs an
      // extra render of the whole table for every load.
      setError(null);
    } catch (err) {
      if (seq !== requestSeq.current) return;
      console.error("Failed to load the directory:", err);
      // Suspension and platform roles are the authorization service's facts.
      // When it cannot answer, the backend refuses rather than returning an
      // unfiltered page under a filtered heading — so say which filter
      // failed instead of blaming the directory.
      const authFilters = [
        params.enabled !== undefined ? "Enabled / Suspended" : "",
        params.platformRoles?.length ? "Platform role" : "",
      ].filter(Boolean);
      setPeople([]);
      setTotal(0);
      setError(
        authFilters.length === 0
          ? "Could not load the directory. Try again."
          : `Could not apply the ${authFilters.join(" and ")} filter: the authorization service did not answer. Clear the filter to see the directory.`,
      );
    } finally {
      if (seq === requestSeq.current) setLoading(false);
    }
  }, [params]);

  useEffect(() => {
    void load();
  }, [load]);

  // The header strip is independent of the page: it always describes the
  // whole platform, so a filtered view still shows what it is a subset of.
  useEffect(() => {
    let alive = true;
    peopleService
      .stats()
      .then((s) => {
        if (alive) setStats(s);
      })
      .catch(() => undefined);
    return () => {
      alive = false;
    };
  }, []);

  const totalPages = Math.max(1, Math.ceil(total / PAGE_SIZE));

  const toggleFilter = (id: string) => {
    set({ activity: activity === id ? undefined : (id as PeopleSearch["activity"]) });
  };

  async function handleToggleEnabled(person: Person) {
    const isEnabled = person.enabled;
    const label = isEnabled ? "suspend" : "re-activate";
    if (!confirm(`Are you sure you want to ${label} ${person.email ?? "this account"}?`)) {
      return;
    }
    try {
      if (isEnabled) {
        await userManagementService.deactivateUser(person.id);
      } else {
        await userManagementService.activateUser(person.id);
      }
      toast.success(isEnabled ? "Account suspended" : "Account re-activated");
      void load();
    } catch (err) {
      console.error("Failed to change the account status:", err);
      toast.error("Could not change the account status");
    }
  }

  async function handleAssignAdmin(person: Person) {
    if (!confirm(`Grant the platform admin role to ${person.email ?? "this account"}?`)) {
      return;
    }
    try {
      await userManagementService.assignAdminRole(person.id);
      toast.success("Platform admin role granted");
      void load();
    } catch (err) {
      console.error("Failed to grant the admin role:", err);
      toast.error("Could not grant the admin role");
    }
  }

  async function handleImpersonate(person: Person) {
    if (!person.email) return;
    if (!confirm(`Impersonate ${person.email}?`)) return;
    try {
      const result = await userManagementService.impersonateUser(person.email);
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
      toast.success(`Now acting as ${person.email}`);
    } catch (err) {
      console.error("Failed to impersonate:", err);
      toast.error("Could not impersonate this account");
    }
  }

  const rangeStart = total === 0 ? 0 : page * PAGE_SIZE + 1;
  const rangeEnd = Math.min((page + 1) * PAGE_SIZE, total);

  const filtered = isFiltered(search);
  const tiles = useMemo(
    () => [
      filtered
        ? {
            // A filtered view says what it is a subset of: the platform total
            // stays visible as "of N".
            label: "Accounts",
            value: loading ? "…" : compactNumber(total),
            hint: stats ? `of ${compactNumber(stats.total)} · filtered` : "filtered",
            filter: "",
          }
        : {
            label: "Accounts",
            value: stats ? compactNumber(stats.total) : "—",
            hint:
              stats?.disabled === undefined
                ? "suspension count unavailable"
                : `${compactNumber(stats.enabled ?? 0)} enabled · ${stats.disabled} disabled`,
            filter: "",
          },
      {
        label: "Active today",
        value: stats ? compactNumber(stats.active_today) : "—",
        hint: "signed in or made a request",
        filter: "active_today",
      },
      {
        label: "Idle 14d+",
        value: stats ? compactNumber(stats.idle_14d) : "—",
        hint: "no login, no request",
        filter: "idle_14d",
      },
      {
        label: "Never made a request",
        value: stats ? compactNumber(stats.never_requested) : "—",
        hint: "signed up, no inference yet",
        filter: "never_requested",
      },
      {
        label: "Errors in 24h",
        value: stats ? compactNumber(stats.errors_24h) : "—",
        hint: "a quarter or more of traffic failing",
        filter: "errors_24h",
        tone: "destructive" as const,
      },
    ],
    [stats, filtered, loading, total],
  );

  return (
    <div className="space-y-4 p-6">
      <PageHeader
        icon={<Users className="size-5" />}
        title="People"
        description="Every account on the platform, with where they belong and what they have been doing. Open a row for logins, tracked actions, keys and usage."
      />

      <div className="grid grid-cols-1 gap-3 sm:grid-cols-2 xl:grid-cols-5">
        {tiles.map((tile) => (
          <button
            key={tile.label}
            type="button"
            onClick={() => tile.filter && toggleFilter(tile.filter)}
            disabled={!tile.filter}
            className={cn(
              "text-left transition-opacity",
              tile.filter ? "cursor-pointer hover:opacity-80" : "cursor-default",
              tile.filter && activity === tile.filter && "ring-2 ring-primary rounded-lg",
            )}
          >
            <StatCard
              label={tile.label}
              value={tile.value}
              hint={tile.hint}
              tone={tile.tone}
            />
          </button>
        ))}
      </div>

      <div className="space-y-3 rounded-lg border border-border bg-card p-3">
        <div className="flex flex-col gap-2 lg:flex-row lg:items-center">
          <div className="relative flex-1">
            <Search className="absolute left-3 top-1/2 size-4 -translate-y-1/2 text-muted-foreground" />
            <input
              value={searchInput}
              onChange={(e) => setSearchInput(e.target.value)}
              maxLength={PEOPLE_QUERY_MAX}
              placeholder="Search by name, email or username…"
              className="w-full rounded-md border border-border bg-background py-2 pl-9 pr-3 text-sm"
            />
          </div>
          <select
            value={enabled === undefined ? "" : enabled ? "true" : "false"}
            onChange={(e) => {
              const v = e.target.value;
              set({ status: v === "" ? undefined : v === "true" ? "enabled" : "suspended" });
            }}
            className="rounded-md border border-border bg-background px-3 py-2 text-sm"
          >
            <option value="">All accounts</option>
            <option value="true">Enabled only</option>
            <option value="false">Suspended only</option>
          </select>
          <select
            value={sort}
            onChange={(e) => set({ sort: e.target.value as PeopleSearch["sort"] })}
            className="rounded-md border border-border bg-background px-3 py-2 text-sm"
          >
            {SORTS.map((s) => (
              <option key={s.id} value={s.id}>
                Sort: {s.label}
              </option>
            ))}
          </select>
          <select
            value={windowKey}
            onChange={(e) => set({ window: e.target.value as PeopleSearch["window"] })}
            className="rounded-md border border-border bg-background px-3 py-2 text-sm"
          >
            {WINDOWS.map((w) => (
              <option key={w.id} value={w.id}>
                {w.label}
              </option>
            ))}
          </select>
        </div>

        <PeopleAdvancedFilters search={search} onChange={update} />

        <div className="flex flex-wrap items-center gap-2">
          <span className="w-24 text-xs text-muted-foreground">Quick filters</span>
          {QUICK_FILTERS.map((filter) => (
            <button
              key={filter.id}
              type="button"
              title={filter.hint}
              onClick={() => toggleFilter(filter.id)}
              className={cn(
                "rounded-full border px-3 py-1 text-xs transition-colors",
                activity === filter.id
                  ? "border-foreground bg-foreground text-background"
                  : "border-border bg-background hover:bg-accent",
              )}
            >
              {filter.label}
            </button>
          ))}
          <button
            type="button"
            title="People who belong to no company, only their own personal organization"
            onClick={() => set({ individuals: search.individuals ? undefined : true })}
            className={cn(
              "rounded-full border px-3 py-1 text-xs transition-colors",
              search.individuals
                ? "border-foreground bg-foreground text-background"
                : "border-border bg-background hover:bg-accent",
            )}
          >
            Individuals only
          </button>
          <button
            type="button"
            title="People holding the platform owner or admin role"
            onClick={() => update(togglePlatformStaff(search))}
            className={cn(
              "rounded-full border px-3 py-1 text-xs transition-colors",
              isPlatformStaff(search)
                ? "border-foreground bg-foreground text-background"
                : "border-border bg-background hover:bg-accent",
            )}
          >
            Platform staff
          </button>
          {orgSelected && (
            <button
              type="button"
              aria-pressed={Boolean(search.show_disabled)}
              title="Also list members whose membership in this organization is disabled"
              onClick={() => set({ show_disabled: search.show_disabled ? undefined : true })}
              className={cn(
                "rounded-full border px-3 py-1 text-xs transition-colors",
                search.show_disabled
                  ? "border-foreground bg-foreground text-background"
                  : "border-border bg-background hover:bg-accent",
              )}
            >
              Show disabled
            </button>
          )}
        </div>
      </div>

      {error && (
        <div className="rounded-lg border border-destructive/40 bg-destructive/10 px-4 py-3 text-sm text-destructive">
          {error}
        </div>
      )}

      <div className="overflow-hidden rounded-lg border border-border bg-card">
        {loading ? (
          <div className="flex items-center justify-center gap-2 py-16 text-sm text-muted-foreground">
            <Loader2 className="size-4 animate-spin" />
            Loading the directory…
          </div>
        ) : people.length === 0 ? (
          <div className="py-16 text-center text-sm text-muted-foreground">
            No one matches these filters.
          </div>
        ) : (
          <div className="overflow-x-auto">
            <table className="w-full">
              <thead className="bg-muted/50">
                <tr className="text-left text-xs font-semibold">
                  <th className="px-4 py-3">Person</th>
                  <th className="px-4 py-3">
                    {orgSelected ? "Organization · role" : "Organization"}
                  </th>
                  {orgSelected && <th className="px-4 py-3">Teams</th>}
                  <th className="px-4 py-3">Platform role</th>
                  <th className="px-4 py-3">Status</th>
                  <th className="px-4 py-3">Last active</th>
                  <th className="px-4 py-3">Logins</th>
                  <th className="px-4 py-3">API keys</th>
                  <th className="px-4 py-3">Requests</th>
                  <th className="px-4 py-3">Errors 24h</th>
                  <th className="px-4 py-3" />
                </tr>
              </thead>
              <tbody className="divide-y">
                {people.map((person) => {
                  const name =
                    person.name || person.username || person.email || "Unknown";
                  const faulty = hasErrorFault(person);
                  return (
                    <tr
                      key={person.id}
                      className="cursor-pointer transition-colors hover:bg-muted/30"
                      onClick={() =>
                        void navigate({
                          to: "/people/$userId",
                          params: { userId: person.id },
                        })
                      }
                    >
                      <td className="px-4 py-3">
                        <div className="flex items-center gap-3">
                          <Avatar
                            name={person.name}
                            email={person.email}
                            picture={person.picture}
                          />
                          <div className="min-w-0">
                            <div className="flex items-center gap-1.5">
                              <span className="truncate text-sm font-medium">
                                {name}
                              </span>
                              {person.is_admin && (
                                <ShieldCheck
                                  className="size-3.5 shrink-0 text-primary"
                                  aria-label="Platform admin"
                                />
                              )}
                            </div>
                            <div className="truncate text-xs text-muted-foreground">
                              {person.email ?? "no email on file"}
                            </div>
                          </div>
                        </div>
                      </td>
                      <td className="px-4 py-3">
                        {orgSelected ? (
                          <SelectedOrgCell person={person} orgRef={search.org!} />
                        ) : (
                          <OrgPill person={person} />
                        )}
                      </td>
                      {orgSelected && (
                        <td className="px-4 py-3">
                          <TeamsCell person={person} />
                        </td>
                      )}
                      <td className="px-4 py-3">
                        <PlatformRoleCell roles={person.platform_roles} />
                      </td>
                      <td className="px-4 py-3">
                        <StatusPill person={person} />
                      </td>
                      <td className="px-4 py-3 text-sm">
                        <div>{relativeTime(person.last_activity?.at)}</div>
                        <div className="text-xs text-muted-foreground">
                          {activityLabel(person.last_activity)}
                        </div>
                      </td>
                      <td className="px-4 py-3 text-sm tabular-nums">
                        {person.login_count > 0 ? person.login_count : "—"}
                      </td>
                      <td className="px-4 py-3 text-sm">
                        {person.keys?.known ? (
                          <>
                            <span className="tabular-nums">
                              {person.keys.live}
                            </span>
                            {person.keys.total !== person.keys.live && (
                              <span className="text-xs text-muted-foreground">
                                {" "}
                                of {person.keys.total}
                              </span>
                            )}
                            <div className="text-xs text-muted-foreground">
                              {person.keys.last_used_at
                                ? `used ${relativeTime(person.keys.last_used_at)}`
                                : person.keys.total === 0
                                  ? "none created"
                                  : "never used"}
                            </div>
                          </>
                        ) : (
                          <Unknown />
                        )}
                      </td>
                      <td className="px-4 py-3 text-sm">
                        <div className="flex items-center gap-2">
                          <span className="tabular-nums">
                            {compactNumber(person.usage?.requests ?? 0)}
                          </span>
                          <Sparkline values={person.spark} />
                        </div>
                        {person.usage?.cost_usd > 0 && (
                          <div className="text-xs text-muted-foreground">
                            {formatCost(person.usage.cost_usd)}
                          </div>
                        )}
                      </td>
                      <td className="px-4 py-3 text-sm">
                        {faulty ? (
                          <span className="inline-flex items-center gap-1 rounded-full bg-destructive/10 px-2 py-0.5 text-xs font-medium text-destructive">
                            <AlertTriangle className="size-3" />
                            {formatErrorRate(person.errors)}
                          </span>
                        ) : (
                          <span className="text-xs text-muted-foreground">
                            {formatErrorRate(person.errors)}
                          </span>
                        )}
                      </td>
                      <td
                        className="px-4 py-3"
                        onClick={(e) => e.stopPropagation()}
                      >
                        <div className="flex items-center justify-end gap-1">
                          <RowActions
                            person={person}
                            onOpen={() =>
                              void navigate({
                                to: "/people/$userId",
                                params: { userId: person.id },
                              })
                            }
                            onToggleEnabled={() => void handleToggleEnabled(person)}
                            onAssignAdmin={() => void handleAssignAdmin(person)}
                            onImpersonate={() => void handleImpersonate(person)}
                          />
                          <Chevron className="size-4 text-muted-foreground" />
                        </div>
                      </td>
                    </tr>
                  );
                })}
              </tbody>
            </table>
          </div>
        )}
      </div>

      <div className="flex items-center justify-between">
        <p className="text-sm text-muted-foreground">
          {total === 0
            ? "No people to show"
            : `Showing ${rangeStart} to ${rangeEnd} of ${total} people · counts are for the selected window`}
        </p>
        {totalPages > 1 && (
          <div className="flex items-center gap-2">
            <Button
              variant="outline"
              size="sm"
              onClick={() => set({ page: Math.max(0, page - 1) || undefined })}
              disabled={page === 0}
            >
              <ChevronLeft className="size-4" />
            </Button>
            <span className="text-sm">
              Page {page + 1} of {totalPages}
            </span>
            <Button
              variant="outline"
              size="sm"
              onClick={() => set({ page: Math.min(totalPages - 1, page + 1) })}
              disabled={page >= totalPages - 1}
            >
              <ChevronRight className="size-4" />
            </Button>
          </div>
        )}
      </div>
    </div>
  );
}

/**
 * The row's ⋮ menu. Radix DropdownMenu, portalled to <body>: the table sits
 * in an `overflow-x-auto` scroller (which also clips vertically) inside an
 * `overflow-hidden` card, and an absolutely positioned menu inside it was cut
 * off — with a single result the whole menu was hidden. The portal
 * escapes both, `collisionPadding` keeps it inside the viewport and flips it
 * above the trigger near the bottom edge, and Radix supplies Esc, outside
 * click and keyboard navigation.
 */
export function RowActions({
  person,
  onOpen,
  onToggleEnabled,
  onAssignAdmin,
  onImpersonate,
}: {
  person: Person;
  onOpen: () => void;
  onToggleEnabled: () => void;
  onAssignAdmin: () => void;
  onImpersonate: () => void;
}) {
  return (
    <DropdownMenu modal={false}>
      <DropdownMenuTrigger asChild>
        <button
          type="button"
          aria-label="Row actions"
          className="rounded p-1 transition-colors hover:bg-accent"
        >
          <MoreVertical className="size-4" />
        </button>
      </DropdownMenuTrigger>
      <DropdownMenuContent align="end" collisionPadding={8} className="w-56">
        <DropdownMenuItem className="gap-2" onSelect={onOpen}>
          <Users className="size-4" />
          Open person page
        </DropdownMenuItem>
        <DropdownMenuItem
          className={cn("gap-2", person.enabled ? "text-destructive" : "text-success")}
          onSelect={onToggleEnabled}
        >
          {person.enabled ? (
            <>
              <UserX className="size-4" />
              Suspend account
            </>
          ) : (
            <>
              <UserCheck className="size-4" />
              Re-activate account
            </>
          )}
        </DropdownMenuItem>
        {!person.is_admin && (
          <DropdownMenuItem className="gap-2" onSelect={onAssignAdmin}>
            <ShieldCheck className="size-4" />
            Make platform admin
          </DropdownMenuItem>
        )}
        {person.email && (
          <DropdownMenuItem className="gap-2" onSelect={onImpersonate}>
            <UserCog className="size-4" />
            Impersonate
          </DropdownMenuItem>
        )}
      </DropdownMenuContent>
    </DropdownMenu>
  );
}

/** The organization cell when the list is narrowed to one organization. */
function SelectedOrgCell({ person, orgRef }: { person: Person; orgRef: string }) {
  const m = person.memberships?.find(
    (x) => x.public_id === orgRef || String(x.organization_id) === orgRef,
  );
  // Listed only with Show disabled; the backend says so per row.
  const disabled = person.org_disabled ? (
    <Pill tone="bad" dot>
      <span title={person.org_disabled_at ? `Since ${new Date(person.org_disabled_at).toLocaleString()}` : undefined}>
        Disabled in {m?.name ?? "this organization"}
      </span>
    </Pill>
  ) : null;
  if (!m) {
    return (
      <span className="flex flex-wrap items-center gap-1.5">
        <OrgPill person={person} />
        {disabled}
      </span>
    );
  }
  const role = (m.is_owner ? "owner" : m.role) as OrgRoleFilter | undefined;
  const others = Math.max(0, (person.memberships?.length ?? 1) - 1);
  return (
    <span className="flex flex-wrap items-center gap-1.5">
      <Pill tone={person.org_disabled ? "muted" : "ok"}>{m.name}</Pill>
      {disabled}
      {role && (
        <span className="text-xs text-foreground">{ORG_ROLE_LABELS[role] ?? role}</span>
      )}
      {others > 0 && (
        <span className="text-xs text-muted-foreground">
          +{others} {others === 1 ? "org" : "orgs"}
        </span>
      )}
    </span>
  );
}

function TeamsCell({ person }: { person: Person }) {
  const teams = person.org_teams ?? [];
  if (teams.length === 0) return <span className="text-xs text-muted-foreground">—</span>;
  return (
    <span className="flex flex-wrap gap-1">
      {teams.map((t) => (
        <Pill key={t.id} className="border border-border bg-background">
          <span title={t.path}>{t.path.replace(/ \/ /g, " › ")}</span>
        </Pill>
      ))}
    </span>
  );
}

/**
 * Direct platform roles from auth. Everyone holds the platform member
 * baseline, so it is shown only when it is all the person has; null means
 * auth did not answer, which is "unknown", not "none".
 */
function PlatformRoleCell({ roles }: { roles?: string[] | null }) {
  if (roles === null || roles === undefined) return <Unknown />;
  const notable = roles.filter((r) => r !== "member");
  if (notable.length === 0) {
    return (
      <span className="text-xs text-muted-foreground">
        {roles.includes("member") ? "Member" : "—"}
      </span>
    );
  }
  return (
    <span className="flex flex-wrap items-center gap-1">
      {notable.map((r) => (
        <span key={r} className="inline-flex items-center gap-1 text-xs font-medium">
          <ShieldCheck className="size-3.5 text-primary" aria-hidden />
          {platformRoleLabel(r)}
        </span>
      ))}
    </span>
  );
}
