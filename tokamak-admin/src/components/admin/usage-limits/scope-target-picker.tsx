import { Loader2, Search } from "lucide-react";
import { Input } from "@tokamak/ui";
import {
  makeScopeTargetOption,
  scopeKindLabels,
  scopeTargetPlaceholder,
  type ScopeTargetOption,
} from "./shared";

type ScopeTargetPickerProps = {
  scopeKind: UsageLimitScopeKind;
  value: string;
  options: ScopeTargetOption[];
  search: string;
  isLoading: boolean;
  error: string | null;
  onSearchChange: (value: string) => void;
  onValueChange: (value: string) => void;
};

export function ScopeTargetPicker({
  scopeKind,
  value,
  options,
  search,
  isLoading,
  error,
  onSearchChange,
  onValueChange,
}: ScopeTargetPickerProps) {
  if (scopeKind === "platform") {
    return (
      <div
        className="flex h-10 items-center rounded-md border bg-muted/30 px-3 text-sm text-muted-foreground"
        data-testid="usage-limit-scope-platform"
      >
        No target needed
      </div>
    );
  }

  const selected =
    options.find((option) => option.value === value) ??
    (value
      ? makeScopeTargetOption(value, `${scopeKindLabels[scopeKind]} ${value}`, [
          `ID ${value}`,
        ])
      : null);
  const scopeLabel = scopeKindLabels[scopeKind].toLowerCase();

  return (
    <div className="space-y-2" data-testid="usage-limit-scope-picker">
      <div className="relative">
        <Search className="pointer-events-none absolute left-3 top-1/2 h-4 w-4 -translate-y-1/2 text-muted-foreground" />
        <Input
          id="scope_target"
          className="pl-9 pr-9"
          value={search}
          placeholder={scopeTargetPlaceholder(scopeKind)}
          onChange={(event) => onSearchChange(event.target.value)}
          data-testid="usage-limit-scope-search"
        />
        {isLoading && (
          <Loader2 className="absolute right-3 top-1/2 h-4 w-4 -translate-y-1/2 animate-spin text-muted-foreground" />
        )}
      </div>

      {selected && (
        <div
          className="rounded-md border border-primary/40 bg-primary/10 px-3 py-2 text-sm"
          data-testid="usage-limit-scope-selected"
        >
          <div className="font-medium">{selected.label}</div>
          <div className="truncate text-xs text-muted-foreground">
            {selected.description || `ID ${selected.value}`}
          </div>
        </div>
      )}

      <div
        className="max-h-44 overflow-auto rounded-md border bg-background/30"
        data-testid="usage-limit-scope-options"
      >
        {isLoading && options.length === 0 ? (
          <div className="px-3 py-3 text-sm text-muted-foreground">
            Loading {scopeLabel}s...
          </div>
        ) : null}
        {!isLoading && error ? (
          <div className="px-3 py-3 text-sm text-destructive">{error}</div>
        ) : null}
        {!isLoading && !error && options.length === 0 ? (
          <div className="px-3 py-3 text-sm text-muted-foreground">
            No {scopeLabel}s found
          </div>
        ) : null}
        {options.map((option) => {
          const selectedOption = option.value === value;
          return (
            <button
              key={option.value}
              type="button"
              aria-pressed={selectedOption}
              className={[
                "flex w-full items-center justify-between gap-3 px-3 py-2 text-left text-sm transition-colors",
                selectedOption
                  ? "bg-primary/10 text-foreground"
                  : "hover:bg-background/70",
              ].join(" ")}
              data-testid={`usage-limit-scope-option-${option.value}`}
              onClick={() => onValueChange(option.value)}
            >
              <span className="min-w-0">
                <span className="block truncate font-medium">
                  {option.label}
                </span>
                <span className="block truncate text-xs text-muted-foreground">
                  {option.description || `ID ${option.value}`}
                </span>
              </span>
              <span className="shrink-0 text-xs text-muted-foreground">
                #{option.value}
              </span>
            </button>
          );
        })}
      </div>
    </div>
  );
}
