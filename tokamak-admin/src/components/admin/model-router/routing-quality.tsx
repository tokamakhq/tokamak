import { useMemo, useState } from "react";
import { Link } from "@tanstack/react-router";
import { ArrowUpRight } from "lucide-react";
import { type RangePreset, RoutingPanel, queryKey, resolveWindow, useAnalyticsQuery } from "@tokamak/analytics";
import { Button, SectionCard, Select, SelectContent, SelectItem, SelectTrigger, SelectValue } from "@tokamak/ui";
import { platformAnalyticsSource } from "@/services/analytics-service";
import { useAuth } from "@/stores/auth-store";

const RANGES: { value: RangePreset; label: string }[] = [
  { value: "24h", label: "Last 24 hours" },
  { value: "7d", label: "Last 7 days" },
  { value: "30d", label: "Last 30 days" },
];

const ALL = "all";

// RoutingQuality is the routing report on the policy page: what the policies
// above did to real traffic. It reads the platform analytics surface —
// aggregates across organizations, or one organization's totals — so it
// never shows a tenant's requests (the Platform -> Organization wall); the
// per-request drill-down is the organization's own analytics page.
export function RoutingQuality({ organizations }: { organizations: { id: number; name: string }[] }) {
  const userId = useAuth((s) => s.user?.id ?? "anonymous");
  const source = useMemo(() => platformAnalyticsSource({ userId }), [userId]);
  const [range, setRange] = useState<RangePreset>("7d");
  const [org, setOrg] = useState<string>(ALL);
  // The window is fixed when the range changes, so the report key is stable
  // between renders; Refresh on the page reloads the policies, not this.
  const window = useMemo(() => resolveWindow(range, undefined, undefined, new Date()), [range]);
  const query = useMemo(() => ({ window, filters: org === ALL ? {} : { organizationId: org } }), [window, org]);
  const report = useAnalyticsQuery(queryKey(source.key, "router-quality", query), (signal) => {
    if (!source.routing) return Promise.reject(new Error("The routing report is unavailable"));
    return source.routing(query, undefined, signal);
  });

  return (
    <SectionCard
      data-testid="routing-quality"
      title="Routing quality"
      description="What the policies above did to real traffic: where auto-routed requests went and why, what they saved against the strongest tier, and how each tier fared."
      actions={
        <div className="flex flex-wrap items-center gap-2">
          <Select value={org} onValueChange={setOrg}>
            <SelectTrigger className="h-8 w-48 text-sm" aria-label="Organization">
              <SelectValue />
            </SelectTrigger>
            <SelectContent>
              <SelectItem value={ALL}>All organizations</SelectItem>
              {organizations.map((o) => (
                <SelectItem key={o.id} value={String(o.id)}>
                  {o.name}
                </SelectItem>
              ))}
            </SelectContent>
          </Select>
          <Select value={range} onValueChange={(v) => setRange(v as RangePreset)}>
            <SelectTrigger className="h-8 w-40 text-sm" aria-label="Window">
              <SelectValue />
            </SelectTrigger>
            <SelectContent>
              {RANGES.map((r) => (
                <SelectItem key={r.value} value={r.value}>
                  {r.label}
                </SelectItem>
              ))}
            </SelectContent>
          </Select>
          <Button asChild size="sm" variant="ghost">
            <Link to="/usage" search={{ tab: "routing", range }}>
              Usage analytics
              <ArrowUpRight className="w-3.5 h-3.5 ml-1" />
            </Link>
          </Button>
        </div>
      }
    >
      <RoutingPanel report={report.data} loading={report.isLoading} error={report.error} onRetry={report.refetch} window={window} />
    </SectionCard>
  );
}
