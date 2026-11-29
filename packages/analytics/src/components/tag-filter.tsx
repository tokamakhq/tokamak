import { useMemo, useState, type ReactNode } from "react";
import { ChevronDown, Tag } from "lucide-react";
import { Button, Popover, PopoverContent, PopoverTrigger } from "@tokamak/ui";
import type { AnalyticsQuery, AnalyticsSource } from "../types";
import { cn } from "../lib/cn";
import { formatCompact, formatCurrency } from "../lib/format";
import { queryKey, useAnalyticsQuery } from "../lib/query";

/** How many of the window's tags the picker offers before free text. */
export const TAG_OPTIONS = 50;

// The ingest shape (usagemeta.NormalizeTag): lower-cased and trimmed, then
// at most 64 characters of [a-z0-9._:/@-] starting with a letter or digit.
const TAG_SHAPE = /^[a-z0-9][a-z0-9._:/@-]{0,63}$/;

/** A typed tag in the form usage records store it, or null when it is not a tag. */
export function normalizeTag(raw: string): string | null {
  const v = raw.trim().toLowerCase();
  return TAG_SHAPE.test(v) ? v : null;
}

export interface TagFilterProps {
  source: AnalyticsSource;
  /** The page's query; the picker lists tags for its window and other filters, never its own tag. */
  query: AnalyticsQuery;
  value?: string;
  onChange: (tag: string | undefined) => void;
  className?: string;
}

/**
 * Narrows the workspace to one X-Tokamak-Tag label. The options are the
 * window's tags (a `by=tag` breakdown under every other filter), so a person
 * picks a tag that has traffic; anything else can be typed in.
 */
export function TagFilter({ source, query, value, onChange, className }: TagFilterProps) {
  const [open, setOpen] = useState(false);
  const [text, setText] = useState("");
  const options = useMemo<AnalyticsQuery>(() => {
    const filters = { ...query.filters };
    delete filters.tag;
    return { window: query.window, filters };
  }, [query]);
  const page = useAnalyticsQuery(
    open ? queryKey(source.key, "tag-options", options, TAG_OPTIONS) : null,
    (signal) => source.breakdown(options, "tag", { sort: "requests", limit: TAG_OPTIONS, offset: 0 }, signal),
    { enabled: open },
  );

  const needle = text.trim().toLowerCase();
  const rows = (page.data?.rows ?? []).filter((r) => r.key !== "none" && (!needle || r.key.includes(needle)));
  const untagged = page.data?.rows.find((r) => r.key === "none");
  const typed = needle ? normalizeTag(needle) : null;
  const typedIsListed = typed != null && rows.some((r) => r.key === typed);
  const choose = (tag: string | undefined) => {
    onChange(tag);
    setOpen(false);
    setText("");
  };
  const label = value === "none" ? "Untagged" : value;

  return (
    <Popover open={open} onOpenChange={setOpen}>
      <PopoverTrigger asChild>
        <Button
          variant={value ? "secondary" : "outline"}
          size="sm"
          className={cn("max-w-full", className)}
          aria-label={value ? `Tag filter: ${label}` : "Filter by tag"}
          data-testid="analytics-tag-filter"
        >
          <Tag className="size-4" aria-hidden />
          <span className="max-w-[160px] truncate">{value ? `Tag: ${label}` : "Tag"}</span>
          <ChevronDown className="size-3.5 opacity-60" aria-hidden />
        </Button>
      </PopoverTrigger>
      <PopoverContent align="start" className="w-[min(340px,calc(100vw-32px))] p-0">
        <div className="border-b p-2.5">
          <input
            value={text}
            onChange={(e) => setText(e.target.value)}
            onKeyDown={(e) => {
              if (e.key === "Enter" && typed) choose(typed);
            }}
            placeholder="Search or type a tag"
            aria-label="Search or type a tag"
            className="h-8 w-full rounded-md border border-input bg-background px-2.5 text-sm"
          />
          {needle && !typed && <p className="mt-1.5 text-xs text-destructive">Tags are up to 64 characters of a–z, 0–9 and . _ : / @ -</p>}
        </div>
        <div className="max-h-72 overflow-y-auto py-1" role="listbox" aria-label="Tags">
          {page.isLoading && <p className="px-3 py-2 text-xs text-muted-foreground">Loading tags…</p>}
          {page.error && <p className="px-3 py-2 text-xs text-muted-foreground">Tags are available for windows up to 92 days.</p>}
          {page.data && rows.length === 0 && !typed && <p className="px-3 py-2 text-xs text-muted-foreground">No tagged requests in this window.</p>}
          {rows.map((row) => (
            <TagOption key={row.key} selected={row.key === value} onSelect={() => choose(row.key)}>
              <span className="truncate font-mono text-xs">{row.key}</span>
              <span className="ml-auto shrink-0 text-xs tabular-nums text-muted-foreground">
                {formatCompact(row.request_count)} req · {formatCurrency(row.estimated_cost_usd)}
              </span>
            </TagOption>
          ))}
          {typed && !typedIsListed && (
            <TagOption selected={false} onSelect={() => choose(typed)}>
              <span className="truncate text-xs">
                Use <span className="font-mono">{typed}</span>
              </span>
              <span className="ml-auto text-xs text-muted-foreground">↵</span>
            </TagOption>
          )}
          {(untagged || page.data) && !needle && (
            <>
              <div className="my-1 border-t" />
              <TagOption selected={value === "none"} onSelect={() => choose("none")}>
                <span className="text-xs">Untagged</span>
                {untagged && <span className="ml-auto text-xs tabular-nums text-muted-foreground">{formatCompact(untagged.request_count)} req</span>}
              </TagOption>
            </>
          )}
        </div>
        <div className="space-y-2 border-t px-3 py-2.5 text-xs text-muted-foreground">
          <p>
            Matches the tags sent with each request (<code>X-Tokamak-Tag</code>, <code>tokamak launch --tag</code>). Data capture default
            tags are added to capture records only, so they are not listed here.
          </p>
          {value && (
            <Button variant="ghost" size="xs" onClick={() => choose(undefined)}>
              Clear tag filter
            </Button>
          )}
        </div>
      </PopoverContent>
    </Popover>
  );
}

function TagOption({ selected, onSelect, children }: { selected: boolean; onSelect: () => void; children: ReactNode }) {
  return (
    <button
      type="button"
      role="option"
      aria-selected={selected}
      onClick={onSelect}
      className={cn("flex w-full items-center gap-2 px-3 py-1.5 text-left hover:bg-muted", selected && "bg-muted font-medium")}
    >
      {children}
    </button>
  );
}
