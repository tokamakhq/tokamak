import { useMemo } from "react";
import { useNavigate } from "@tanstack/react-router";
import { Building2, KeyRound, ReceiptText, Undo2 } from "lucide-react";
import {
  Alert,
  AlertDescription,
  AlertTitle,
  Badge,
  Button,
  Empty,
  EmptyDescription,
  EmptyHeader,
  EmptyMedia,
  EmptyTitle,
  PageHeader,
  Skeleton,
  StatCard,
  Table,
  TableBody,
  TableCell,
  TableHead,
  TableHeader,
  TableRow,
} from "@tokamak/ui";

import { money, useBillingResource } from "@/components/admin/billing/shared";
import {
  byokAdminService,
  formatFeeBps,
  type ByokOrganizationRow,
  type ByokOverview,
} from "@/services/byok-admin-service";

// The platform's view of Bring your own key: which organizations route through
// their own provider keys, how much traffic those keys serve, what fell back to
// platform capacity (and was charged at list price) and what the platform fee
// earns. A row opens that organization's side panel on its BYOK tab, where the
// fee, fallback switch and allowed kinds are edited.
//
// Reads GET /v1/admin/byok/organizations (admin.workspace.manage).

const nf = new Intl.NumberFormat();

function isZero(dec: string): boolean {
  return Number(dec) === 0;
}

function Health({ row }: { row: ByokOrganizationRow }) {
  if (row.invalid_keys > 0) {
    return (
      <Badge variant="outline" className="border-destructive/40 bg-destructive/10 text-[11px] text-destructive">
        {row.invalid_keys} invalid
      </Badge>
    );
  }
  if (row.keys === 0) return <span className="text-muted-foreground">No keys</span>;
  return (
    <Badge variant="outline" className="border-success/40 bg-success/10 text-[11px] text-success">
      Healthy
    </Badge>
  );
}

/**
 * The fee-revenue tile. The contract's KPIs do not carry it; when the server
 * reports `fee_revenue_usd` it is shown as is. Otherwise the one figure that
 * can be stated exactly is zero — when no BYOK organization carries a fee.
 */
function feeRevenue(data: ByokOverview): { value: string; hint: string } {
  const enabled = data.organizations.filter((o) => o.byok_enabled);
  const withFee = enabled.filter((o) => o.fee_bps > 0);
  const rates = new Set(enabled.map((o) => o.fee_bps));
  const hint =
    withFee.length === 0
      ? "Fee 0% everywhere"
      : rates.size === 1
        ? `Fee ${formatFeeBps(withFee[0].fee_bps)} everywhere`
        : `Fee set on ${withFee.length} org${withFee.length === 1 ? "" : "s"}`;
  if (data.kpis.fee_revenue_usd !== undefined) return { value: money(data.kpis.fee_revenue_usd), hint };
  if (withFee.length === 0) return { value: money("0"), hint };
  return { value: "—", hint: `${hint} · revenue not reported` };
}

