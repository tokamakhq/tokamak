import {
  AlertCircle,
  Loader2,
  RefreshCw,
  Search,
  X,
} from "lucide-react";
import {
  Card,
  CardContent,
  CardDescription,
  CardHeader,
} from "@tokamak/ui";
import { Input } from "@tokamak/ui";
import { Button } from "@tokamak/ui";
import { Label } from "@tokamak/ui";
import { cn } from "@/lib/utils";
import type { ScopeKind } from "@/services/rbac-service";

import { ScopeSelect } from "./scope-select";

export function StatsRow({
  items,
}: {
  items: Array<{ label: string; value: number | string }>;
}) {
  return (
    <div className="grid grid-cols-2 gap-3 sm:grid-cols-4">
      {items.map((s) => (
        <Card key={s.label} className="gap-1 py-3">
          <CardHeader className="px-3 [.border-b]:pb-2">
            <CardDescription className="text-[11px] uppercase tracking-wide">
              {s.label}
            </CardDescription>
          </CardHeader>
          <CardContent className="px-3">
            <div className="text-2xl font-semibold leading-none">{s.value}</div>
          </CardContent>
        </Card>
      ))}
    </div>
  );
}

export function Toolbar({
  query,
  onQuery,
  scope,
  onScope,
  onRefresh,
  action,
  searchPlaceholder = "Search by name or description",
}: {
  query: string;
  onQuery: (v: string) => void;
  scope: ScopeKind | "all";
  onScope: (s: ScopeKind | "all") => void;
  onRefresh: () => void | Promise<void>;
  action?: React.ReactNode;
  searchPlaceholder?: string;
}) {
  return (
    <div className="flex flex-wrap items-center gap-2 rounded-lg border bg-card p-2">
      <div className="relative min-w-[220px] flex-1">
        <Search className="pointer-events-none absolute left-2.5 top-1/2 size-4 -translate-y-1/2 text-muted-foreground" />
        <Input
          value={query}
          onChange={(e) => onQuery(e.target.value)}
          placeholder={searchPlaceholder}
          className="h-9 pl-8"
        />
        {query && (
          <button
            type="button"
            className="absolute right-2 top-1/2 -translate-y-1/2 rounded p-0.5 text-muted-foreground hover:bg-muted hover:text-foreground"
            onClick={() => onQuery("")}
            aria-label="Clear search"
          >
            <X className="size-3.5" />
          </button>
        )}
      </div>
      <ScopeSelect
        value={scope}
        onValueChange={onScope}
        includeAll
        triggerClassName="w-44"
        helperBelow={false}
      />
      <Button
        variant="outline"
        size="sm"
        onClick={() => void onRefresh()}
        className="h-9"
      >
        <RefreshCw className="mr-1.5 size-3.5" /> Refresh
      </Button>
      {action && <div className="ml-auto">{action}</div>}
    </div>
  );
}

export function ScopeBadge({ scope }: { scope: ScopeKind }) {
  const tone: Record<ScopeKind, string> = {
    platform: "bg-purple-500/15 text-purple-700 dark:text-purple-300",
    org: "bg-blue-500/15 text-blue-700 dark:text-blue-300",
  };
  return (
    <span
      className={cn(
        "inline-flex items-center rounded px-1.5 py-0.5 text-[10px] font-medium uppercase tracking-wide",
        tone[scope],
      )}
    >
      {scope}
    </span>
  );
}

export function Field({
  label,
  hint,
  className,
  children,
}: {
  label: string;
  hint?: string;
  className?: string;
  children: React.ReactNode;
}) {
  return (
    <div className={cn("space-y-1", className)}>
      <Label className="text-xs font-medium text-muted-foreground">{label}</Label>
      {children}
      {hint && <p className="text-[10px] text-muted-foreground">{hint}</p>}
    </div>
  );
}

export function ErrorBanner({ message }: { message: string }) {
  return (
    <div className="flex items-start gap-2 rounded-md border border-destructive/30 bg-destructive/10 p-2.5 text-sm text-destructive">
      <AlertCircle className="mt-0.5 size-4 shrink-0" />
      <span>{message}</span>
    </div>
  );
}

export function LoadingBlock({ compact = false }: { compact?: boolean }) {
  return (
    <div
      className={cn(
        "flex items-center justify-center text-muted-foreground",
        compact ? "py-4" : "py-12",
      )}
    >
      <Loader2 className="mr-2 size-4 animate-spin" />
      <span className="text-sm">Loading…</span>
    </div>
  );
}

export function EmptyState({
  icon: Icon,
  title,
  message,
  action,
  compact = false,
}: {
  icon: React.ComponentType<{ className?: string }>;
  title: string;
  message: string;
  action?: React.ReactNode;
  compact?: boolean;
}) {
  return (
    <div
      className={cn(
        "flex flex-col items-center justify-center rounded-lg border border-dashed bg-card text-center",
        compact ? "min-h-28 px-4 py-6" : "min-h-44 px-6 py-10",
      )}
    >
      <div
        className={cn(
          "mb-3 grid place-items-center rounded-md border bg-muted/30 shadow-sm",
          compact ? "size-10" : "size-12",
        )}
        aria-hidden="true"
      >
        <Icon
          className={cn(
            "text-muted-foreground",
            compact ? "size-4" : "size-5",
          )}
        />
      </div>
      <p className={cn("font-medium", compact && "text-sm")}>{title}</p>
      <p
        className={cn(
          "mt-1 max-w-md text-muted-foreground",
          compact ? "text-xs" : "text-sm",
        )}
      >
        {message}
      </p>
      {action && (
        <div className="mt-4 flex flex-wrap justify-center gap-2">{action}</div>
      )}
    </div>
  );
}
