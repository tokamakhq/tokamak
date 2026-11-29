import { useEffect, useMemo, useState } from "react";
import { Loader2 } from "lucide-react";
import {
  Table,
  TableBody,
  TableCell,
  TableHead,
  TableHeader,
  TableRow,
  ToggleGroup,
  ToggleGroupItem,
  toast,
} from "@tokamak/ui";
import { AgentBadge } from "@tokamak/analytics";
import type { ScopedUsageService } from "@/services/usage-limits-service";
import { UsageCharts } from "@/components/admin/usage-charts";
import {
  formatCurrency,
  formatNumber,
  formatTokens,
  getDateRange,
  getGranularity,
  parseCost,
  type DateRangePreset,
} from "@/lib/usage-utils";

// Org usage dashboard: spend + token trends, per-model breakdown and
// per-member breakdown for one scope, powered by the delegated analytics
// endpoints. Chart rendering reuses the platform-admin UsageCharts.

const PRESETS: DateRangePreset[] = ["7d", "14d", "30d", "90d"];

type ScopedUsageDashboardProps = {
  usage: ScopedUsageService;
};

export function ScopedUsageDashboard({ usage }: ScopedUsageDashboardProps) {
  const [preset, setPreset] = useState<DateRangePreset>("30d");
  const [summary, setSummary] = useState<PlatformUsageResponse | null>(null);
  const [trends, setTrends] = useState<PlatformDailyTrend[]>([]);
  const [members, setMembers] = useState<AllUsersUsageResponse | null>(null);
  const [isLoading, setIsLoading] = useState(true);

  useEffect(() => {
    let cancelled = false;

    async function loadData() {
      setIsLoading(true);
      const { startDate, endDate } = getDateRange(preset);
      const granularity = getGranularity(preset);
      try {
        const [summaryData, trendsData, membersData] = await Promise.all([
          usage.getUsage(startDate, endDate),
          usage.getTrends(startDate, endDate, granularity),
          usage.getMembers(startDate, endDate, 25, 0),
        ]);
        if (cancelled) return;
        setSummary(summaryData);
        setTrends(trendsData ?? []);
        setMembers(membersData);
      } catch (error) {
        if (cancelled) return;
        toast.error(
          error instanceof Error ? error.message : "Failed to load usage",
        );
      } finally {
        if (!cancelled) setIsLoading(false);
      }
    }

    loadData();
    return () => {
      cancelled = true;
    };
  }, [usage, preset]);

  const totals = summary?.total_usage;
  const statCards = useMemo(
    () => [
      {
        label: "Total spend",
        value: formatCurrency(parseCost(totals?.estimated_cost_usd)),
      },
      { label: "Tokens", value: formatTokens(totals?.total_tokens ?? 0) },
      { label: "Requests", value: formatNumber(totals?.request_count ?? 0) },
      {
        label: "Active members and agents",
        value: formatNumber(members?.total ?? 0),
      },
    ],
    [totals, members],
  );

  return (
    <div className="space-y-6" data-testid="scoped-usage-dashboard">
      <div className="flex items-center justify-between gap-3">
        <h2 className="text-sm font-semibold">Usage</h2>
        <ToggleGroup
          type="single"
          variant="segmented"
          size="xs"
          value={preset}
          onValueChange={(value) => {
            if (PRESETS.includes(value as DateRangePreset)) {
              setPreset(value as DateRangePreset);
            }
          }}
        >
          {PRESETS.map((option) => (
            <ToggleGroupItem key={option} value={option}>
              {option}
            </ToggleGroupItem>
          ))}
        </ToggleGroup>
      </div>

      <div className="grid grid-cols-2 gap-3 md:grid-cols-4">
        {statCards.map((card) => (
          <div key={card.label} className="rounded-lg border bg-card p-4">
            <div className="text-xs text-muted-foreground">{card.label}</div>
            <div className="mt-1 text-xl font-semibold">
              {isLoading ? "—" : card.value}
            </div>
          </div>
        ))}
      </div>

      <UsageCharts
        trends={trends}
        isLoading={isLoading}
        granularity={getGranularity(preset)}
      />

      <div className="grid grid-cols-1 gap-6 xl:grid-cols-2">
        <div className="rounded-lg border bg-card p-5">
          <h3 className="mb-3 text-sm font-semibold">By model</h3>
          {isLoading ? (
            <div className="flex justify-center py-10">
              <Loader2 className="h-6 w-6 animate-spin text-primary" />
            </div>
          ) : (
            <Table>
              <TableHeader>
                <TableRow>
                  <TableHead>Model</TableHead>
                  <TableHead className="text-right">Tokens</TableHead>
                  <TableHead className="text-right">Requests</TableHead>
                  <TableHead className="text-right">Cost</TableHead>
                </TableRow>
              </TableHeader>
              <TableBody>
                {(summary?.by_model ?? []).map((row) => (
                  <TableRow key={row.model || row.provider}>
                    <TableCell className="font-medium">
                      {row.model || "unknown"}
                    </TableCell>
                    <TableCell className="text-right">
                      {formatTokens(row.total_tokens)}
                    </TableCell>
                    <TableCell className="text-right">
                      {formatNumber(row.request_count)}
                    </TableCell>
                    <TableCell className="text-right">
                      {formatCurrency(parseCost(row.estimated_cost_usd))}
                    </TableCell>
                  </TableRow>
                ))}
                {!summary?.by_model?.length && (
                  <TableRow>
                    <TableCell
                      colSpan={4}
                      className="py-8 text-center text-muted-foreground"
                    >
                      No usage in this period
                    </TableCell>
                  </TableRow>
                )}
              </TableBody>
            </Table>
          )}
        </div>

        <div className="rounded-lg border bg-card p-5">
          <h3 className="mb-3 text-sm font-semibold">By member</h3>
          {isLoading ? (
            <div className="flex justify-center py-10">
              <Loader2 className="h-6 w-6 animate-spin text-primary" />
            </div>
          ) : (
            <Table>
              <TableHeader>
                <TableRow>
                  <TableHead>Member</TableHead>
                  <TableHead className="text-right">Tokens</TableHead>
                  <TableHead className="text-right">Requests</TableHead>
                  <TableHead className="text-right">Cost</TableHead>
                </TableRow>
              </TableHeader>
              <TableBody>
                {(members?.users ?? []).map((member) => (
                  <TableRow key={member.user_id}>
                    <TableCell className="font-medium">
                      {member.principal_kind === "agent" ? (
                        <span className="inline-flex items-center gap-1.5">
                          {member.name || `Agent ${member.user_id}`}
                          <AgentBadge />
                        </span>
                      ) : (
                        member.email || member.username || member.name || `User ${member.user_id}`
                      )}
                    </TableCell>
                    <TableCell className="text-right">
                      {formatTokens(member.total_tokens)}
                    </TableCell>
                    <TableCell className="text-right">
                      {formatNumber(member.request_count)}
                    </TableCell>
                    <TableCell className="text-right">
                      {formatCurrency(parseCost(member.estimated_cost_usd))}
                    </TableCell>
                  </TableRow>
                ))}
                {!members?.users?.length && (
                  <TableRow>
                    <TableCell
                      colSpan={4}
                      className="py-8 text-center text-muted-foreground"
                    >
                      No member usage in this period
                    </TableCell>
                  </TableRow>
                )}
              </TableBody>
            </Table>
          )}
        </div>
      </div>
    </div>
  );
}
