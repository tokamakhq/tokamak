import { useCallback, useEffect, useState, type ReactNode } from "react";
import { AlertTriangle, Loader2, RefreshCw } from "lucide-react";
import {
  Badge,
  Button,
  Dialog,
  DialogContent,
  DialogDescription,
  DialogFooter,
  DialogHeader,
  DialogTitle,
  Label,
  Textarea,
} from "@tokamak/ui";
import { ApiError } from "@/lib/api-client";

// Shared pieces for the Billing section: money and age formatting, the
// "not configured" panel, a loader hook, and the reason dialog every
// operator action goes through.

/**
 * reconcileCandidateFor names the provider object an operator's reconcile is
 * anchored on. The RECORDED anchor decides: a deposit with a checkout session
 * is session-anchored even when a payment intent id was stamped beside it
 * (Stripe checkout records both); a deposit with only an intent is
 * intent-anchored; a deposit with neither falls back to its kind so the dialog
 * opens on the field the operator will have to fill in.
 */
export function reconcileCandidateFor(d: {
  deposit_kind: string;
  provider?: string;
  checkout_session_id?: string;
  payment_intent_id?: string;
}): { kind: "session" | "intent"; id: string } {
  if (d.checkout_session_id) return { kind: "session", id: d.checkout_session_id };
  if (d.payment_intent_id) return { kind: "intent", id: d.payment_intent_id };
  // Nothing recorded: a "checkout" deposit is session-anchored only at a
  // provider that has sessions. Stripe does; Airwallex (and any provider that
  // mints no server-side session) anchors a checkout on its payment intent, so
  // the dialog opens on the field the operator can actually fill in.
  const provider = (d.provider ?? "stripe").toLowerCase();
  const sessionProvider = provider === "stripe";
  return { kind: d.deposit_kind === "checkout" && sessionProvider ? "session" : "intent", id: "" };
}

/** The ISO 4217 code Intl accepts, or USD when the row carries none — Intl throws on "". */
function currencyCode(currency: string | undefined | null): string {
  return currency && /^[A-Za-z]{3}$/.test(currency) ? currency.toUpperCase() : "USD";
}

/** Format a ledger decimal string ("20.000000000000") as currency. */
export function money(raw: string | number | undefined | null, currency: string | undefined | null = "USD"): string {
  if (raw === undefined || raw === null || raw === "") return "—";
  const n = typeof raw === "number" ? raw : Number(raw);
  if (!Number.isFinite(n)) return String(raw);
  return new Intl.NumberFormat(undefined, {
    style: "currency",
    currency: currencyCode(currency),
    maximumFractionDigits: 2,
  }).format(n);
}

/**
 * The list endpoints answer at most `cap` rows and say nothing about the rest,
 * so a full page is named as such rather than read as the whole population.
 */
export function CapNotice({ count, cap }: { count: number; cap: number }) {
  if (count < cap) return null;
  return (
    <p className="text-xs text-amber-700 dark:text-amber-400">
      Showing the first {cap} rows — the list is capped. Narrow the filters to see the rest.
    </p>
  );
}

/** Format minor units (cents) as currency. */
export function minor(units: number | undefined | null, currency: string | undefined | null = "USD", scale = 2): string {
  if (units === undefined || units === null) return "—";
  return money(units / Math.pow(10, scale), currency);
}

/** "3m", "4h", "2d" from seconds. */
export function age(seconds: number | undefined | null): string {
  if (seconds === undefined || seconds === null) return "—";
  if (seconds < 60) return `${Math.round(seconds)}s`;
  if (seconds < 3600) return `${Math.round(seconds / 60)}m`;
  if (seconds < 86400) return `${Math.round(seconds / 3600)}h`;
  return `${Math.round(seconds / 86400)}d`;
}

export function when(iso: string | undefined | null): string {
  if (!iso) return "—";
  const d = new Date(iso);
  return Number.isNaN(d.getTime()) ? iso : d.toLocaleString();
}

