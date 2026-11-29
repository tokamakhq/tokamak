import { useState, type ReactNode } from "react";
import { CalendarRange, RefreshCw } from "lucide-react";
import {
  Button,
  Popover,
  PopoverContent,
  PopoverTrigger,
  ToggleGroup,
  ToggleGroupItem,
} from "@tokamak/ui";
import type { DateWindow, Granularity, RangePreset } from "../types";
import { cn } from "../lib/cn";
import {
  GRANULARITY_LABELS,
  MAX_CUSTOM_DAYS,
  RANGE_PRESETS,
  customWindow,
  describeWindow,
} from "../lib/ranges";

export interface RangeToolbarProps {
  range: RangePreset;
  start?: string;
  end?: string;
  window: DateWindow;
  granularity: Granularity;
  granularities: Granularity[];
  showGranularity?: boolean;
  isFetching?: boolean;
  onRangeChange: (range: RangePreset) => void;
  onCustomWindow: (start: string, end: string) => void;
  onGranularityChange: (g: Granularity) => void;
  onRefresh: () => void;
  /** Rendered after the window description: filters that narrow the whole page (the tag picker). */
  filters?: ReactNode;
  /** Rendered in the right-hand group, before Refresh: export and the like. */
  trailing?: ReactNode;
  className?: string;
}

/** Range presets, a custom-window popover, the bucket size and a refresh. */
export function RangeToolbar({
  range,
  start,
  end,
  window,
  granularity,
  granularities,
  showGranularity = true,
  isFetching,
  onRangeChange,
  onCustomWindow,
  onGranularityChange,
  onRefresh,
  filters,
  trailing,
  className,
}: RangeToolbarProps) {
  return (
    <div className={cn("flex flex-wrap items-center gap-2", className)} data-testid="analytics-toolbar">
      <ToggleGroup
        type="single"
        variant="segmented"
        size="sm"
        value={range === "custom" ? "" : range}
        onValueChange={(v) => {
          if (v) onRangeChange(v as RangePreset);
        }}
        className="max-w-full flex-wrap"
        aria-label="Time range"
      >
        {RANGE_PRESETS.map((p) => (
          <ToggleGroupItem key={p.value} value={p.value} aria-label={p.label}>
            {p.label}
          </ToggleGroupItem>
        ))}
      </ToggleGroup>

      <CustomRangePopover
        active={range === "custom"}
        start={start}
        end={end}
        onApply={onCustomWindow}
      />

      <span className="hidden text-xs text-muted-foreground sm:inline" data-testid="analytics-window">
        {describeWindow(window)}
      </span>

      {filters}

      <div className="ml-auto flex max-w-full flex-wrap items-center gap-2">
        {trailing}
        <ToggleGroup
          type="single"
          variant="segmented"
          size="sm"
          value={granularity}
          className={showGranularity ? undefined : "hidden"}
          onValueChange={(v) => {
            if (v) onGranularityChange(v as Granularity);
          }}
          aria-label="Bucket size"
        >
          {granularities.map((g) => (
            <ToggleGroupItem key={g} value={g} aria-label={`${GRANULARITY_LABELS[g]} buckets`}>
              {GRANULARITY_LABELS[g]}
            </ToggleGroupItem>
          ))}
        </ToggleGroup>
        <Button
          variant="outline"
          size="icon-sm"
          onClick={onRefresh}
          aria-label="Refresh"
          title="Refresh"
          disabled={isFetching}
        >
          <RefreshCw className={cn("size-4", isFetching && "animate-spin")} aria-hidden />
        </Button>
      </div>
    </div>
  );
}

function CustomRangePopover({
  active,
  start,
  end,
  onApply,
}: {
  active: boolean;
  start?: string;
  end?: string;
  onApply: (start: string, end: string) => void;
}) {
  const [open, setOpen] = useState(false);
  const [draftStart, setDraftStart] = useState(start?.slice(0, 10) ?? "");
  const [draftEnd, setDraftEnd] = useState(end?.slice(0, 10) ?? "");
  const valid = customWindow(draftStart, draftEnd) !== null;

  return (
    <Popover
      open={open}
      onOpenChange={(next) => {
        setOpen(next);
        if (next) {
          setDraftStart(start?.slice(0, 10) ?? "");
          setDraftEnd(end?.slice(0, 10) ?? "");
        }
      }}
    >
      <PopoverTrigger asChild>
        <Button
          variant={active ? "secondary" : "outline"}
          size="sm"
          aria-label="Custom date range"
          aria-pressed={active}
        >
          <CalendarRange className="size-4" aria-hidden />
          Custom
        </Button>
      </PopoverTrigger>
      <PopoverContent align="start" className="w-72 space-y-3">
        <div className="space-y-1">
          <p className="text-sm font-medium">Custom range</p>
          <p className="text-xs text-muted-foreground">
            Whole days, UTC. Up to {MAX_CUSTOM_DAYS} days.
          </p>
        </div>
        <div className="grid grid-cols-2 gap-2">
          <label className="space-y-1 text-xs">
            <span className="text-muted-foreground">From</span>
            <input
              type="date"
              value={draftStart}
              max={draftEnd || undefined}
              onChange={(e) => setDraftStart(e.target.value)}
              className="h-8 w-full rounded-md border border-input bg-background px-2 text-sm"
              aria-label="Start date"
            />
          </label>
          <label className="space-y-1 text-xs">
            <span className="text-muted-foreground">To</span>
            <input
              type="date"
              value={draftEnd}
              min={draftStart || undefined}
              onChange={(e) => setDraftEnd(e.target.value)}
              className="h-8 w-full rounded-md border border-input bg-background px-2 text-sm"
              aria-label="End date"
            />
          </label>
        </div>
        <div className="flex justify-end gap-2">
          <Button variant="ghost" size="sm" onClick={() => setOpen(false)}>
            Cancel
          </Button>
          <Button
            size="sm"
            disabled={!valid}
            onClick={() => {
              onApply(draftStart, draftEnd);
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
