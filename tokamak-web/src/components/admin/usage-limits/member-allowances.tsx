import { useMemo, useRef, useState } from "react";
import { History, Plus, RotateCcw, Search } from "lucide-react";
import {
  Button,
  Dialog,
  DialogContent,
  DialogDescription,
  DialogFooter,
  DialogHeader,
  DialogTitle,
  Input,
  Label,
  Textarea,
  toast,
} from "@tokamak/ui";
import type {
  BudgetAdjustment,
  BudgetPeriod,
  BudgetTarget,
  UsageLimitScopedService,
} from "@/services/usage-limits-service";
import { UsageBar } from "./budget-table";
import { canExtend, periodLimitUSD, periodRatio, periodRemainingUSD } from "./budget-math";
import {
  agentSubjectKeys,
  amountNumber,
  formatCount,
  formatCurrency,
  formatInZone,
  formatReset,
  subjectLabel,
  type ScopeLabelMap,
} from "./shared";

// Per-member view of one budget for its administrators: every member of the
// organization with what they have used, what is left, when their window
// opened and when it resets, and the two ways to help someone who ran out —
// extend this window by an amount, or reset it. Both are logged below.

export type WindowAction =
  | { kind: "extend"; windowId: number; subject: string; period: BudgetPeriod }
  | { kind: "reset"; windowId: number; subject: string; period: BudgetPeriod };

type Status = "over" | "near" | "open" | "idle";

type Row = {
  key: string;
  name: string;
  /** An organization agent metered under this per-member budget. */
  agent: boolean;
  period?: BudgetPeriod;
  ratio: number;
  status: Status;
};

const statusLabel: Record<Status, string> = {
  over: "At limit",
  near: "Near limit",
  open: "Open",
  idle: "Not started",
};

const statusTone: Record<Status, string> = {
  over: "bg-destructive/10 text-destructive",
  near: "bg-amber-100 text-amber-900",
  open: "bg-emerald-100 text-emerald-800",
  idle: "bg-muted text-muted-foreground",
};

function rowStatus(policy: UsageLimitPolicy, period: BudgetPeriod | undefined, ratio: number): Status {
  if (!period) return "idle";
  if (policy.limit_usd != null && periodRemainingUSD(policy, period) <= 0) return "over";
  if (ratio >= 1) return "over";
  if (ratio >= 0.8) return "near";
  return "open";
}

