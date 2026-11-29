import { useState } from "react";
import { Link } from "@tanstack/react-router";
import { CreditCard, Landmark, RefreshCw, ShieldAlert, Wallet } from "lucide-react";
import {
  Button,
  PageHeader,
  Select,
  SelectContent,
  SelectItem,
  SelectTrigger,
  SelectValue,
  StatCard,
  Table,
  TableBody,
  TableCell,
  TableHead,
  TableHeader,
  TableRow,
} from "@tokamak/ui";
import { billingAdminService, type StateCount } from "@/services/billing-admin-service";
import { Gate, StateBadge, minor, money, useBillingResource, when } from "./shared";

// The book at a glance. Totals are all-time; the daily series is bounded by
// the day picker. Every figure is billing's own aggregate, relayed by core.

const DAY_OPTIONS = [7, 14, 30, 90] as const;

export function BillingOverview() {
  const [days, setDays] = useState<number>(30);
  const [state, reload] = useBillingResource(() => billingAdminService.report(days), [days]);

  return (
    <div className="space-y-6">
      <PageHeader
        title="Billing"
        description="Wallets, deposits and the queues that move money, across every organization."
        actions={
          <div className="flex items-center gap-2">
            <Select value={String(days)} onValueChange={(v) => setDays(Number(v))}>
              <SelectTrigger className="w-[150px]" aria-label="Daily series range">
                <SelectValue />
              </SelectTrigger>
              <SelectContent>
                {DAY_OPTIONS.map((d) => (
                  <SelectItem key={d} value={String(d)}>
                    Last {d} days
                  </SelectItem>
                ))}
              </SelectContent>
            </Select>
            <Button variant="outline" onClick={reload}>
              <RefreshCw className="w-4 h-4 mr-2" />
              Refresh
            </Button>
          </div>
        }
      />

      <Gate state={state} what="the billing report" onRetry={reload} />

      {state.kind === "ready" ? (
        <>
          <div className="grid gap-4 sm:grid-cols-2 lg:grid-cols-4">
            <StatCard label="Wallets" value={state.data.wallets.total} hint="live, not tombstoned" icon={<Wallet className="h-4 w-4" />} />
            <StatCard
              label="Frozen"
              value={state.data.wallets.frozen}
              hint="active freeze holds"
              tone={state.data.wallets.frozen > 0 ? "destructive" : "default"}
              icon={<ShieldAlert className="h-4 w-4" />}
            />
            <StatCard label="Auto top-up on" value={state.data.wallets.auto_topup_enabled} hint="wallets with a policy" icon={<CreditCard className="h-4 w-4" />} />
            <StatCard
              label="Active fee schedules"
              value={state.data.active_fee_schedules}
              hint={state.data.active_fee_schedules === 0 ? "no schedule covers purchases" : "covering purchases now"}
              tone={state.data.active_fee_schedules === 0 ? "destructive" : "success"}
              icon={<Landmark className="h-4 w-4" />}
            />
          </div>

          <section className="space-y-2">
            <div className="flex items-baseline justify-between">
              <h2 className="text-sm font-semibold uppercase tracking-wide text-muted-foreground">Wallets by activation state</h2>
              <Link to="/billing/wallets" className="text-sm text-primary hover:underline">
                All wallets
              </Link>
            </div>
            <div className="rounded-lg border overflow-x-auto">
              <Table>
                <TableHeader>
                  <TableRow>
                    <TableHead>State</TableHead>
                    <TableHead className="text-right">Wallets</TableHead>
                    <TableHead className="text-right">Ledger balance</TableHead>
                    <TableHead className="text-right">Reserved</TableHead>
                    <TableHead className="text-right">Outstanding debt</TableHead>
                    <TableHead className="text-right">Purchased</TableHead>
                    <TableHead className="text-right">Settled spend</TableHead>
                  </TableRow>
                </TableHeader>
                <TableBody>
                  {state.data.wallets.by_activation_state.length === 0 ? (
                    <TableRow>
                      <TableCell colSpan={7} className="text-center text-muted-foreground">
                        No wallets yet.
                      </TableCell>
                    </TableRow>
                  ) : (
                    state.data.wallets.by_activation_state.map((row) => (
                      <TableRow key={row.activation_state}>
                        <TableCell>
                          <StateBadge state={row.activation_state} />
                        </TableCell>
                        <TableCell className="text-right tabular-nums">{row.count}</TableCell>
                        <TableCell className="text-right tabular-nums">{money(row.ledger_balance)}</TableCell>
                        <TableCell className="text-right tabular-nums">{money(row.reserved_authorizations)}</TableCell>
                        <TableCell className="text-right tabular-nums">{money(row.outstanding_debt)}</TableCell>
                        <TableCell className="text-right tabular-nums">{money(row.purchased_principal)}</TableCell>
                        <TableCell className="text-right tabular-nums">{money(row.lifetime_settled_spend)}</TableCell>
                      </TableRow>
                    ))
                  )}
                </TableBody>
              </Table>
            </div>
          </section>

          <div className="grid gap-6 lg:grid-cols-2">
            <section className="space-y-2">
              <div className="flex items-baseline justify-between">
                <h2 className="text-sm font-semibold uppercase tracking-wide text-muted-foreground">Deposits by payment status</h2>
                <Link to="/billing/deposits" className="text-sm text-primary hover:underline">
                  Open deposits
                </Link>
              </div>
              <div className="rounded-lg border overflow-x-auto">
                <Table>
                  <TableHeader>
                    <TableRow>
                      <TableHead>Status</TableHead>
                      <TableHead className="text-right">Count</TableHead>
                      <TableHead className="text-right">Gross charged</TableHead>
                      <TableHead className="text-right">Fees</TableHead>
                      <TableHead className="text-right">Credited</TableHead>
                    </TableRow>
                  </TableHeader>
                  <TableBody>
                    {state.data.deposits.by_payment_status.length === 0 ? (
                      <TableRow>
                        <TableCell colSpan={5} className="text-center text-muted-foreground">
                          No deposits yet.
                        </TableCell>
                      </TableRow>
                    ) : (
                      state.data.deposits.by_payment_status.map((row) => (
                        <TableRow key={row.payment_status}>
                          <TableCell>
                            <StateBadge state={row.payment_status} />
                          </TableCell>
                          <TableCell className="text-right tabular-nums">{row.count}</TableCell>
                          <TableCell className="text-right tabular-nums">{minor(row.gross_minor)}</TableCell>
                          <TableCell className="text-right tabular-nums">{minor(row.fee_minor)}</TableCell>
                          <TableCell className="text-right tabular-nums">{money(row.credited_principal)}</TableCell>
                        </TableRow>
                      ))
                    )}
                  </TableBody>
                </Table>
              </div>
            </section>

            <section className="space-y-2">
              <h2 className="text-sm font-semibold uppercase tracking-wide text-muted-foreground">
                Credited per day <span className="normal-case font-normal">· since {when(state.data.since).split(",")[0]}</span>
              </h2>
              <div className="rounded-lg border overflow-x-auto">
                <Table>
                  <TableHeader>
                    <TableRow>
                      <TableHead>Day</TableHead>
                      <TableHead className="text-right">Deposits</TableHead>
                      <TableHead className="text-right">Credited</TableHead>
                      <TableHead className="text-right">Fees</TableHead>
                    </TableRow>
                  </TableHeader>
                  <TableBody>
                    {state.data.deposits.credited_daily.length === 0 ? (
                      <TableRow>
                        <TableCell colSpan={4} className="text-center text-muted-foreground">
                          Nothing credited in this window.
                        </TableCell>
                      </TableRow>
                    ) : (
                      [...state.data.deposits.credited_daily].reverse().map((row) => (
                        <TableRow key={row.day}>
                          <TableCell className="tabular-nums">{new Date(row.day).toLocaleDateString()}</TableCell>
                          <TableCell className="text-right tabular-nums">{row.count}</TableCell>
                          <TableCell className="text-right tabular-nums">{money(row.credited_principal)}</TableCell>
                          <TableCell className="text-right tabular-nums">{minor(row.fee_minor)}</TableCell>
                        </TableRow>
                      ))
                    )}
                  </TableBody>
                </Table>
              </div>
            </section>
          </div>

          <div className="grid gap-6 lg:grid-cols-3">
            <QueueCard title="Payment events" to="/billing/payment-events" rows={state.data.inbox_by_state} />
            <QueueCard title="Refund orders" to="/billing/refunds" rows={state.data.refunds_by_state} showAmount />
            <QueueCard title="Disputes" to="/billing/refunds" rows={state.data.disputes_by_state} showAmount />
          </div>

          <p className="text-xs text-muted-foreground">As of {when(state.data.as_of)}. Amounts are billing&apos;s own ledger figures.</p>
        </>
      ) : null}
    </div>
  );
}

