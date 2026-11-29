import { Loader2, RefreshCw, ShieldAlert } from "lucide-react";
import { Badge, Button, Progress } from "@tokamak/ui";
import {
  decisionProgress,
  filterLabel,
  formatReset,
  policyScope,
  type ScopeLabelMap,
} from "./shared";

type WindowsPanelProps = {
  status: UsageLimitStatus | null;
  scopeLabels: ScopeLabelMap;
  isLoading: boolean;
  onRefresh: () => void;
};

export function WindowsPanel({
  status,
  scopeLabels,
  isLoading,
  onRefresh,
}: WindowsPanelProps) {
  return (
    <div className="rounded-lg border bg-card p-5">
      <div className="flex items-center justify-between gap-3 mb-4">
        <div data-testid="usage-limit-current-window-header">
          <h2 className="text-sm font-semibold">Current window</h2>
          <p className="text-xs text-muted-foreground">
            {status?.decisions?.length
              ? `${status.decisions.length} active checks`
              : "No matching active window"}
          </p>
        </div>
        <Button
          type="button"
          variant="outline"
          size="sm"
          onClick={onRefresh}
          disabled={isLoading}
        >
          {isLoading ? (
            <Loader2 className="h-4 w-4 animate-spin" />
          ) : (
            <RefreshCw className="h-4 w-4" />
          )}
          Refresh
        </Button>
      </div>

      {isLoading ? (
        <div className="flex items-center justify-center py-16">
          <Loader2 className="h-7 w-7 animate-spin text-primary" />
        </div>
      ) : status?.decisions?.length ? (
        <div className="grid grid-cols-1 gap-3">
          {status.decisions.map((decision) => {
            const progress = decisionProgress(decision);
            return (
              <div
                key={`${decision.policy.id}-${decision.window.id}`}
                className="rounded-md border p-3 space-y-3"
                data-testid={`usage-limit-window-${decision.policy.id}`}
              >
                <div className="flex items-start justify-between gap-3">
                  <div className="min-w-0">
                    <div className="text-sm font-medium truncate">
                      {policyScope(decision.policy, scopeLabels)}
                    </div>
                    <div className="text-xs text-muted-foreground truncate">
                      {filterLabel(decision.policy)}
                    </div>
                  </div>
                  {decision.would_exceed ? (
                    <Badge variant="destructive">
                      <ShieldAlert className="h-3 w-3" />
                      Limit
                    </Badge>
                  ) : (
                    <Badge variant="outline">Open</Badge>
                  )}
                </div>
                <div className="space-y-1.5">
                  <div className="flex items-center justify-between text-xs">
                    <span className="text-muted-foreground">
                      {progress.label}
                    </span>
                    <span>
                      {progress.used} / {progress.limit}
                    </span>
                  </div>
                  <Progress value={progress.percent} />
                </div>
                <div className="text-xs text-muted-foreground">
                  Resets {formatReset(decision.window.window_end)}
                </div>
              </div>
            );
          })}
        </div>
      ) : (
        <div className="text-sm text-muted-foreground py-10 text-center">
          No current usage-limit windows
        </div>
      )}
    </div>
  );
}
