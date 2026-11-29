import type { ReactNode } from "react";
import { AlertTriangle, Inbox, RefreshCw } from "lucide-react";
import { Button, Skeleton } from "@tokamak/ui";
import { cn } from "../lib/cn";

/** A dashboard panel: card surface, optional header row, padded body. */
export function Panel({
  title,
  description,
  actions,
  children,
  className,
  bodyClassName,
  "data-testid": testId,
}: {
  title?: ReactNode;
  description?: ReactNode;
  actions?: ReactNode;
  children: ReactNode;
  className?: string;
  bodyClassName?: string;
  "data-testid"?: string;
}) {
  const hasHeader = title != null || description != null || actions != null;
  return (
    <section
      data-testid={testId}
      className={cn("flex min-w-0 flex-col rounded-xl border border-border bg-card text-card-foreground", className)}
    >
      {hasHeader && (
        <header className="flex flex-wrap items-start justify-between gap-3 border-b border-border px-4 py-3">
          <div className="min-w-0">
            {title != null && <h3 className="text-sm font-semibold leading-tight">{title}</h3>}
            {description != null && (
              <p className="mt-0.5 text-xs text-muted-foreground">{description}</p>
            )}
          </div>
          {actions != null && <div className="flex min-w-0 max-w-full flex-wrap items-center gap-2">{actions}</div>}
        </header>
      )}
      <div className={cn("min-w-0 flex-1 p-4", bodyClassName)}>{children}</div>
    </section>
  );
}

export function EmptyState({
  title = "Nothing here yet",
  description,
  className,
  icon,
}: {
  title?: string;
  description?: string;
  className?: string;
  icon?: ReactNode;
}) {
  return (
    <div
      role="status"
      className={cn(
        "flex h-full min-h-[160px] flex-col items-center justify-center gap-2 rounded-lg border border-dashed border-border px-6 py-8 text-center",
        className,
      )}
    >
      <div className="flex size-9 items-center justify-center rounded-full bg-muted text-muted-foreground">
        {icon ?? <Inbox className="size-4" aria-hidden />}
      </div>
      <p className="text-sm font-medium">{title}</p>
      {description && <p className="max-w-sm text-xs text-muted-foreground">{description}</p>}
    </div>
  );
}

export function ErrorBanner({
  message,
  onRetry,
  className,
}: {
  message: string;
  onRetry?: () => void;
  className?: string;
}) {
  return (
    <div
      role="alert"
      className={cn(
        "flex items-center justify-between gap-3 rounded-lg border border-destructive/40 bg-destructive/10 px-4 py-3 text-sm",
        className,
      )}
    >
      <div className="flex items-center gap-2">
        <AlertTriangle className="size-4 shrink-0 text-destructive" aria-hidden />
        <span>{message}</span>
      </div>
      {onRetry && (
        <Button variant="outline" size="xs" onClick={onRetry}>
          <RefreshCw className="size-3" aria-hidden />
          Retry
        </Button>
      )}
    </div>
  );
}

export function LoadingBlock({ className }: { className?: string }) {
  return <Skeleton className={cn("h-[260px] w-full rounded-lg", className)} />;
}

const SKELETON_ROW_IDS = ["r1", "r2", "r3", "r4", "r5", "r6", "r7", "r8", "r9", "r10", "r11", "r12"];

/** Rows of skeleton lines standing in for a table (up to twelve). */
export function TableSkeleton({ rows = 6, className }: { rows?: number; className?: string }) {
  return (
    <div className={cn("space-y-2", className)} aria-busy="true" aria-live="polite">
      {SKELETON_ROW_IDS.slice(0, Math.min(rows, SKELETON_ROW_IDS.length)).map((id) => (
        <Skeleton key={id} className="h-9 w-full" />
      ))}
    </div>
  );
}
