import { Info } from "lucide-react";

import {
  Select,
  SelectContent,
  SelectGroup,
  SelectItem,
  SelectLabel,
  SelectTrigger,
  SelectValue,
} from "@tokamak/ui";
import {
  Tooltip,
  TooltipContent,
  TooltipTrigger,
} from "@tokamak/ui";
import { cn } from "@/lib/utils";
import type { ScopeKind } from "@/services/rbac-service";

import { RBAC_COPY } from "./rbac-copy";
import {
  isOverrideScope,
  overrideScopes,
  primaryScopes,
  scopeNodeFor,
} from "./rbac-scope-tree";

type CommonProps = {
  excludePlatform?: boolean;
  disabled?: boolean;
  triggerClassName?: string;
  /** When true (default), render the contextual helper paragraph below the trigger
   * if the selected scope is an override scope. */
  helperBelow?: boolean;
  placeholder?: string;
};

type WithAllProps = CommonProps & {
  includeAll: true;
  value: ScopeKind | "all";
  onValueChange: (s: ScopeKind | "all") => void;
};

type StrictProps = CommonProps & {
  includeAll?: false;
  value: ScopeKind;
  onValueChange: (s: ScopeKind) => void;
};

export type ScopeSelectProps = WithAllProps | StrictProps;

export function ScopeSelect(props: ScopeSelectProps) {
  const {
    value,
    excludePlatform,
    disabled,
    triggerClassName,
    helperBelow = true,
    placeholder,
    includeAll,
  } = props;

  const handleChange = (next: string) => {
    if (includeAll) {
      (props as WithAllProps).onValueChange(next as ScopeKind | "all");
    } else {
      (props as StrictProps).onValueChange(next as ScopeKind);
    }
  };

  const primary = primaryScopes().filter(
    (n) => !(excludePlatform && n.kind === "platform"),
  );
  const overrides = overrideScopes();

  const selectedNode =
    value === "all" ? undefined : scopeNodeFor(value as ScopeKind);
  const showHelper =
    helperBelow &&
    value !== "all" &&
    isOverrideScope(value as ScopeKind) &&
    selectedNode != null;

  return (
    <div className="space-y-1.5">
      <Select
        value={value}
        onValueChange={handleChange}
        disabled={disabled}
      >
        <SelectTrigger className={cn("h-9", triggerClassName)}>
          <SelectValue placeholder={placeholder} />
        </SelectTrigger>
        <SelectContent>
          {includeAll && (
            <SelectGroup>
              <SelectItem value="all">All scopes</SelectItem>
            </SelectGroup>
          )}
          <SelectGroup>
            <SelectLabel className="text-[10px] uppercase tracking-wide text-muted-foreground">
              {RBAC_COPY.scopeGroupHeadings.primary}
            </SelectLabel>
            {primary.map((node) => (
              <SelectItem key={node.kind} value={node.kind}>
                {node.label}
              </SelectItem>
            ))}
          </SelectGroup>
          <SelectGroup>
            <SelectLabel className="flex items-center gap-1 text-[10px] uppercase tracking-wide text-muted-foreground">
              {RBAC_COPY.scopeGroupHeadings.override}
              <Tooltip>
                <TooltipTrigger asChild>
                  <span
                    className="inline-flex cursor-help text-muted-foreground/70"
                    aria-label="About per-entity overrides"
                  >
                    <Info className="size-3" />
                  </span>
                </TooltipTrigger>
                <TooltipContent className="max-w-xs">
                  {RBAC_COPY.scopeGroupTooltips.override}
                </TooltipContent>
              </Tooltip>
            </SelectLabel>
            {overrides.map((node) => (
              <SelectItem key={node.kind} value={node.kind}>
                <span className="flex items-center gap-1.5">
                  <span className="text-muted-foreground/70">↳</span>
                  <span className="text-sm">{node.label}</span>
                </span>
              </SelectItem>
            ))}
          </SelectGroup>
        </SelectContent>
      </Select>
      {showHelper && (
        <p className="text-[11px] leading-snug text-muted-foreground">
          <span className="font-medium text-amber-700 dark:text-amber-300">
            {RBAC_COPY.scopeSelect.overrideHelperPrefix}
          </span>
          {selectedNode!.description}
        </p>
      )}
    </div>
  );
}
