import { useMemo } from "react";
import { Layers, Loader2 } from "lucide-react";
import { Badge, Tooltip, TooltipContent, TooltipTrigger } from "@tokamak/ui";
import { formatDimensionLimit, formatWindow, scopeKindLabels } from "./shared";

// Renders the merged (min-wins) limits that already apply to a prospective
// policy target, with the scope each binding limit comes from. The form
// shows these values as inherited ceilings before the server enforces them.

function groupFilterLabel(group: EffectiveLimitGroup): string {
  const parts = [group.provider, group.model, group.source].filter(Boolean);
  if (group.tag_match?.length) parts.push(`tagged ${group.tag_match.join(" + ")}`);
  return parts.length ? parts.join(" / ") : "All traffic";
}

type EffectiveLimitsPreviewProps = {
  result: EffectiveLimitsResult | null;
  isLoading: boolean;
  scopeKind: UsageLimitScopeKind;
};

export function EffectiveLimitsPreview({
  result,
  isLoading,
  scopeKind,
}: EffectiveLimitsPreviewProps) {
  const groups = useMemo(() => result?.groups ?? [], [result]);

  return (
    <div
      className="rounded-md border bg-muted/20 p-3 space-y-2"
      data-testid="usage-limit-effective-preview"
    >
      <div className="flex items-center gap-2 text-sm font-medium">
        <Layers className="h-4 w-4 text-muted-foreground" />
        Limits already applying here
        {isLoading && (
          <Loader2 className="h-3.5 w-3.5 animate-spin text-muted-foreground" />
        )}
      </div>
      {!isLoading && groups.length === 0 && (
        <p className="text-xs text-muted-foreground">
          {scopeKind === "platform"
            ? "No platform policies yet — this will be the top-level ceiling."
            : "No inherited limits — select a target to resolve, or none apply yet."}
        </p>
      )}
      {groups.map((group, index) => (
        <div key={index} className="space-y-1">
          <div className="text-xs text-muted-foreground">
            {groupFilterLabel(group)}
          </div>
          <div className="flex flex-wrap gap-1.5">
            {group.dimensions.map((dimension) => (
              <Tooltip key={dimension.dimension}>
                <TooltipTrigger asChild>
                  <Badge
                    className="max-w-full flex-wrap whitespace-normal break-words text-left leading-relaxed"
                    variant={
                      dimension.enforcement_mode === "block"
                        ? "default"
                        : "outline"
                    }
                    data-testid={`usage-limit-effective-${dimension.dimension}`}
                  >
                    {formatDimensionLimit(dimension.dimension, dimension.limit)}{" "}
                    /{" "}
                    {formatWindow(
                      dimension.window_seconds,
                      dimension.window_kind,
                    )}
                    <span className="ml-1 opacity-70">
                      · {scopeKindLabels[dimension.source_scope_kind]} ·{" "}
                      {dimension.enforcement_mode === "block"
                        ? "Stops requests"
                        : "Track only"}{" "}
                      ·{" "}
                      {dimension.source_allocation === "per_user"
                        ? "Per member"
                        : dimension.source_allocation === "per_tag"
                          ? "Per tag value"
                          : "Shared"}
                    </span>
                  </Badge>
                </TooltipTrigger>
                <TooltipContent>
                  Binding limit from the{" "}
                  {scopeKindLabels[dimension.source_scope_kind].toLowerCase()}{" "}
                  policy #{dimension.source_policy_id} (
                  {dimension.source_allocation === "per_user"
                    ? "per user"
                    : dimension.source_allocation === "per_tag"
                      ? "per tag value"
                      : "shared pool"}
                  ,{" "}
                  {dimension.enforcement_mode === "block"
                    ? "hard limit"
                    : "tracking only"}
                  ). Limits using the same kind of period cannot exceed it.
                  Different periods apply independently.
                </TooltipContent>
              </Tooltip>
            ))}
          </div>
        </div>
      ))}
    </div>
  );
}