/** The status-style badge: colour by what the state means, not by its name. */
export function StateBadge({ state }: { state: string }) {
  const s = (state || "").toUpperCase();
  let cls = "border-border text-muted-foreground";
  if (["ENFORCED", "SUCCEEDED", "CREDITED", "PROCESSED", "SETTLED", "RESOLVED", "CLOSED", "WON"].includes(s)) {
    cls = "border-success/40 bg-success/10 text-success";
  } else if (["SHADOW", "ENFORCING", "PENDING", "REQUESTED", "CREATED", "CHECKOUT_CREATED", "PROCESSING", "CLAIMED", "IN_FLIGHT", "OPEN", "NEEDS_RESPONSE", "UNDER_REVIEW"].includes(s)) {
    cls = "border-warning/40 bg-warning/10 text-warning";
  } else if (["PAUSED_CLOSED", "FAILED", "CANCELLED", "PARKED", "STUCK", "LOST", "DEAD", "ERROR"].includes(s)) {
    cls = "border-destructive/40 bg-destructive/10 text-destructive";
  }
  return (
    <Badge variant="outline" className={`font-mono text-[11px] tracking-wide ${cls}`}>
      {s || "—"}
    </Badge>
  );
}

/** Rendered when core answers 503: the relay exists but the ops token is unset. */
export function NotConfigured({ detail }: { detail?: string }) {
  return (
    <div className="rounded-lg border border-warning/40 bg-warning/10 p-6">
      <div className="flex items-start gap-3">
        <AlertTriangle className="mt-0.5 h-5 w-5 text-warning" />
        <div className="space-y-2">
          <h3 className="text-base font-semibold">Billing operator surface is not configured</h3>
          <p className="text-sm text-muted-foreground max-w-prose">
            Core reaches billing&apos;s operator routes with its own credential. Set{" "}
            <code className="font-mono text-xs">TOKAMAK_BILLING_URL</code> and{" "}
            <code className="font-mono text-xs">TOKAMAK_BILLING_OPS_TOKEN</code> on core; the token must be one of
            billing&apos;s <code className="font-mono text-xs">TOKAMAK_BILLING_OPS_TOKENS</code>. Until then every page in
            this section shows this notice rather than a broken table.
          </p>
          {detail ? <p className="text-xs text-muted-foreground font-mono">{detail}</p> : null}
        </div>
      </div>
    </div>
  );
}

export type LoadState<T> =
  | { kind: "loading" }
  | { kind: "not-configured"; detail?: string }
  | { kind: "error"; message: string }
  | { kind: "ready"; data: T };

/**
 * Load one resource with the three outcomes this section distinguishes.
 * The state is keyed by the request it answers, so a changed filter or a
 * reload reads as "loading" until its own answer lands — no setState inside
 * the effect, and a stale answer can never be shown for a newer request.
 */
