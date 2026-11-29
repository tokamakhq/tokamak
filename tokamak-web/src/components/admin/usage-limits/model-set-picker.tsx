import { useId, useMemo, useState } from "react";
import { X } from "lucide-react";
import { Label } from "@tokamak/ui";
import { patternMatches, patternsFor } from "./model-patterns";

// Catalog-validated model set for a budget: exact model ids
// and prefix patterns ("anthropic/claude-opus-*", "openai/*"). Suggestions come
// from /v1/models; the server validates again on save and answers 422
// unknown_model, whose entries arrive here as `rejected`.

export type CatalogModel = {
  id: string;
  model_display_name?: string;
  provider_name?: string;
};

type Suggestion = {
  kind: "model" | "line" | "vendor";
  value: string;
  label: string;
  detail: string;
};

export function ModelSetPicker({
  models,
  ids,
  patterns,
  rejected = [],
  catalogUnavailable,
  onChange,
}: {
  models: CatalogModel[];
  ids: string[];
  patterns: string[];
  rejected?: string[];
  catalogUnavailable?: boolean;
  onChange: (next: { ids: string[]; patterns: string[] }) => void;
}) {
  const inputId = useId();
  const [query, setQuery] = useState("");
  // The suggestion Enter adds, moved by the arrow keys, hover and focus, so
  // aria-selected names the option that will actually be added.
  const [active, setActive] = useState(0);
  const catalog = useMemo(
    () => [...new Map(models.map((m) => [m.id.toLowerCase(), m])).values()],
    [models],
  );
  const known = useMemo(() => new Set(catalog.map((m) => m.id.toLowerCase())), [catalog]);
  const matchCount = (pattern: string) => catalog.filter((m) => patternMatches(pattern, m.id)).length;
  const isUnknown = (entry: string) =>
    rejected.includes(entry) ||
    (!catalogUnavailable &&
      catalog.length > 0 &&
      (entry.endsWith("*") ? matchCount(entry) === 0 : !known.has(entry)));

  const suggestions = useMemo<Suggestion[]>(() => {
    const q = query.trim().toLowerCase();
    if (!q) return [];
    const out: Suggestion[] = [];
    for (const m of catalog) {
      if (out.filter((s) => s.kind === "model").length >= 6) break;
      if (m.id.toLowerCase().includes(q) && !ids.includes(m.id.toLowerCase()))
        out.push({ kind: "model", value: m.id.toLowerCase(), label: m.id, detail: m.provider_name ?? "" });
    }
    const lines = new Map<string, number>();
    for (const m of catalog)
      for (const p of patternsFor(m.id.toLowerCase()))
        if (p.includes(q.replace(/\*$/, "")) && !patterns.includes(p)) lines.set(p, (lines.get(p) ?? 0) + 1);
    for (const [p, n] of [...lines.entries()].sort((a, b) => b[0].length - a[0].length).slice(0, 5))
      out.push({
        kind: p.split("/")[1] === "*" ? "vendor" : "line",
        value: p,
        label: p,
        detail: `${n} model${n === 1 ? "" : "s"} today`,
      });
    return out;
  }, [query, catalog, ids, patterns]);

  function add(entry: string) {
    const v = entry.trim().toLowerCase();
    if (!v) return;
    if (v.endsWith("*")) onChange({ ids, patterns: [...new Set([...patterns, v])].sort() });
    else onChange({ ids: [...new Set([...ids, v])].sort(), patterns });
    setQuery("");
    setActive(0);
  }
  function remove(entry: string) {
    onChange({ ids: ids.filter((i) => i !== entry), patterns: patterns.filter((p) => p !== entry) });
  }
  const unknown = [...patterns, ...ids].filter(isUnknown);

  return (
    <div className="space-y-2" data-testid="budget-model-set">
      <Label htmlFor={inputId}>Models (optional · validated against the catalog)</Label>
      <div className="flex min-h-10 flex-wrap items-center gap-1.5 rounded-md border border-input bg-background p-1.5">
        {[...patterns, ...ids].map((entry) => {
          const bad = isUnknown(entry);
          return (
            <span
              key={entry}
              data-testid="budget-model-chip"
              className={`inline-flex items-center gap-1 rounded-md border px-2 py-0.5 text-xs ${
                bad
                  ? "border-destructive/40 bg-destructive/10 text-destructive line-through"
                  : entry.endsWith("*")
                    ? "border-primary/30 bg-primary/10"
                    : "bg-muted"
              }`}
              title={entry.endsWith("*") && !bad ? `${matchCount(entry)} models in the catalog today` : undefined}
            >
              {entry}
              <button
                type="button"
                aria-label={`Remove ${entry}`}
                className="no-underline"
                onClick={() => remove(entry)}
              >
                <X className="size-3" aria-hidden="true" />
              </button>
            </span>
          );
        })}
        <input
          id={inputId}
          className="h-7 min-w-40 flex-1 bg-transparent px-1 text-sm outline-none"
          placeholder={ids.length + patterns.length ? "" : "All models — type to limit, e.g. claude-opus"}
          value={query}
          onChange={(e) => {
            setQuery(e.target.value);
            setActive(0);
          }}
          onKeyDown={(e) => {
            if (e.key === "ArrowDown" || e.key === "ArrowUp") {
              if (!suggestions.length) return;
              e.preventDefault();
              const step = e.key === "ArrowDown" ? 1 : -1;
              setActive((i) => (i + step + suggestions.length) % suggestions.length);
            }
            if (e.key === "Enter") {
              e.preventDefault();
              add(suggestions[Math.min(active, suggestions.length - 1)]?.value ?? query);
            }
            if (e.key === "Backspace" && !query) {
              const last = [...patterns, ...ids].at(-1);
              if (last) remove(last);
            }
          }}
        />
      </div>
      {suggestions.length > 0 && (
        <ul role="listbox" aria-label="Model suggestions" className="max-h-60 overflow-auto rounded-md border bg-popover p-1 text-sm shadow-sm">
          {suggestions.map((s, i) => (
            <li key={`${s.kind}:${s.value}`}>
              <button
                type="button"
                role="option"
                aria-selected={i === active}
                className={`flex w-full items-center justify-between gap-3 rounded px-2 py-1.5 text-left hover:bg-muted ${i === active ? "bg-muted" : ""}`}
                onMouseEnter={() => setActive(i)}
                onFocus={() => setActive(i)}
                onClick={() => add(s.value)}
              >
                <span className="truncate">
                  {s.label} <span className="text-muted-foreground">· {s.detail}</span>
                </span>
                <span className="rounded-full border px-2 text-xs text-muted-foreground">
                  {s.kind === "model" ? "model" : s.kind === "line" ? "model line" : "vendor"}
                </span>
              </button>
            </li>
          ))}
        </ul>
      )}
      {unknown.length > 0 && (
        <p role="alert" className="text-sm text-destructive">
          {unknown.join(", ")} {unknown.length === 1 ? "is" : "are"} not in the model catalog and will be rejected on save.
        </p>
      )}
      {catalogUnavailable && (
        <p role="status" className="text-sm text-muted-foreground">
          The model catalog could not be loaded; the server still validates the set when you save.
        </p>
      )}
      <p className="text-sm text-muted-foreground">
        {ids.length + patterns.length === 0
          ? "Counts every model."
          : "Requests to models outside this set are not counted here; they fall through to the other budgets that apply. A pattern also covers models added to the catalog later."}
      </p>
    </div>
  );
}
