// people-advanced-filters.tsx — the People directory's "Advanced" filter row:
// Organization, Team, Org role, Platform role, Clear all.
//
// Every picker writes through `onChange` into the route's search params; this
// file holds only transient UI state (an open popover, a draft selection, the
// org search box). The backend applies every filter in SQL before paginating,
// so nothing here filters rows itself.
import { useEffect, useMemo, useState, type ButtonHTMLAttributes } from "react";
import { Check, ChevronDown, Loader2, X } from "lucide-react";
import {
  Button,
  Checkbox,
  Popover,
  PopoverContent,
  PopoverTrigger,
} from "@tokamak/ui";

import { cn } from "@/lib/utils";
import {
  ORG_ROLES,
  ORG_ROLE_LABELS,
  PLATFORM_ROLE_NONE,
  clearAdvancedFilters,
  hasAdvancedFilters,
  joinList,
  patchSearch,
  platformRoleLabel,
  splitList,
  type PeopleSearch,
} from "@/lib/people-filters";
import {
  peopleService,
  type OrgOption,
  type OrgTeamOption,
} from "@/services/people-service";

interface Props {
  search: PeopleSearch;
  onChange: (next: PeopleSearch) => void;
}

function FilterButton({
  label,
  value,
  active,
  disabled,
  title,
  ...rest
}: {
  label: string;
  value: string;
  active: boolean;
  disabled?: boolean;
  title?: string;
} & ButtonHTMLAttributes<HTMLButtonElement>) {
  return (
    <button
      type="button"
      disabled={disabled}
      title={title}
      {...rest}
      className={cn(
        "inline-flex items-center gap-1.5 rounded-md border px-3 py-1.5 text-xs transition-colors",
        active ? "border-primary/60 bg-primary/10 text-foreground" : "border-border bg-background",
        disabled ? "cursor-not-allowed opacity-50" : "hover:bg-accent",
      )}
    >
      <span className="text-muted-foreground">{label}:</span>
      <span className="max-w-48 truncate font-medium">{value}</span>
      <ChevronDown className="size-3.5 text-muted-foreground" />
    </button>
  );
}

// ── Organization ─────────────────────────────────────────────────────

function OrganizationFilter({ search, onChange }: Props) {
  const [open, setOpen] = useState(false);
  const [query, setQuery] = useState("");
  const [options, setOptions] = useState<OrgOption[]>([]);
  const [loading, setLoading] = useState(false);
  const [selected, setSelected] = useState<OrgOption | null>(null);

  // The URL carries the org's public id; resolve its name for the button.
  useEffect(() => {
    if (!search.org) return;
    if (selected && (selected.public_id === search.org || String(selected.id) === search.org)) return;
    let alive = true;
    peopleService
      .searchOrganizations(search.org, 5)
      .then((rows) => {
        if (!alive) return;
        const hit = rows.find((o) => o.public_id === search.org || String(o.id) === search.org);
        setSelected(hit ?? null);
      })
      .catch(() => undefined);
    return () => {
      alive = false;
    };
  }, [search.org, selected]);

  // Debounced so typing a name does not fire a request per keystroke.
  useEffect(() => {
    if (!open) return;
    let alive = true;
    const handle = setTimeout(() => {
      setLoading(true);
      peopleService
        .searchOrganizations(query, 20)
        .then((rows) => {
          if (alive) setOptions(rows);
        })
        .catch(() => {
          if (alive) setOptions([]);
        })
        .finally(() => {
          if (alive) setLoading(false);
        });
    }, 250);
    return () => {
      alive = false;
      clearTimeout(handle);
    };
  }, [open, query]);

  const label = search.org ? (selected?.name ?? search.org) : "Any";

  return (
    <Popover open={open} onOpenChange={setOpen}>
      <PopoverTrigger asChild>
        <FilterButton label="Organization" value={label} active={Boolean(search.org)} />
      </PopoverTrigger>
      <PopoverContent align="start" collisionPadding={8} className="w-80 p-2">
        <input
          autoFocus
          value={query}
          onChange={(e) => setQuery(e.target.value)}
          placeholder="Search organizations…"
          aria-label="Search organizations"
          className="mb-2 w-full rounded-md border border-border bg-background px-2 py-1.5 text-sm"
        />
        <div className="max-h-64 overflow-y-auto" role="listbox" aria-label="Organizations">
          {search.org && (
            <button
              type="button"
              className="flex w-full items-center gap-2 rounded px-2 py-1.5 text-left text-sm text-muted-foreground hover:bg-accent"
              onClick={() => {
                setSelected(null);
                onChange(patchSearch(search, { org: undefined }));
                setOpen(false);
              }}
            >
              <X className="size-3.5" /> Any organization
            </button>
          )}
          {loading && options.length === 0 ? (
            <div className="flex items-center gap-2 px-2 py-3 text-xs text-muted-foreground">
              <Loader2 className="size-3.5 animate-spin" /> Searching…
            </div>
          ) : options.length === 0 ? (
            <div className="px-2 py-3 text-xs text-muted-foreground">No organization matches.</div>
          ) : (
            options.map((o) => {
              const isSelected = search.org === o.public_id || search.org === String(o.id);
              return (
                <button
                  key={o.id}
                  type="button"
                  role="option"
                  aria-selected={isSelected}
                  className="flex w-full items-center gap-2 rounded px-2 py-1.5 text-left text-sm hover:bg-accent"
                  onClick={() => {
                    setSelected(o);
                    onChange(patchSearch(search, { org: o.public_id || String(o.id) }));
                    setOpen(false);
                  }}
                >
                  <Check className={cn("size-3.5", isSelected ? "opacity-100" : "opacity-0")} />
                  <span className="truncate">{o.name}</span>
                  {o.archived && <span className="text-xs text-muted-foreground">archived</span>}
                  <span className="ml-auto truncate text-xs text-muted-foreground">{o.slug}</span>
                </button>
              );
            })
          )}
        </div>
      </PopoverContent>
    </Popover>
  );
}

