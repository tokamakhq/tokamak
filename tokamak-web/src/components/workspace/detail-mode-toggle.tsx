import { ToggleGroup, ToggleGroupItem } from "@tokamak/ui";
import { type DetailMode, useUIPreferences } from "@/stores/ui-preferences-store";

// The Simple / Advanced switch sits in the page header of each view that reads
// it (Analytics, Insights, People, Agents) — not in the shared navbar, where it
// would show on pages it does nothing for. Settings → Preferences sets it too.
// It changes information depth only: selection, dates, filters and roster
// expansion survive a switch because they live in the URL, and it grants
// nothing — a metric that is unavailable stays unavailable in Advanced.
export function DetailModeToggle({ className }: { className?: string }) {
  const mode = useUIPreferences((s) => s.detailMode);
  const setMode = useUIPreferences((s) => s.setDetailMode);
  return (
    <ToggleGroup
      type="single"
      variant="segmented"
      size="sm"
      value={mode}
      onValueChange={(value) => {
        if (value) setMode(value as DetailMode);
      }}
      aria-label="Detail level"
      className={className}
      data-testid="detail-mode"
    >
      <ToggleGroupItem value="simple" aria-label="Simple detail">Simple</ToggleGroupItem>
      <ToggleGroupItem value="advanced" aria-label="Advanced detail">Advanced</ToggleGroupItem>
    </ToggleGroup>
  );
}