function QueueCard({ title, to, rows, showAmount }: { title: string; to: string; rows: StateCount[]; showAmount?: boolean }) {
  return (
    <section className="space-y-2">
      <div className="flex items-baseline justify-between">
        <h2 className="text-sm font-semibold uppercase tracking-wide text-muted-foreground">{title}</h2>
        <Link to={to} className="text-sm text-primary hover:underline">
          Open
        </Link>
      </div>
      <div className="rounded-lg border overflow-x-auto">
        <Table>
          <TableHeader>
            <TableRow>
              <TableHead>State</TableHead>
              <TableHead className="text-right">Count</TableHead>
              {showAmount ? <TableHead className="text-right">Amount</TableHead> : null}
            </TableRow>
          </TableHeader>
          <TableBody>
            {rows.length === 0 ? (
              <TableRow>
                <TableCell colSpan={showAmount ? 3 : 2} className="text-center text-muted-foreground">
                  Empty.
                </TableCell>
              </TableRow>
            ) : (
              rows.map((r) => (
                <TableRow key={r.state}>
                  <TableCell>
                    <StateBadge state={r.state} />
                  </TableCell>
                  <TableCell className="text-right tabular-nums">{r.count}</TableCell>
                  {showAmount ? <TableCell className="text-right tabular-nums">{r.amount ? money(r.amount) : "—"}</TableCell> : null}
                </TableRow>
              ))
            )}
          </TableBody>
        </Table>
      </div>
    </section>
  );
}