export function ByokOverviewPage() {
  const navigate = useNavigate();
  const [state, reload] = useBillingResource(() => byokAdminService.overview(), []);
  const data = state.kind === "ready" ? state.data : null;
  const loading = state.kind === "loading";

  const derived = useMemo(() => {
    if (!data) return null;
    const fallbackOrgs = data.organizations.filter((o) => !isZero(o.fallback_usd)).length;
    const invalidKeys = data.organizations.reduce((n, o) => n + o.invalid_keys, 0);
    // Busiest first; organizations with BYOK off sink to the bottom.
    const rows = [...data.organizations].sort(
      (a, b) =>
        Number(b.byok_enabled) - Number(a.byok_enabled) || b.requests_7d - a.requests_7d || a.name.localeCompare(b.name),
    );
    return { fallbackOrgs, invalidKeys, rows, fee: feeRevenue(data) };
  }, [data]);

  const open = (row: ByokOrganizationRow) =>
    void navigate({ to: "/organizations", search: { org: row.id, tab: "byok" } });

  return (
    <div className="space-y-6" data-testid="byok-admin-overview">
      <PageHeader
        as="h1"
        title="Bring your own key"
        description="Which organizations route through their own provider keys. Key-served requests are metered but not charged to the wallet; a failed key falls back to platform capacity at list price unless the organization or the platform forbids it."
      />

      {(state.kind === "error" || state.kind === "not-configured") && (
        <Alert variant="destructive">
          <AlertTitle>Could not load BYOK organizations</AlertTitle>
          <AlertDescription className="flex flex-wrap items-center gap-3">
            {state.kind === "error" ? state.message : (state.detail ?? "Service unavailable")}
            <Button variant="outline" size="xs" onClick={reload}>
              Retry
            </Button>
          </AlertDescription>
        </Alert>
      )}

      <div className="grid gap-4 sm:grid-cols-2 xl:grid-cols-4">
        <StatCard
          label="Orgs with BYOK"
          value={data ? `${data.kpis.orgs_enabled} / ${data.kpis.orgs_total}` : "—"}
          hint="Feature flag on"
          icon={<Building2 />}
          tone="primary"
          loading={loading}
        />
        <StatCard
          label="Your-key requests"
          value={data ? nf.format(data.kpis.requests_7d) : "—"}
          hint="Last 7 days · not charged to wallets"
          icon={<KeyRound />}
          loading={loading}
        />
        <StatCard
          label="Fallback charged"
          value={data ? money(data.kpis.fallback_usd) : "—"}
          hint={
            derived
              ? `${derived.fallbackOrgs} org${derived.fallbackOrgs === 1 ? "" : "s"} · ${derived.invalidKeys} invalid key${derived.invalidKeys === 1 ? "" : "s"}`
              : undefined
          }
          icon={<Undo2 />}
          tone={data && !isZero(data.kpis.fallback_usd) ? "warning" : "default"}
          loading={loading}
        />
        <StatCard
          label="Fee revenue"
          value={derived ? derived.fee.value : "—"}
          hint={derived?.fee.hint}
          icon={<ReceiptText />}
          loading={loading}
        />
      </div>

      <div className="overflow-hidden rounded-lg border border-border">
        <Table>
          <TableHeader>
            <TableRow>
              <TableHead>Organization</TableHead>
              <TableHead>BYOK</TableHead>
              <TableHead className="text-right">Keys</TableHead>
              <TableHead>Health</TableHead>
              <TableHead className="text-right">Requests 7d</TableHead>
              <TableHead className="text-right">Internal value</TableHead>
              <TableHead className="text-right">Fee</TableHead>
              <TableHead className="text-right">Fallback charged</TableHead>
            </TableRow>
          </TableHeader>
          <TableBody>
            {loading &&
              Array.from({ length: 3 }, (_, i) => (
                <TableRow key={`s-${i}`}>
                  <TableCell>
                    <Skeleton className="h-4 w-36" />
                  </TableCell>
                  {Array.from({ length: 7 }, (_, j) => (
                    <TableCell key={j}>
                      <Skeleton className="h-4 w-12" />
                    </TableCell>
                  ))}
                </TableRow>
              ))}
            {derived?.rows.map((o) => {
              // An org with the flag off and no keys has nothing to report.
              const idle = !o.byok_enabled && o.keys === 0;
              return (
                <TableRow
                  key={o.id}
                  className="cursor-pointer"
                  onClick={() => open(o)}
                  onKeyDown={(e) => {
                    if (e.key === "Enter" || e.key === " ") {
                      e.preventDefault();
                      open(o);
                    }
                  }}
                  tabIndex={0}
                  aria-label={`Open BYOK settings for ${o.name}`}
                >
                  <TableCell className="font-medium">{o.name}</TableCell>
                  <TableCell>
                    {o.byok_enabled ? (
                      <Badge variant="outline" className="border-success/40 bg-success/10 text-[11px] text-success">
                        On
                      </Badge>
                    ) : (
                      <Badge variant="outline" className="text-[11px] text-muted-foreground">
                        Off
                      </Badge>
                    )}
                  </TableCell>
                  <TableCell className="text-right tabular-nums">{idle ? "—" : o.keys}</TableCell>
                  <TableCell>{idle ? <span className="text-muted-foreground">—</span> : <Health row={o} />}</TableCell>
                  <TableCell className="text-right tabular-nums">{idle ? "—" : nf.format(o.requests_7d)}</TableCell>
                  <TableCell className="text-right tabular-nums">{idle ? "—" : money(o.internal_value_usd)}</TableCell>
                  <TableCell className="text-right tabular-nums">{idle ? "—" : formatFeeBps(o.fee_bps)}</TableCell>
                  <TableCell className="text-right tabular-nums">{idle ? "—" : money(o.fallback_usd)}</TableCell>
                </TableRow>
              );
            })}
            {derived && derived.rows.length === 0 && (
              <TableRow>
                <TableCell colSpan={8} className="p-0">
                  <Empty className="border-0">
                    <EmptyHeader>
                      <EmptyMedia variant="icon">
                        <KeyRound />
                      </EmptyMedia>
                      <EmptyTitle>No organizations</EmptyTitle>
                      <EmptyDescription>
                        Turn on the BYOK feature for an organization from its panel on the Organizations page.
                      </EmptyDescription>
                    </EmptyHeader>
                  </Empty>
                </TableCell>
              </TableRow>
            )}
          </TableBody>
        </Table>
      </div>
      <p className="text-xs text-muted-foreground">
        Platform admins see key metadata and health only — never secrets. Open a row to set that organization&rsquo;s
        fee, fallback and allowed provider kinds.
      </p>
    </div>
  );
}
