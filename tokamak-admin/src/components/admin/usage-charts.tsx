import { useMemo } from "react";
import {
  AreaChart,
  Area,
  XAxis,
  YAxis,
  CartesianGrid,
  Tooltip,
  ResponsiveContainer,
  LineChart,
  Line,
  Legend,
} from "recharts";
import { formatNumber, formatCurrency, parseCost, type TimeGranularity } from "@/lib/usage-utils";

interface UsageChartsProps {
  trends: PlatformDailyTrend[];
  isLoading?: boolean;
  granularity?: TimeGranularity;
}

function formatDateByGranularity(
  dateStr: string,
  granularity: TimeGranularity,
): string {
  const date = new Date(dateStr);
  switch (granularity) {
    case "minutes":
      return date.toLocaleTimeString("en-US", {
        hour: "2-digit",
        minute: "2-digit",
      });
    case "hours":
      return date.toLocaleTimeString("en-US", {
        hour: "2-digit",
        minute: "2-digit",
      });
    case "days":
    default:
      return date.toLocaleDateString("en-US", {
        month: "short",
        day: "numeric",
      });
  }
}

const TOOLTIP_STYLE = {
  backgroundColor: "var(--card)",
  border: "1px solid var(--border)",
  borderRadius: "8px",
};

export function UsageCharts({
  trends,
  isLoading,
  granularity = "days",
}: UsageChartsProps) {
  const chartData = useMemo(
    () =>
      trends.map((t) => ({
        date: t.date,
        label: formatDateByGranularity(t.date, granularity),
        promptTokens: t.total_prompt_tokens,
        completionTokens: t.total_completion_tokens,
        totalTokens: t.total_tokens,
        requests: t.request_count,
        cost: parseCost(t.estimated_cost_usd),
      })),
    [trends, granularity],
  );

  if (isLoading) {
    return (
      <div className="grid gap-6 lg:grid-cols-3">
        {[0, 1, 2].map((i) => (
          <div key={i} className="rounded-lg border bg-card p-4">
            <div className="h-[280px] flex items-center justify-center">
              <div className="animate-pulse bg-muted rounded w-full h-full" />
            </div>
          </div>
        ))}
      </div>
    );
  }

  if (chartData.length === 0) {
    return (
      <div className="rounded-lg border bg-card p-8 text-center text-muted-foreground">
        No trend data available for the selected period
      </div>
    );
  }

  return (
    <div className="grid gap-6 lg:grid-cols-3">
      {/* Token Usage Chart */}
      <div className="rounded-lg border bg-card">
        <div className="border-b p-4">
          <h2 className="font-semibold">Token Usage</h2>
          <p className="text-sm text-muted-foreground">
            Prompt vs completion tokens
          </p>
        </div>
        <div className="p-4">
          <ResponsiveContainer width="100%" height={280}>
            <AreaChart data={chartData}>
              <defs>
                <linearGradient
                  id="promptGradient"
                  x1="0"
                  y1="0"
                  x2="0"
                  y2="1"
                >
                  <stop
                    offset="5%"
                    stopColor="#8b5cf6"
                    stopOpacity={0.8}
                  />
                  <stop
                    offset="95%"
                    stopColor="#8b5cf6"
                    stopOpacity={0.1}
                  />
                </linearGradient>
                <linearGradient
                  id="completionGradient"
                  x1="0"
                  y1="0"
                  x2="0"
                  y2="1"
                >
                  <stop
                    offset="5%"
                    stopColor="#22c55e"
                    stopOpacity={0.8}
                  />
                  <stop
                    offset="95%"
                    stopColor="#22c55e"
                    stopOpacity={0.1}
                  />
                </linearGradient>
              </defs>
              <CartesianGrid
                strokeDasharray="3 3"
                className="stroke-muted"
              />
              <XAxis
                dataKey="label"
                tick={{ fontSize: 11 }}
                tickLine={false}
                axisLine={false}
                className="text-muted-foreground"
              />
              <YAxis
                tick={{ fontSize: 11 }}
                tickLine={false}
                axisLine={false}
                tickFormatter={formatNumber}
                className="text-muted-foreground"
                width={45}
              />
              <Tooltip
                contentStyle={TOOLTIP_STYLE}
                labelStyle={{ color: "var(--foreground)" }}
                formatter={(value: number, name: string) => [
                  formatNumber(value),
                  name === "promptTokens" ? "Prompt" : "Completion",
                ]}
              />
              <Legend
                formatter={(value) =>
                  value === "promptTokens" ? "Prompt" : "Completion"
                }
              />
              <Area
                type="monotone"
                dataKey="promptTokens"
                stackId="1"
                stroke="#8b5cf6"
                fill="url(#promptGradient)"
              />
              <Area
                type="monotone"
                dataKey="completionTokens"
                stackId="1"
                stroke="#22c55e"
                fill="url(#completionGradient)"
              />
            </AreaChart>
          </ResponsiveContainer>
        </div>
      </div>

      {/* Token Cost Chart */}
      <div className="rounded-lg border bg-card">
        <div className="border-b p-4">
          <h2 className="font-semibold">Token Cost</h2>
          <p className="text-sm text-muted-foreground">
            Estimated cost in USD
          </p>
        </div>
        <div className="p-4">
          <ResponsiveContainer width="100%" height={280}>
            <AreaChart data={chartData}>
              <defs>
                <linearGradient
                  id="costGradient"
                  x1="0"
                  y1="0"
                  x2="0"
                  y2="1"
                >
                  <stop
                    offset="5%"
                    stopColor="#10b981"
                    stopOpacity={0.8}
                  />
                  <stop
                    offset="95%"
                    stopColor="#10b981"
                    stopOpacity={0.1}
                  />
                </linearGradient>
              </defs>
              <CartesianGrid
                strokeDasharray="3 3"
                className="stroke-muted"
              />
              <XAxis
                dataKey="label"
                tick={{ fontSize: 11 }}
                tickLine={false}
                axisLine={false}
                className="text-muted-foreground"
              />
              <YAxis
                tick={{ fontSize: 11 }}
                tickLine={false}
                axisLine={false}
                tickFormatter={(v: number) => formatCurrency(v)}
                className="text-muted-foreground"
                width={50}
              />
              <Tooltip
                contentStyle={TOOLTIP_STYLE}
                labelStyle={{ color: "var(--foreground)" }}
                formatter={(value: number) => [
                  formatCurrency(value),
                  "Cost",
                ]}
              />
              <Legend formatter={() => "Cost (USD)"} />
              <Area
                type="monotone"
                dataKey="cost"
                stroke="#10b981"
                fill="url(#costGradient)"
              />
            </AreaChart>
          </ResponsiveContainer>
        </div>
      </div>

      {/* Activity Chart */}
      <div className="rounded-lg border bg-card">
        <div className="border-b p-4">
          <h2 className="font-semibold">Activity</h2>
          <p className="text-sm text-muted-foreground">
            API requests over time
          </p>
        </div>
        <div className="p-4">
          <ResponsiveContainer width="100%" height={280}>
            <LineChart data={chartData}>
              <CartesianGrid
                strokeDasharray="3 3"
                className="stroke-muted"
              />
              <XAxis
                dataKey="label"
                tick={{ fontSize: 11 }}
                tickLine={false}
                axisLine={false}
                className="text-muted-foreground"
              />
              <YAxis
                tick={{ fontSize: 11 }}
                tickLine={false}
                axisLine={false}
                tickFormatter={formatNumber}
                className="text-muted-foreground"
                width={45}
              />
              <Tooltip
                contentStyle={TOOLTIP_STYLE}
                labelStyle={{ color: "var(--foreground)" }}
                formatter={(value: number) => [
                  formatNumber(value),
                  "Requests",
                ]}
              />
              <Legend formatter={() => "Requests"} />
              <Line
                type="monotone"
                dataKey="requests"
                stroke="#f97316"
                strokeWidth={2}
                dot={false}
                activeDot={{ r: 4 }}
              />
            </LineChart>
          </ResponsiveContainer>
        </div>
      </div>
    </div>
  );
}