// ── Team ─────────────────────────────────────────────────────────────

function TeamFilter({ search, onChange }: Props) {
  const [open, setOpen] = useState(false);
  // Keyed by the organization they belong to, so a stale list is never
  // shown for a newly chosen organization while its own list loads.
  const [loaded, setLoaded] = useState<{ org: string; teams: OrgTeamOption[] | null; failed: boolean } | null>(null);

  useEffect(() => {
    const org = search.org;
    if (!org) return;
    let alive = true;
    peopleService
      .orgTeams(org)
      .then((rows) => {
        if (alive) setLoaded({ org, teams: rows, failed: false });
      })
      .catch(() => {
        if (alive) setLoaded({ org, teams: null, failed: true });
      });
    return () => {
      alive = false;
    };
  }, [search.org]);

  const current_ = loaded && loaded.org === search.org ? loaded : null;
  const teams = current_?.teams ?? null;
  const failed = current_?.failed ?? false;

  const current = teams?.find((t) => t.public_id === search.team || String(t.id) === search.team);
  const value = !search.team
    ? "Any"
    : `${current?.name ?? search.team}${search.subteams ? " ⊃" : ""}`;

  return (
    <Popover open={open} onOpenChange={setOpen}>
      <PopoverTrigger asChild>
        <FilterButton
          label="Team"
          value={value}
          active={Boolean(search.team)}
          disabled={!search.org}
          title={search.org ? undefined : "Choose an organization first"}
        />
      </PopoverTrigger>
      <PopoverContent align="start" collisionPadding={8} className="w-80 p-2">
        <label className="mb-2 flex items-center gap-2 px-2 text-xs">
          <Checkbox
            checked={Boolean(search.subteams)}
            disabled={!search.team}
            onCheckedChange={(v) => onChange(patchSearch(search, { subteams: v === true ? true : undefined }))}
            aria-label="Include sub-teams"
          />
          incl. sub-teams
        </label>
        <div className="max-h-64 overflow-y-auto" role="listbox" aria-label="Teams">
          {search.team && (
            <button
              type="button"
              className="flex w-full items-center gap-2 rounded px-2 py-1.5 text-left text-sm text-muted-foreground hover:bg-accent"
              onClick={() => {
                onChange(patchSearch(search, { team: undefined }));
                setOpen(false);
              }}
            >
              <X className="size-3.5" /> Any team
            </button>
          )}
          {failed ? (
            <div className="px-2 py-3 text-xs text-destructive">Could not load this organization's teams.</div>
          ) : teams === null ? (
            <div className="flex items-center gap-2 px-2 py-3 text-xs text-muted-foreground">
              <Loader2 className="size-3.5 animate-spin" /> Loading teams…
            </div>
          ) : teams.length === 0 ? (
            <div className="px-2 py-3 text-xs text-muted-foreground">This organization has no teams.</div>
          ) : (
            teams.map((t) => {
              const isSelected = t.public_id === search.team || String(t.id) === search.team;
              return (
                <button
                  key={t.id}
                  type="button"
                  role="option"
                  aria-selected={isSelected}
                  title={t.path}
                  className="flex w-full items-center gap-2 rounded py-1.5 pr-2 text-left text-sm hover:bg-accent"
                  style={{ paddingLeft: `${8 + t.depth * 14}px` }}
                  onClick={() => {
                    onChange(patchSearch(search, { team: t.public_id || String(t.id) }));
                    setOpen(false);
                  }}
                >
                  <Check className={cn("size-3.5 shrink-0", isSelected ? "opacity-100" : "opacity-0")} />
                  <span className={cn("truncate", t.archived && "text-muted-foreground line-through")}>
                    {t.name}
                  </span>
                  {t.archived && <span className="text-xs text-muted-foreground">archived</span>}
                </button>
              );
            })
          )}
        </div>
      </PopoverContent>
    </Popover>
  );
}

// ── Multi-select (org role, platform role) ───────────────────────────