export function useBillingResource<T>(load: () => Promise<T>, deps: unknown[] = []): [LoadState<T>, () => void] {
  const [tick, setTick] = useState(0);
  const key = JSON.stringify([tick, ...deps]);
  const [answer, setAnswer] = useState<{ key: string; state: LoadState<T> } | null>(null);
  const reload = useCallback(() => setTick((t) => t + 1), []);
  useEffect(() => {
    let cancelled = false;
    load()
      .then((data) => {
        if (!cancelled) setAnswer({ key, state: { kind: "ready", data } });
      })
      .catch((err: unknown) => {
        if (cancelled) return;
        if (err instanceof ApiError && err.status === 503) {
          setAnswer({ key, state: { kind: "not-configured", detail: err.message } });
          return;
        }
        setAnswer({ key, state: { kind: "error", message: err instanceof Error ? err.message : "Request failed" } });
      });
    return () => {
      cancelled = true;
    };
    // The key already encodes every dependency; `load` is a fresh closure over the same deps.
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [key]);
  const state: LoadState<T> = answer && answer.key === key ? answer.state : { kind: "loading" };
  return [state, reload];
}

export function Loading({ what }: { what: string }) {
  return (
    <div className="flex items-center justify-center min-h-[240px]">
      <div className="text-center">
        <Loader2 className="w-8 h-8 animate-spin mx-auto mb-4 text-primary" />
        <p className="text-sm text-muted-foreground">Loading {what}…</p>
      </div>
    </div>
  );
}

export function LoadError({ message, onRetry }: { message: string; onRetry: () => void }) {
  return (
    <div className="rounded-lg border border-destructive/50 bg-destructive/10 p-6">
      <h3 className="text-lg font-semibold text-destructive mb-2">Could not load</h3>
      <p className="text-sm text-muted-foreground">{message}</p>
      <Button onClick={onRetry} variant="outline" className="mt-4">
        <RefreshCw className="w-4 h-4 mr-2" />
        Retry
      </Button>
    </div>
  );
}

/** Renders the three non-ready states; returns null when ready so the caller draws the data. */
export function Gate<T>({ state, what, onRetry }: { state: LoadState<T>; what: string; onRetry: () => void }) {
  if (state.kind === "loading") return <Loading what={what} />;
  if (state.kind === "not-configured") return <NotConfigured detail={state.detail} />;
  if (state.kind === "error") return <LoadError message={state.message} onRetry={onRetry} />;
  return null;
}

/**
 * ReasonDialog is the one door every operator action goes through. Billing
 * records why each action was taken and core refuses a mutation without a
 * reason, so the field is required here too; the administrator's identity is
 * added by core and is never typed.
 */
export function ReasonDialog(props: {
  open: boolean;
  onOpenChange: (open: boolean) => void;
  title: string;
  description?: ReactNode;
  confirmLabel: string;
  destructive?: boolean;
  children?: ReactNode;
  onConfirm: (reason: string) => Promise<void>;
}) {
  const { open, onOpenChange, title, description } = props;
  return (
    <Dialog open={open} onOpenChange={onOpenChange}>
      <DialogContent className="max-w-lg">
        <DialogHeader>
          <DialogTitle>{title}</DialogTitle>
          {description ? <DialogDescription>{description}</DialogDescription> : null}
        </DialogHeader>
        {/* Mounted only while open, so every opening starts with an empty reason
            and no stale error — without an effect to reset them. */}
        {open ? <ReasonForm {...props} /> : null}
      </DialogContent>
    </Dialog>
  );
}

function ReasonForm({
  onOpenChange,
  confirmLabel,
  destructive,
  children,
  onConfirm,
}: {
  onOpenChange: (open: boolean) => void;
  confirmLabel: string;
  destructive?: boolean;
  children?: ReactNode;
  onConfirm: (reason: string) => Promise<void>;
}) {
  const [reason, setReason] = useState("");
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState<string | null>(null);

  async function confirm() {
    if (!reason.trim()) {
      setError("A reason is required. It is recorded beside the action.");
      return;
    }
    setBusy(true);
    setError(null);
    try {
      await onConfirm(reason.trim());
      onOpenChange(false);
    } catch (err) {
      setError(err instanceof Error ? err.message : "The action was refused");
      setBusy(false);
    }
  }

  return (
    <>
      <div className="space-y-4">
        {children}
        <div className="space-y-2">
          <Label htmlFor="ops-reason">Reason</Label>
          <Textarea
            id="ops-reason"
            value={reason}
            onChange={(e) => setReason(e.target.value)}
            placeholder="Why this action is being taken. Recorded in billing's audit trail with your name."
            rows={3}
          />
        </div>
        {error ? <p className="text-sm text-destructive">{error}</p> : null}
      </div>
      <DialogFooter>
        <Button variant="outline" onClick={() => onOpenChange(false)} disabled={busy}>
          Cancel
        </Button>
        <Button variant={destructive ? "destructive" : "default"} onClick={confirm} disabled={busy}>
          {busy ? <Loader2 className="mr-2 h-4 w-4 animate-spin" /> : null}
          {confirmLabel}
        </Button>
      </DialogFooter>
    </>
  );
}