export function MemberAllowances({
  policy,
  periods,
  targets,
  labels,
  onAction,
}: {
  policy: UsageLimitPolicy;
  periods: BudgetPeriod[];
  targets: BudgetTarget[];
  labels: ScopeLabelMap;
  onAction: (action: WindowAction) => void;
}) {
  const [query, setQuery] = useState("");
  const [onlyAttention, setOnlyAttention] = useState(false);
  const extendable = canExtend(policy);

  const rows = useMemo<Row[]>(() => {
    const byKey = new Map(periods.map((p) => [p.subject_key, p]));
    const agents = agentSubjectKeys(targets);
    // Every current member, plus anyone who has since left but still holds a
    // window this period.
    const keys = new Set<string>(targets.filter((t) => t.scope_kind === "user").map((t) => `user:${t.id}`));
    for (const p of periods) keys.add(p.subject_key);
    const out: Row[] = [...keys].map((key) => {
      const period = byKey.get(key);
      const ratio = periodRatio(policy, period);
      return { key, name: subjectLabel(key, labels), agent: agents.has(key), period, ratio, status: rowStatus(policy, period, ratio) };
    });
    const weight: Record<Status, number> = { over: 0, near: 1, open: 2, idle: 3 };
    out.sort((a, b) => weight[a.status] - weight[b.status] || b.ratio - a.ratio || a.name.localeCompare(b.name));
    return out;
  }, [periods, targets, labels, policy]);

  const needle = query.trim().toLowerCase();
  const visible = rows.filter(
    (r) =>
      (!needle || r.name.toLowerCase().includes(needle)) &&
      (!onlyAttention || r.status === "over" || r.status === "near"),
  );
  const counts = rows.reduce(
    (acc, r) => ({ ...acc, [r.status]: acc[r.status] + 1 }),
    { over: 0, near: 0, open: 0, idle: 0 } as Record<Status, number>,
  );
  const usd = policy.limit_usd != null;
  const fixed = (policy.window_kind ?? "fixed") === "fixed";

  return (
    <section className="rounded-lg border" data-testid="budget-allowances">
      <div className="flex flex-wrap items-start justify-between gap-3 border-b px-4 py-3">
        <div>
          <h2 className="font-semibold">Member allowances</h2>
          <p className="mt-0.5 text-sm text-muted-foreground">
            Each member, and each agent that spends under this budget, has their own allowance.{" "}
            {fixed
              ? "A member's window opens on their first request and lasts the full period."
              : "Every member's period follows the budget's calendar."}{" "}
            {counts.over} at limit · {counts.near} near · {counts.open} open · {counts.idle} not started
          </p>
        </div>
        <div className="flex flex-wrap items-center gap-2">
          <div className="relative">
            <Search className="pointer-events-none absolute left-2 top-1/2 size-4 -translate-y-1/2 text-muted-foreground" aria-hidden="true" />
            <Input
              aria-label="Search members"
              placeholder="Search members"
              className="h-8 w-48 pl-8"
              value={query}
              onChange={(e) => setQuery(e.target.value)}
            />
          </div>
          <label className="flex items-center gap-1.5 text-sm">
            <input type="checkbox" checked={onlyAttention} onChange={(e) => setOnlyAttention(e.target.checked)} />
            Near or at limit only
          </label>
        </div>
      </div>
      <div className="overflow-x-auto">
        <table className="w-full text-sm">
          <thead className="text-left text-xs uppercase text-muted-foreground">
            <tr>
              <th className="px-4 py-2 font-medium">Member</th>
              <th className="px-4 py-2 font-medium">Usage</th>
              <th className="px-4 py-2 text-right font-medium">Used</th>
              <th className="px-4 py-2 text-right font-medium">Limit</th>
              <th className="px-4 py-2 text-right font-medium">Remaining</th>
              <th className="px-4 py-2 font-medium">Window</th>
              <th className="px-4 py-2 font-medium">Status</th>
              <th className="px-4 py-2 text-right font-medium">Actions</th>
            </tr>
          </thead>
          <tbody>
            {visible.length === 0 && (
              <tr>
                <td colSpan={8} className="px-4 py-6 text-center text-muted-foreground">
                  {rows.length === 0 ? "This organization has no members yet." : "No member matches."}
                </td>
              </tr>
            )}
            {visible.map((row) => {
              const p = row.period;
              const extra = amountNumber(p?.extra_usd);
              return (
                <tr key={row.key} className="border-t" data-testid={`allowance-${row.key}`}>
                  <td className="whitespace-nowrap px-4 py-2">
                    {row.name}
                    {row.agent && (
                      <span className="ml-2 rounded-full bg-muted px-2 py-0.5 text-xs text-muted-foreground" title="An organization agent, metered under this per-member budget">
                        Agent
                      </span>
                    )}
                  </td>
                  <td className="px-4 py-2">
                    <UsageBar ratio={row.ratio} showOver={false} />
                  </td>
                  <td className="px-4 py-2 text-right tabular-nums">
                    {usd ? formatCurrency(p?.used.cost_usd ?? 0, 2) : `${formatCount(p?.used.requests ?? 0)} req`}
                    {p && amountNumber(p.reserved.cost_usd) > 0 && (
                      <span className="block text-xs text-muted-foreground">+{formatCurrency(p.reserved.cost_usd, 2)} in flight</span>
                    )}
                  </td>
                  <td className="px-4 py-2 text-right tabular-nums">
                    {usd ? formatCurrency(periodLimitUSD(policy, p), 2) : policy.limit_requests != null ? `${formatCount(policy.limit_requests)} req` : "—"}
                    {extra > 0 && <span className="block text-xs text-emerald-700">incl. +{formatCurrency(extra, 2)} extended</span>}
                  </td>
                  <td className="px-4 py-2 text-right tabular-nums">
                    {usd ? formatCurrency(periodRemainingUSD(policy, p), 2) : "—"}
                  </td>
                  <td className="whitespace-nowrap px-4 py-2 text-xs">
                    {p ? (
                      <>
                        <span className="block">Opened {formatInZone(p.period_start, policy.time_zone)}</span>
                        <span className="block text-muted-foreground">Resets {formatInZone(p.period_end, policy.time_zone)}</span>
                      </>
                    ) : (
                      <span className="text-muted-foreground">{fixed ? "Opens on first request" : "No spend this period"}</span>
                    )}
                  </td>
                  <td className="px-4 py-2">
                    <span className={`whitespace-nowrap rounded-full px-2 py-0.5 text-xs ${statusTone[row.status]}`}>{statusLabel[row.status]}</span>
                  </td>
                  <td className="px-4 py-2 text-right">
                    {p ? (
                      <div className="inline-flex gap-1">
                        {extendable && (
                          <Button
                            type="button"
                            size="sm"
                            variant="outline"
                            onClick={() => onAction({ kind: "extend", windowId: p.window_id, subject: row.name, period: p })}
                          >
                            <Plus aria-hidden="true" /> Extend
                          </Button>
                        )}
                        <Button
                          type="button"
                          size="sm"
                          variant="ghost"
                          onClick={() => onAction({ kind: "reset", windowId: p.window_id, subject: row.name, period: p })}
                        >
                          <RotateCcw aria-hidden="true" /> Reset
                        </Button>
                      </div>
                    ) : (
                      <span className="text-xs text-muted-foreground">Full allowance</span>
                    )}
                  </td>
                </tr>
              );
            })}
          </tbody>
        </table>
      </div>
      {!extendable && usd && (
        <p className="border-t px-4 py-2 text-xs text-muted-foreground">
          A rolling budget counts a range of days, so a single window cannot be extended. Reset clears the member's whole range.
        </p>
      )}
    </section>
  );
}

