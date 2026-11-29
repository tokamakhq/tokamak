import { useEffect, useState } from "react";
import { Search, X } from "lucide-react";
import { Select, SelectContent, SelectItem, SelectTrigger, SelectValue } from "@tokamak/ui";
import type { FilterKey } from "../types";
import { cn } from "../lib/cn";
import { formatInt } from "../lib/format";
import { shortModelName } from "../lib/format";
import { clientLabel } from "./sessions-table";

/** One option in a filter dropdown, with how many sessions carry it in range. */
export interface InsightsFilterOption {
  value: string;
  label: string;
  count?: number;
  /** Where the option sits in a structure ("Engineering / Platform"), shown muted. */
  path?: string;
}

export interface InsightsFilterBarProps {
  /** The filters the view carries; only `model`, `teamId` and `client` are edited here. */
  filters: Partial<Record<FilterKey, string | undefined>>;
  /** Which of the three dropdowns the surface honours; the others are hidden. */
  keys: FilterKey[];
  models?: InsightsFilterOption[];
  teams?: InsightsFilterOption[];
  clients?: InsightsFilterOption[];
  onFilterChange: (key: FilterKey, value: string | undefined) => void;
  onClear?: () => void;
  /** Client-side name search across the People and Sessions tables. */
  search?: string;
  onSearchChange?: (value: string) => void;
  /** Client-side theme filter on the People table, set by a theme chip. */
  theme?: string;
  onThemeChange?: (theme: string | undefined) => void;
  className?: string;
}

const ANY = "__any__";

/** A model's dropdown label: the short name, or the raw id when shortening loses nothing. */
export function modelOptionLabel(model: string): string {
  return shortModelName(model, 40);
}

function FilterSelect({ label, value, options, onChange, testId }: { label: string; value: string | undefined; options: InsightsFilterOption[]; onChange: (v: string | undefined) => void; testId: string }) {
  // A value the range no longer carries still shows, so a stale link explains itself.
  const known = options.some((o) => o.value === value);
  const all = value && !known ? [{ value, label: value }, ...options] : options;
  return (
    <Select value={value ?? ANY} onValueChange={(v) => onChange(v === ANY ? undefined : v)}>
      <SelectTrigger size="sm" className={cn("min-w-32 text-xs", value && "border-primary/50 bg-primary/5 font-medium")} aria-label={label} data-testid={testId}>
        <span className="text-muted-foreground">{label}</span>
        <SelectValue placeholder="Any" />
      </SelectTrigger>
      <SelectContent>
        <SelectItem value={ANY}>Any {label.toLowerCase()}</SelectItem>
        {all.map((o) => (
          <SelectItem key={o.value} value={o.value}>
            <span className="flex w-full items-center justify-between gap-3">
              <span className="truncate">{o.label}{o.path ? <span className="ml-1 text-muted-foreground">· {o.path}</span> : null}</span>
              {o.count != null ? <span className="font-mono text-[10px] text-muted-foreground tabular-nums">{formatInt(o.count)}</span> : null}
            </span>
          </SelectItem>
        ))}
      </SelectContent>
    </Select>
  );
}

/**
 * The Insights filter bar: model, team and client dropdowns that narrow every
 * panel on the page through the URL, plus a name search that narrows the
 * People and Sessions tables in the browser. The dropdowns list only what
 * the range carries, with a session count beside each option, so an empty
 * result is never one click away.
 */
export function InsightsFilterBar({ filters, keys, models = [], teams = [], clients = [], onFilterChange, onClear, search, onSearchChange, theme, onThemeChange, className }: InsightsFilterBarProps) {
  const [draft, setDraft] = useState(search ?? "");
  useEffect(() => {
    setDraft(search ?? "");
  }, [search]);
  useEffect(() => {
    if (!onSearchChange) return;
    const id = setTimeout(() => {
      if (draft !== (search ?? "")) onSearchChange(draft);
    }, 200);
    return () => clearTimeout(id);
  }, [draft, search, onSearchChange]);
  const active = (["model", "teamId", "client"] as FilterKey[]).filter((k) => keys.includes(k) && filters[k]);
  const activeCount = active.length + (theme ? 1 : 0);
  const clientOptions = clients.map((c) => ({ ...c, label: clientLabel(c.value) }));
  return (
    <fieldset className={cn("flex min-w-0 flex-wrap items-center gap-2 border-0 p-0", className)} data-testid="insights-filter-bar">
      <legend className="sr-only">Filters</legend>
      {onSearchChange ? (
        <label className="relative inline-flex items-center">
          <Search className="pointer-events-none absolute left-2 size-3.5 text-muted-foreground" aria-hidden />
          <input
            type="search"
            value={draft}
            onChange={(e) => setDraft(e.target.value)}
            placeholder="Find a person…"
            aria-label="Find a person by name or email"
            data-testid="insights-filter-search"
            className="h-8 w-44 rounded-md border border-input bg-transparent pl-7 pr-2 text-xs outline-none placeholder:text-muted-foreground focus-visible:border-ring focus-visible:ring-[3px] focus-visible:ring-ring/50"
          />
        </label>
      ) : null}
      {keys.includes("teamId") && (teams.length > 0 || filters.teamId) ? <FilterSelect label="Team" value={filters.teamId} options={teams} onChange={(v) => onFilterChange("teamId", v)} testId="insights-filter-team" /> : null}
      {keys.includes("model") ? <FilterSelect label="Model" value={filters.model} options={models} onChange={(v) => onFilterChange("model", v)} testId="insights-filter-model" /> : null}
      {keys.includes("client") ? <FilterSelect label="Client" value={filters.client} options={clientOptions} onChange={(v) => onFilterChange("client", v)} testId="insights-filter-client" /> : null}
      {theme && onThemeChange ? (
        <span className="inline-flex h-8 items-center gap-1 rounded-md border border-primary/50 bg-primary/5 pl-2.5 pr-1 text-xs" data-testid="insights-filter-theme">
          <span className="text-muted-foreground">Theme</span>
          <span className="font-medium">{theme}</span>
          <button type="button" onClick={() => onThemeChange(undefined)} className="ml-0.5 flex size-5 items-center justify-center rounded text-muted-foreground hover:bg-muted hover:text-foreground" aria-label="Remove theme filter"><X className="size-3" aria-hidden /></button>
        </span>
      ) : null}
      {activeCount > 0 && onClear ? (
        <button type="button" onClick={onClear} className="inline-flex h-8 items-center gap-1 rounded-md px-2 text-xs text-muted-foreground hover:bg-muted/60 hover:text-foreground" data-testid="insights-filter-clear">
          <X className="size-3" aria-hidden />Clear {activeCount === 1 ? "filter" : `${activeCount} filters`}
        </button>
      ) : null}
    </fieldset>
  );
}

/** Case-insensitive match of a name search against a person's name and email. */
export function matchesPerson(search: string | undefined, person: { name?: string; email?: string }): boolean {
  const q = (search ?? "").trim().toLowerCase();
  if (!q) return true;
  return (person.name ?? "").toLowerCase().includes(q) || (person.email ?? "").toLowerCase().includes(q);
}
