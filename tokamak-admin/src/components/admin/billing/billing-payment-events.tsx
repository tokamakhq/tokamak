import { useState } from "react";
import { RefreshCw } from "lucide-react";
import {
  Button,
  PageHeader,
  Select,
  SelectContent,
  SelectItem,
  SelectTrigger,
  SelectValue,
  Table,
  TableBody,
  TableCell,
  TableHead,
  TableHeader,
  TableRow,
  toast,
} from "@tokamak/ui";
import { billingAdminService, type InboxEvent } from "@/services/billing-admin-service";
import { age, CapNotice, Gate, ReasonDialog, StateBadge, useBillingResource, when } from "./shared";

// The provider event inbox: what a payment provider told us and whether it
// was applied.
// An event stuck here is a payment notification nobody applied, which is the
// signal the billing reference calls out first. Replay re-runs it.

const STATES = ["", "pending", "claimed", "processed", "failed", "dead"];

export function BillingPaymentEvents() {
  const [stateFilter, setStateFilter] = useState("");
  const [minAge, setMinAge] = useState(0);
  const [state, reload] = useBillingResource(
    () => billingAdminService.inbox({ state: stateFilter || undefined, min_age_seconds: minAge || undefined, limit: 200 }),
    [stateFilter, minAge],
  );
  const [replaying, setReplaying] = useState<InboxEvent | null>(null);

  return (
    <div className="space-y-6">
      <PageHeader
        title="Payment events"
        description="Payment provider webhook events as billing received them, keyed by provider. A stuck event is a payment nobody applied; replay re-runs it."
        actions={
          <div className="flex items-center gap-2">
            <Select value={stateFilter || "__all__"} onValueChange={(v) => setStateFilter(v === "__all__" ? "" : v)}>
              <SelectTrigger className="w-[150px]" aria-label="Event state">
                <SelectValue />
              </SelectTrigger>
              <SelectContent>
                {STATES.map((s) => (
                  <SelectItem key={s || "all"} value={s || "__all__"}>
                    {s ? s : "Any state"}
                  </SelectItem>
                ))}
              </SelectContent>
            </Select>
            <Select value={String(minAge)} onValueChange={(v) => setMinAge(Number(v))}>
              <SelectTrigger className="w-[190px]" aria-label="Minimum age">
                <SelectValue />
              </SelectTrigger>
              <SelectContent>
                <SelectItem value="0">Any age</SelectItem>
                <SelectItem value="300">Older than 5 minutes</SelectItem>
                <SelectItem value="3600">Older than 1 hour</SelectItem>
                <SelectItem value="86400">Older than 1 day</SelectItem>
              </SelectContent>
            </Select>
            <Button variant="outline" onClick={reload}>
              <RefreshCw className="w-4 h-4 mr-2" />
              Refresh
            </Button>
          </div>
        }
      />

      <Gate state={state} what="payment events" onRetry={reload} />

      {state.kind === "ready" ? (
        <>
          <p className="text-sm text-muted-foreground">
            {state.data.count} event{state.data.count === 1 ? "" : "s"} · as of {when(state.data.as_of)}
          </p>
          <div className="rounded-lg border overflow-x-auto">
            <CapNotice count={state.data.count} cap={200} />
            <Table>
              <TableHeader>
                <TableRow>
                  <TableHead>Event</TableHead>
                  <TableHead>Type</TableHead>
                  <TableHead>State</TableHead>
                  <TableHead>Deposit</TableHead>
                  <TableHead>Received</TableHead>
                  <TableHead>Attempts</TableHead>
                  <TableHead>Last error</TableHead>
                  <TableHead className="text-right">Action</TableHead>
                </TableRow>
              </TableHeader>
              <TableBody>
                {state.data.events.length === 0 ? (
                  <TableRow>
                    <TableCell colSpan={8} className="text-center text-muted-foreground">
                      No events match.
                    </TableCell>
                  </TableRow>
                ) : (
                  state.data.events.map((e) => (
                    <TableRow key={e.provider_event_id}>
                      <TableCell className="font-mono text-xs">
                        {e.provider_event_id}
                        {e.provider ? <span className="ml-2 rounded bg-muted px-1 text-muted-foreground">{e.provider}</span> : null}
                        {!e.livemode ? <span className="ml-2 text-muted-foreground">test</span> : null}
                      </TableCell>
                      <TableCell className="font-mono text-xs">{e.event_type}</TableCell>
                      <TableCell>
                        <StateBadge state={e.state} />
                        {e.replayed_at ? <div className="text-xs text-muted-foreground">replayed {when(e.replayed_at)}</div> : null}
                      </TableCell>
                      <TableCell className="font-mono text-xs">{e.deposit_id || "—"}</TableCell>
                      <TableCell className="text-sm text-muted-foreground">
                        {when(e.received_at)} <span className="tabular-nums">({age(e.age_seconds)})</span>
                      </TableCell>
                      <TableCell className="tabular-nums">{e.attempts}</TableCell>
                      <TableCell className="max-w-[260px] truncate text-xs text-muted-foreground" title={e.last_error}>
                        {e.last_error || "—"}
                      </TableCell>
                      <TableCell className="text-right">
                        <Button size="sm" variant="outline" onClick={() => setReplaying(e)}>
                          Replay
                        </Button>
                      </TableCell>
                    </TableRow>
                  ))
                )}
              </TableBody>
            </Table>
          </div>
        </>
      ) : null}

      <ReasonDialog
        open={!!replaying}
        onOpenChange={(o) => !o && setReplaying(null)}
        title="Replay this event"
        description={
          replaying ? (
            <>
              Re-runs <span className="font-mono">{replaying.event_type}</span> against the ledger. Replay is idempotent: an event already
              applied is recognised and credits nothing twice.
            </>
          ) : null
        }
        confirmLabel="Replay"
        onConfirm={async (reason) => {
          if (!replaying) return;
          await billingAdminService.replayEvent(replaying.provider_event_id, { reason });
          toast.success("Event replayed");
          reload();
        }}
      />
    </div>
  );
}