function MultiSelectFilter({
  label,
  options,
  selected,
  onApply,
  loading,
  emptyHint,
}: {
  label: string;
  options: { value: string; label: string }[];
  selected: string[];
  onApply: (values: string[]) => void;
  loading?: boolean;
  emptyHint?: string;
}) {
  const [open, setOpen] = useState(false);
  const [draft, setDraft] = useState<string[]>(selected);
  const [query, setQuery] = useState("");

  const labelFor = (v: string) => options.find((o) => o.value === v)?.label ?? v;
  const value = selected.length ? selected.map(labelFor).join(", ") : "Any";
  const visible = options.filter((o) => o.label.toLowerCase().includes(query.trim().toLowerCase()));

  return (
    <Popover
      open={open}
      onOpenChange={(next) => {
        if (next) {
          setDraft(selected);
          setQuery("");
        }
        setOpen(next);
      }}
    >
      <PopoverTrigger asChild>
        <FilterButton label={label} value={value} active={selected.length > 0} />
      </PopoverTrigger>
      <PopoverContent align="start" collisionPadding={8} className="w-72 p-2">
        <input
          value={query}
          onChange={(e) => setQuery(e.target.value)}
          placeholder={`Filter ${label.toLowerCase()}s…`}
          aria-label={`Filter ${label.toLowerCase()}s`}
          className="mb-2 w-full rounded-md border border-border bg-background px-2 py-1.5 text-sm"
        />
        <div className="max-h-64 overflow-y-auto">
          {loading ? (
            <div className="flex items-center gap-2 px-2 py-3 text-xs text-muted-foreground">
              <Loader2 className="size-3.5 animate-spin" /> Loading…
            </div>
          ) : visible.length === 0 ? (
            <div className="px-2 py-3 text-xs text-muted-foreground">{emptyHint ?? "Nothing matches."}</div>
          ) : (
            visible.map((o) => (
              <label key={o.value} className="flex cursor-pointer items-center gap-2 rounded px-2 py-1.5 text-sm hover:bg-accent">
                <Checkbox
                  checked={draft.includes(o.value)}
                  onCheckedChange={(v) =>
                    setDraft((d) => (v === true ? [...d, o.value] : d.filter((x) => x !== o.value)))
                  }
                />
                {o.label}
              </label>
            ))
          )}
        </div>
        <div className="mt-2 flex justify-end gap-2 border-t border-border pt-2">
          <Button variant="outline" size="sm" onClick={() => setDraft([])}>
            Reset
          </Button>
          <Button
            size="sm"
            onClick={() => {
              // Keep the options' order so the URL is stable for one choice.
              onApply(options.map((o) => o.value).filter((v) => draft.includes(v)));
              setOpen(false);
            }}
          >
            Apply
          </Button>
        </div>
      </PopoverContent>
    </Popover>
  );
}

// ── The row ──────────────────────────────────────────────────────────

export function PeopleAdvancedFilters({ search, onChange }: Props) {
  const [platformRoles, setPlatformRoles] = useState<string[] | null>(null);

  // The Platform role choices come from auth's catalog, not a list compiled
  // into the console, so a role added there shows up here.
  useEffect(() => {
    let alive = true;
    peopleService
      .platformRoles()
      .then((roles) => {
        if (alive) setPlatformRoles(roles);
      })
      .catch(() => {
        if (alive) setPlatformRoles([]);
      });
    return () => {
      alive = false;
    };
  }, []);

  const orgRoleOptions = useMemo(
    () => ORG_ROLES.map((r) => ({ value: r, label: ORG_ROLE_LABELS[r] })),
    [],
  );
  const platformRoleOptions = useMemo(() => {
    const names = platformRoles ?? [];
    // Keep a role that is in the URL selectable even if the catalog read
    // failed, so the operator can still see and clear it.
    const extra = splitList(search.platform_role).filter(
      (r) => r !== PLATFORM_ROLE_NONE && !names.includes(r),
    );
    return [...names, ...extra, PLATFORM_ROLE_NONE].map((r) => ({
      value: r,
      label: platformRoleLabel(r),
    }));
  }, [platformRoles, search.platform_role]);

  return (
    <div className="flex flex-wrap items-center gap-2" data-testid="people-advanced-filters">
      <span className="w-24 text-xs text-muted-foreground">Advanced</span>
      <OrganizationFilter search={search} onChange={onChange} />
      <TeamFilter search={search} onChange={onChange} />
      <MultiSelectFilter
        label="Org role"
        options={orgRoleOptions}
        selected={splitList(search.org_role)}
        onApply={(values) => onChange(patchSearch(search, { org_role: joinList(values) }))}
      />
      <MultiSelectFilter
        label="Platform role"
        options={platformRoleOptions}
        selected={splitList(search.platform_role)}
        loading={platformRoles === null}
        onApply={(values) => onChange(patchSearch(search, { platform_role: joinList(values) }))}
      />
      {hasAdvancedFilters(search) && (
        <button
          type="button"
          onClick={() => onChange(clearAdvancedFilters(search))}
          className="px-2 py-1 text-xs text-muted-foreground underline-offset-2 hover:text-foreground hover:underline"
        >
          Clear all
        </button>
      )}
    </div>
  );
}
