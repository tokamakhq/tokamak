import { KeyRound, LineChart } from "lucide-react";
import { Tabs, TabsList, TabsTrigger, ToggleGroup, ToggleGroupItem } from "@tokamak/ui";

import { CredentialSourcePanel } from "./credential-source-panel";

const RANGES = [
  { value: "7d", label: "7 days" },
  { value: "30d", label: "30 days" },
  { value: "90d", label: "90 days" },
] as const;

/**
 * The Analytics page's switch between the shared usage workspace and the
 * organization's credential-source split. The workspace's own tab strip lives
 * in @tokamak/analytics, so the split is a page-level view (`view=credential-source`)
 * rather than a fifth workspace tab.
 */
export function AnalyticsViewSwitch({ view, onView }: { view: "usage" | "credential-source"; onView: (view: "usage" | "credential-source") => void }) {
  return (
    <Tabs value={view} onValueChange={(v) => onView(v as "usage" | "credential-source")}>
      <TabsList aria-label="Analytics view" className="h-auto w-fit max-w-full flex-wrap justify-start gap-1 p-1 [&_[data-slot=tabs-trigger]]:gap-1.5">
        <TabsTrigger value="usage"><LineChart className="size-3.5" aria-hidden /> Usage</TabsTrigger>
        <TabsTrigger value="credential-source" data-testid="tab-credential-source"><KeyRound className="size-3.5" aria-hidden /> Credential source</TabsTrigger>
      </TabsList>
    </Tabs>
  );
}

/** Credential source for the active organization over a 7 / 30 / 90-day window carried in `range`. */
export function AnalyticsCredentialSource({ orgId, days, onRange }: { orgId: number; days: number; onRange: (range: string) => void }) {
  const value = days >= 90 ? "90d" : days >= 30 ? "30d" : "7d";
  return (
    <div className="space-y-4">
      <div className="flex flex-wrap items-center justify-between gap-3">
        <p className="text-sm text-muted-foreground">
          Usage cost uses your internal price for requests your keys served and Tokamak list price for everything else. <span className="underline">Only “Charged by Tokamak” reaches your credit.</span>
        </p>
        <ToggleGroup type="single" variant="segmented" size="sm" className="shrink-0" value={value} onValueChange={(v) => v && onRange(v)} aria-label="Window">
          {RANGES.map((r) => <ToggleGroupItem key={r.value} value={r.value}>{r.label}</ToggleGroupItem>)}
        </ToggleGroup>
      </div>
      <CredentialSourcePanel orgId={orgId} days={days < 7 ? 7 : days} />
    </div>
  );
}