const PRESETS = ["25", "50", "100"];

/** Confirms an extend or reset of one window, with an optional note. */
export function WindowActionDialog({
  action,
  policy,
  service,
  onClose,
  onDone,
}: {
  action: WindowAction | null;
  policy: UsageLimitPolicy;
  service: UsageLimitScopedService;
  onClose: () => void;
  onDone: () => void;
}) {
  const [amount, setAmount] = useState("50");
  const [note, setNote] = useState("");
  const [pending, setPending] = useState(false);
  const [error, setError] = useState<string | null>(null);
  const pendingRef = useRef(false);
  const extend = action?.kind === "extend";
  const parsed = Number(amount);
  const amountValid = /^\d+(\.\d{1,6})?$/.test(amount.trim()) && parsed > 0;
  const currentLimit = action ? periodLimitUSD(policy, action.period) : 0;

  function close() {
    if (pendingRef.current) return;
    setError(null);
    setNote("");
    setAmount("50");
    onClose();
  }

  async function confirm() {
    if (!action || pendingRef.current) return;
    if (extend && !amountValid) {
      setError("Enter an amount in USD greater than zero.");
      return;
    }
    pendingRef.current = true;
    setPending(true);
    setError(null);
    try {
      const trimmed = note.trim() || undefined;
      if (action.kind === "extend") {
        if (!service.extendWindow) throw new Error("Extending is not available here.");
        await service.extendWindow(action.windowId, amount.trim(), trimmed);
        toast.success(`Added ${formatCurrency(parsed, 2)} to ${action.subject}'s window`);
      } else {
        await service.resetWindow(action.windowId, trimmed);
        toast.success(`${action.subject}'s window was reset`);
      }
      pendingRef.current = false;
      setPending(false);
      setNote("");
      setAmount("50");
      onDone();
    } catch (e) {
      setError(e instanceof Error ? e.message : "Change failed. Try again.");
      pendingRef.current = false;
      setPending(false);
    }
  }

  return (
    <Dialog open={action !== null} onOpenChange={(open) => !open && close()}>
      <DialogContent>
        <DialogHeader>
          <DialogTitle>{extend ? `Extend ${action?.subject}'s window` : `Reset ${action?.subject}'s window`}</DialogTitle>
          <DialogDescription>
            {extend
              ? `Adds to this window only. When it resets ${formatInZone(action?.period.period_end, policy.time_zone)}, the next window starts from the budget's ${formatCurrency(policy.limit_usd, 2)} again.`
              : "Ends the current window now and releases its in-flight reservations. The next request opens a fresh, full allowance."}{" "}
            A budget caps spend; this never adds credit or changes charges.
          </DialogDescription>
        </DialogHeader>
        <div className="space-y-4">
          {extend && (
            <div className="space-y-2">
              <Label htmlFor="extend-amount">Amount (USD)</Label>
              <div className="flex flex-wrap items-center gap-2">
                {PRESETS.map((p) => (
                  <Button key={p} type="button" size="sm" variant={amount === p ? "default" : "outline"} onClick={() => setAmount(p)}>
                    +${p}
                  </Button>
                ))}
                <Input
                  id="extend-amount"
                  inputMode="decimal"
                  className="h-8 w-28"
                  value={amount}
                  onChange={(e) => setAmount(e.target.value)}
                  aria-invalid={!amountValid}
                />
              </div>
              {action && (
                <p className="text-sm text-muted-foreground" data-testid="extend-preview">
                  Limit this window: {formatCurrency(currentLimit, 2)} → {formatCurrency(currentLimit + (amountValid ? parsed : 0), 2)} · used{" "}
                  {formatCurrency(action.period.used.cost_usd, 2)}
                </p>
              )}
            </div>
          )}
          <div className="space-y-2">
            <Label htmlFor="adjust-note">Note (optional)</Label>
            <Textarea
              id="adjust-note"
              maxLength={500}
              rows={2}
              placeholder="Why — shown in the adjustment log"
              value={note}
              onChange={(e) => setNote(e.target.value)}
            />
          </div>
          {error && (
            <p role="alert" className="text-sm text-destructive">
              {error}
            </p>
          )}
        </div>
        <DialogFooter>
          <Button variant="outline" disabled={pending} onClick={close}>
            Cancel
          </Button>
          <Button disabled={pending || (extend && !amountValid)} onClick={() => void confirm()}>
            {pending ? "Saving…" : extend ? "Extend window" : "Reset window"}
          </Button>
        </DialogFooter>
      </DialogContent>
    </Dialog>
  );
}

