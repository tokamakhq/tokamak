import { useState } from "react";
import { CalendarRange } from "lucide-react";
import { Button, Popover, PopoverContent, PopoverTrigger, ToggleGroup, ToggleGroupItem } from "@tokamak/ui";
import {
  type DateWindow,
  MAX_CUSTOM_DAYS,
  RANGE_PRESETS,
  type RangePreset,
  customWindow,
  describeWindow,
  resolveWindow,
} from "@tokamak/analytics";

// PeriodBar is the shared date control of People and Agents: Today, This
// week, the rolling presets, and a validated custom window. Every value is
// a whole UTC day and the bar says so; future, reversed, empty and over-long
// ranges are refused before they reach the URL. Current snapshots (roster
// membership, linked keys) do not change with the period — only usage does.

export interface PeriodState {
  range: RangePreset;
  start?: string;
  end?: string;
}

export function readPeriod(search: Record<string, string>): PeriodState {
  const range = RANGE_PRESETS.some((p) => p.value === search.range) || search.range === "custom" ? (search.range as RangePreset) : "7d";
  return { range, start: search.start, end: search.end };
}

export function periodSearch(period: PeriodState): Record<string, string> {
  const out: Record<string, string> = {};
  if (period.range !== "7d") out.range = period.range;
  if (period.range === "custom") {
    if (period.start) out.start = period.start;
    if (period.end) out.end = period.end;
  }
  return out;
}

export function periodWindow(period: PeriodState, now: Date = new Date()): DateWindow {
  return resolveWindow(period.range, period.start, period.end, now);
}

export function PeriodBar({ period, onChange, className }: { period: PeriodState; onChange: (next: PeriodState) => void; className?: string }) {
  const window = periodWindow(period);
  return (
    <div className={`flex flex-wrap items-center gap-2 ${className ?? ""}`} data-testid="period-bar">
      <ToggleGroup
        type="single"
        variant="segmented"
        size="sm"
        value={period.range === "custom" ? "" : period.range}
        onValueChange={(value) => {
          if (value) onChange({ range: value as RangePreset });
        }}
        aria-label="Period"
        className="max-w-full flex-wrap"
      >
        {RANGE_PRESETS.map((preset) => (
          <ToggleGroupItem key={preset.value} value={preset.value} aria-label={preset.label}>
            {preset.label}
          </ToggleGroupItem>
        ))}
      </ToggleGroup>
      <CustomPeriodPopover
        active={period.range === "custom"}
        start={period.start}
        end={period.end}
        onApply={(start, end) => onChange({ range: "custom", start, end })}
      />
      <span className="text-xs text-muted-foreground" data-testid="period-window">
        {describeWindow(window)} · UTC
      </span>
    </div>
  );
}

function CustomPeriodPopover({ active, start, end, onApply }: { active: boolean; start?: string; end?: string; onApply: (start: string, end: string) => void }) {
  const [open, setOpen] = useState(false);
  const [draftStart, setDraftStart] = useState(start ?? "");
  const [draftEnd, setDraftEnd] = useState(end ?? "");
  const valid = customWindow(draftStart, draftEnd) !== null;
  const today = new Date().toISOString().slice(0, 10);
  const reason = !draftStart || !draftEnd
    ? "Choose both dates."
    : draftEnd > today
      ? "The end date cannot be in the future."
      : draftEnd < draftStart
        ? "The end date must not precede the start date."
        : !valid
          ? `Up to ${MAX_CUSTOM_DAYS} whole days.`
          : "";
  return (
    <Popover
      open={open}
      onOpenChange={(next) => {
        setOpen(next);
        if (next) {
          setDraftStart(start ?? "");
          setDraftEnd(end ?? "");
        }
      }}
    >
      <PopoverTrigger asChild>
        <Button variant={active ? "secondary" : "outline"} size="sm" aria-label="Custom period" aria-pressed={active}>
          <CalendarRange className="size-4" aria-hidden />
          Custom
        </Button>
      </PopoverTrigger>
      <PopoverContent align="start" className="w-72 space-y-3">
        <div className="space-y-1">
          <p className="text-sm font-medium">Custom period</p>
          <p className="text-xs text-muted-foreground">Whole days, UTC. Up to {MAX_CUSTOM_DAYS} days, ending today or earlier.</p>
        </div>
        <div className="grid grid-cols-2 gap-2">
          <label className="space-y-1 text-xs">
            <span className="text-muted-foreground">From</span>
            <input type="date" value={draftStart} max={draftEnd || today} onChange={(e) => setDraftStart(e.target.value)} className="h-8 w-full rounded-md border border-input bg-background px-2 text-sm" aria-label="Start date" />
          </label>
          <label className="space-y-1 text-xs">
            <span className="text-muted-foreground">To</span>
            <input type="date" value={draftEnd} min={draftStart || undefined} max={today} onChange={(e) => setDraftEnd(e.target.value)} className="h-8 w-full rounded-md border border-input bg-background px-2 text-sm" aria-label="End date" />
          </label>
        </div>
        {reason ? <p role="status" className="text-xs text-muted-foreground">{reason}</p> : null}
        <div className="flex justify-end gap-2">
          <Button variant="ghost" size="sm" onClick={() => setOpen(false)}>Cancel</Button>
          <Button size="sm" disabled={!valid} onClick={() => { onApply(draftStart, draftEnd); setOpen(false); }}>Apply</Button>
        </div>
      </PopoverContent>
    </Popover>
  );
}