/** Newest-first log of extends and resets on one budget. */
export function AdjustmentLog({
  adjustments,
  labels,
}: {
  adjustments: BudgetAdjustment[];
  labels: ScopeLabelMap;
}) {
  return (
    <section className="rounded-lg border p-4 text-sm" data-testid="budget-adjustments">
      <h2 className="mb-1 flex items-center gap-1.5 font-semibold">
        <History className="size-4" aria-hidden="true" /> Adjustments
      </h2>
      {adjustments.length === 0 ? (
        <p className="text-muted-foreground">No window has been extended or reset.</p>
      ) : (
        <ul className="space-y-3">
          {adjustments.map((a) => (
            <li key={a.id} className="border-t pt-3 first:border-t-0 first:pt-0">
              <p>
                {a.kind === "extend" ? (
                  <>
                    <span className="font-medium text-emerald-700">+{formatCurrency(a.amount_usd, 2)}</span> for{" "}
                  </>
                ) : (
                  <span className="font-medium">Reset · </span>
                )}
                {subjectLabel(a.subject_key, labels) === "shared" ? "the shared allowance" : subjectLabel(a.subject_key, labels)}
              </p>
              <p className="text-xs text-muted-foreground">
                {a.actor_name ? `by ${a.actor_name} · ` : ""}
                {formatReset(a.created_at)}
              </p>
              {a.note && <p className="mt-0.5 text-xs italic">“{a.note}”</p>}
            </li>
          ))}
        </ul>
      )}
    </section>
  );
}
