import { useCallback, useEffect, useMemo, useState } from "react";
import {
  Loader2,
  Plus,
  RefreshCw,
  RotateCcw,
  Save,
  ShieldOff,
  Trash2,
  Zap,
} from "lucide-react";
import {
  AlertDialog,
  AlertDialogAction,
  AlertDialogCancel,
  AlertDialogContent,
  AlertDialogDescription,
  AlertDialogFooter,
  AlertDialogHeader,
  AlertDialogTitle,
  Badge,
  Button,
  Card,
  CardContent,
  CardDescription,
  CardHeader,
  CardTitle,
  Input,
  Label,
  PageHeader,
  Select,
  SelectContent,
  SelectItem,
  SelectTrigger,
  SelectValue,
  Switch,
  toast,
} from "@tokamak/ui";
import {
  TRAFFIC_SCOPES,
  trafficPolicyService,
  type TrafficPolicyResponse,
  type TrafficScope,
} from "@/services/traffic-policy-service";
import {
  DIMENSIONS,
  DIMENSION_LABEL,
  REFUSALS,
  REFUSAL_CODE,
  REFUSAL_HINT,
  REFUSAL_LABEL,
  SCOPE_HINT,
  SCOPE_LABEL,
  diffCooldown,
  diffPolicy,
  draftFingerprint,
  emptyOverrideRow,
  enforcementToDraft,
  formatCooldown,
  formatLimitValue,
  policyToDraft,
  validateDraft,
  type Dimension,
  type Draft,
  type DraftErrors,
  type Refusal,
} from "./traffic-limits-model";

// Traffic limits — admission control for live inference work.
//
// This is a dedicated page rather than a row in Platform settings because the
// underlying setting is one JSON object, and editing admission limits as raw
// JSON in a textarea is how a misplaced brace takes rate limiting off across
// the platform. Here every limit is its own labelled numeric field, the
// ceilings come from the server, and a save shows exactly which numbers move
// before it is committed.
//
// The one thing that must stay loud on every surface: ZERO MEANS UNLIMITED.
// Zero is the most likely value to be typed by accident and the only one that
// removes a control rather than tightening it.
//
// The upstream 429 cooldown (INFERENCE_COOLDOWN_MAX) lives here too. It is a
// different setting, but it is the same decision — the limits say how much
// traffic a scope may have, the cooldown says how long ONE upstream refusal
// takes that scope out entirely — and it used to require a core restart, which
// meant the one number an operator wants during an incident was the one they
// could not reach.

const ZERO_NOTE = "0 = unlimited";

export function TrafficLimits() {
  const [state, setState] = useState<TrafficPolicyResponse | null>(null);
  const [draft, setDraft] = useState<Draft | null>(null);
  const [loading, setLoading] = useState(true);
  const [error, setError] = useState<string | null>(null);
  const [saving, setSaving] = useState(false);
  const [resetting, setResetting] = useState(false);
  // Errors are shown only after a save is attempted. Validating while typing
  // would put "Required" under every box the moment one is cleared to retype.
  const [errors, setErrors] = useState<DraftErrors>({});
  const [confirming, setConfirming] = useState(false);

  const load = useCallback(async () => {
    try {
      const result = await trafficPolicyService.get();
      setState(result);
      setDraft(policyToDraft(result.policy, result.cooldown_max_seconds));
      setErrors({});
      setError(null);
    } catch (err) {
      setError(err instanceof Error ? err.message : "Failed to load traffic limits");
    } finally {
      setLoading(false);
    }
  }, []);

  useEffect(() => {
    // Initial data fetch, the console-wide idiom (no query cache in this
    // app). Every state update inside load() happens after the first await.
    // eslint-disable-next-line react-hooks/set-state-in-effect
    void load();
  }, [load]);

  const validation = useMemo(
    () => (draft && state ? validateDraft(draft, state.bounds) : null),
    [draft, state],
  );

  // Switches that this save would turn OFF. Confirming a number change and
  // confirming "stop refusing" are not the same decision, and the dialog should
  // not present them in the same voice.
  const turningOff = useMemo(() => {
    if (!state || !draft) return [];
    const current = enforcementToDraft(state.policy.enforce);
    return REFUSALS.filter((r) => current[r] && !draft.enforce[r]);
  }, [state, draft]);

  const changes = useMemo(() => {
    if (!state || !validation?.policy) return [];
    const cooldown = diffCooldown(
      state.cooldown_max_seconds,
      validation.cooldownSeconds ?? state.cooldown_max_seconds,
    );
    return [
      ...diffPolicy(state.policy, validation.policy),
      ...(cooldown ? [cooldown] : []),
    ];
  }, [state, validation]);

  // Read from the SAVED state, not the draft: this banner reports what is in
  // force right now, and an unsaved switch has refused nothing yet.
  const enforcementOff = useMemo(
    () =>
      state
        ? REFUSALS.filter((r) => enforcementToDraft(state.policy.enforce)[r] === false)
        : [],
    [state],
  );

  // Compared as TEXT, not as parsed policies: an invalid draft parses to
  // nothing, so a policy-level comparison would report "no changes" and leave
  // Save disabled with the operator unable to reach the error message.
  const dirty = useMemo(
    () =>
      state && draft
        ? draftFingerprint(draft) !==
          draftFingerprint(policyToDraft(state.policy, state.cooldown_max_seconds))
        : false,
    [state, draft],
  );

  function setScopeField(scope: TrafficScope, dimension: Dimension, value: string) {
    setDraft((prev) =>
      prev
        ? {
            ...prev,
            scopes: {
              ...prev.scopes,
              [scope]: { ...prev.scopes[scope], [dimension]: value },
            },
          }
        : prev,
    );
    setErrors((prev) => omit(prev, `${scope}.${dimension}`));
  }

  function setEnforcement(refusal: Refusal, enforced: boolean) {
    setDraft((prev) =>
      prev ? { ...prev, enforce: { ...prev.enforce, [refusal]: enforced } } : prev,
    );
  }

  function setCooldown(value: string) {
    setDraft((prev) => (prev ? { ...prev, cooldownSeconds: value } : prev));
    setErrors((prev) => omit(prev, "cooldown"));
  }

  function setOverride(rowId: string, patch: Partial<Draft["overrides"][number]>) {
    setDraft((prev) =>
      prev
        ? {
            ...prev,
            overrides: prev.overrides.map((row) =>
              row.rowId === rowId ? { ...row, ...patch } : row,
            ),
          }
        : prev,
    );
  }

  function setOverrideLimit(rowId: string, dimension: Dimension, value: string) {
    setDraft((prev) =>
      prev
        ? {
            ...prev,
            overrides: prev.overrides.map((row) =>
              row.rowId === rowId
                ? { ...row, limit: { ...row.limit, [dimension]: value } }
                : row,
            ),
          }
        : prev,
    );
    setErrors((prev) => omit(prev, `${rowId}.${dimension}`));
  }

  function attemptSave() {
    if (!draft || !state) return;
    const result = validateDraft(draft, state.bounds);
    setErrors(result.errors);
    if (!result.policy) {
      toast.error("Fix the highlighted fields first");
      return;
    }
    const cooldownMoved =
      diffCooldown(state.cooldown_max_seconds, result.cooldownSeconds ?? 0) !== null;
    if (diffPolicy(state.policy, result.policy).length === 0 && !cooldownMoved) {
      toast.info("No changes to save");
      return;
    }
    setConfirming(true);
  }

  async function save() {
    if (!draft || !state) return;
    const result = validateDraft(draft, state.bounds);
    if (!result.policy || result.cooldownSeconds === undefined) return;
    setSaving(true);
    try {
      const updated = await trafficPolicyService.update(
        result.policy,
        result.cooldownSeconds,
      );
      setState(updated);
      setDraft(policyToDraft(updated.policy, updated.cooldown_max_seconds));
      setErrors({});
      toast.success(
        updated.hot
          ? "Traffic limits applied — in force from the next request"
          : "Traffic limits saved — applies after the next core restart",
      );
    } catch (err) {
      toast.error(err instanceof Error ? err.message : "Failed to save traffic limits");
    } finally {
      setSaving(false);
      setConfirming(false);
    }
  }

  async function resetToEnvironment() {
    setResetting(true);
    try {
      const updated = await trafficPolicyService.reset();
      setState(updated);
      setDraft(policyToDraft(updated.policy, updated.cooldown_max_seconds));
      setErrors({});
      toast.success("Override removed — the deployed environment value is in force");
    } catch (err) {
      toast.error(err instanceof Error ? err.message : "Failed to reset traffic limits");
    } finally {
      setResetting(false);
    }
  }

  // Loads the shipped defaults into the form WITHOUT saving, so the operator
  // sees the diff and still has to confirm. Restoring limits is as consequential
  // as raising them — the defaults are far tighter than a tuned deployment.
  function fillWithDefaults() {
    if (!state) return;
    setDraft(policyToDraft(state.default, state.default_cooldown_max_seconds));
    setErrors({});
    toast.info("Defaults loaded into the form — review, then save to apply");
  }

  if (loading) {
    return (
      <div className="flex items-center justify-center py-24">
        <Loader2 className="size-6 animate-spin text-muted-foreground" />
      </div>
    );
  }

  if (error || !state || !draft) {
    return (
      <div className="space-y-4">
        <PageHeader title="Traffic limits" description="Admission control for live inference work" />
        <Card>
          <CardContent className="space-y-3 py-6">
            <p className="text-sm text-destructive">{error ?? "Traffic limits unavailable"}</p>
            <Button variant="outline" size="sm" onClick={() => void load()}>
              <RefreshCw /> Retry
            </Button>
          </CardContent>
        </Card>
      </div>
    );
  }

  return (
    <div className="space-y-6">
      <PageHeader
        title="Traffic limits"
        description="How much inference work each scope may have in flight at once, how fast it may arrive, and how long an upstream refusal parks a provider. These are admission limits, not billing budgets."
        actions={
          <div className="flex flex-wrap items-center gap-2">
            <Button variant="ghost" size="sm" onClick={() => void load()} disabled={saving}>
              <RefreshCw /> Reload
            </Button>
            <Button variant="outline" size="sm" onClick={fillWithDefaults} disabled={saving}>
              <RotateCcw /> Load defaults
            </Button>
            {state.source === "admin" && (
              <Button
                variant="outline"
                size="sm"
                onClick={() => void resetToEnvironment()}
                disabled={resetting || saving}
              >
                {resetting ? <Loader2 className="animate-spin" /> : <Trash2 />} Remove override
              </Button>
            )}
            <Button size="sm" onClick={attemptSave} disabled={saving || !dirty}>
              {saving ? <Loader2 className="animate-spin" /> : <Save />} Save changes
            </Button>
          </div>
        }
      />

      <div className="flex flex-wrap items-center gap-2 text-sm text-muted-foreground">
        <Badge variant={state.source === "admin" ? "default" : "secondary"}>
          {state.source === "admin" ? "Admin override" : "Environment value"}
        </Badge>
        {state.hot ? (
          <Badge variant="secondary" className="gap-1">
            <Zap className="size-3" /> Applies without restart
          </Badge>
        ) : (
          <Badge variant="outline">Applies after the next core restart</Badge>
        )}
        <span>
          A limit of <strong>0</strong> means unlimited on that dimension — not blocked.
        </span>
      </div>

      {enforcementOff.length > 0 && (
        <div className="flex items-start gap-2 rounded-md border border-destructive/50 bg-destructive/5 p-3 text-sm">
          <ShieldOff className="mt-0.5 size-4 shrink-0 text-destructive" />
          <p>
            <strong className="text-destructive">Enforcement is off</strong> for{" "}
            {enforcementOff.map((r) => REFUSAL_LABEL[r].toLowerCase()).join(", ")}. Those
            refusals are not being returned to any caller on this deployment.
          </p>
        </div>
      )}

      <Card
        className={
          REFUSALS.some((r) => !draft.enforce[r]) ? "border-destructive/50" : undefined
        }
      >
        <CardHeader>
          <CardTitle className="text-base">Enforcement</CardTitle>
          <CardDescription>
            Which refusals admission control is allowed to return. Turning one off admits
            the traffic it would have rejected — everything below is still measured and
            recorded, so switching it back on takes effect immediately against real
            current state.
          </CardDescription>
        </CardHeader>
        <CardContent className="grid gap-3 sm:grid-cols-3">
          {REFUSALS.map((refusal) => (
            <div
              key={refusal}
              className="flex items-start justify-between gap-3 rounded-md border p-3"
            >
              <div className="space-y-1">
                <Label htmlFor={`enforce-${refusal}`} className="text-sm font-medium">
                  {REFUSAL_LABEL[refusal]}
                </Label>
                <p className="text-[11px] text-muted-foreground">
                  {REFUSAL_HINT[refusal]}
                </p>
                <p className="text-[11px] font-medium">
                  {draft.enforce[refusal] ? (
                    <span className="text-muted-foreground">
                      Enforced — callers may get{" "}
                      <code>{REFUSAL_CODE[refusal]}</code>
                    </span>
                  ) : (
                    <span className="text-destructive">
                      Off — no <code>{REFUSAL_CODE[refusal]}</code> refusals
                    </span>
                  )}
                </p>
              </div>
              <Switch
                id={`enforce-${refusal}`}
                checked={draft.enforce[refusal]}
                onCheckedChange={(checked) => setEnforcement(refusal, checked)}
                aria-label={`Enforce ${REFUSAL_LABEL[refusal]}`}
              />
            </div>
          ))}
        </CardContent>
      </Card>

      <div className="grid gap-4 lg:grid-cols-2">
        {TRAFFIC_SCOPES.map((scope) => (
          <Card key={scope}>
            <CardHeader>
              <CardTitle className="text-base">{SCOPE_LABEL[scope]}</CardTitle>
              <CardDescription>{SCOPE_HINT[scope]}</CardDescription>
            </CardHeader>
            <CardContent className="grid grid-cols-3 gap-3">
              {DIMENSIONS.map((dimension) => {
                const id = `${scope}-${dimension}`;
                const message = errors[`${scope}.${dimension}`];
                const fallback = state.default[scope]?.[dimension] ?? 0;
                return (
                  <div key={dimension} className="space-y-1.5">
                    <Label htmlFor={id} className="text-xs font-medium">
                      {DIMENSION_LABEL[dimension]}
                    </Label>
                    <Input
                      id={id}
                      inputMode="numeric"
                      value={draft.scopes[scope][dimension]}
                      aria-invalid={message ? true : undefined}
                      aria-describedby={`${id}-note`}
                      onChange={(e) => setScopeField(scope, dimension, e.target.value)}
                      className="h-8 text-sm"
                    />
                    <p
                      id={`${id}-note`}
                      className={
                        message
                          ? "text-[11px] text-destructive"
                          : "text-[11px] text-muted-foreground"
                      }
                    >
                      {message ?? `${ZERO_NOTE} · default ${formatLimitValue(fallback)}`}
                    </p>
                  </div>
                );
              })}
            </CardContent>
          </Card>
        ))}
      </div>

      <Card>
        <CardHeader>
          <CardTitle className="text-base">Upstream cooldown</CardTitle>
          <CardDescription>
            When an upstream answers <strong>429</strong>, Tokamak parks that provider for
            as long as its <code>Retry-After</code> asks — capped here. The cap is what
            stops one refusal from becoming an outage we inflict on ourselves long after
            the upstream has recovered, so it is the number to reach for during an
            incident. It only ever shortens: {formatCooldown(state.bounds.max_cooldown_seconds)}{" "}
            is the longest cooldown the router will apply whatever is set here.
          </CardDescription>
        </CardHeader>
        <CardContent className="flex flex-wrap items-start gap-4">
          <div className="space-y-1.5">
            <Label htmlFor="cooldown-max" className="text-xs font-medium">
              Maximum cooldown (seconds)
            </Label>
            <Input
              id="cooldown-max"
              inputMode="numeric"
              value={draft.cooldownSeconds}
              aria-invalid={errors["cooldown"] ? true : undefined}
              aria-describedby="cooldown-max-note"
              onChange={(e) => setCooldown(e.target.value)}
              className="h-8 w-40 text-sm"
            />
            <p
              id="cooldown-max-note"
              className={
                errors["cooldown"]
                  ? "text-[11px] text-destructive"
                  : "text-[11px] text-muted-foreground"
              }
            >
              {errors["cooldown"] ??
                `${state.bounds.min_cooldown_seconds}–${state.bounds.max_cooldown_seconds} · default ${formatCooldown(state.default_cooldown_max_seconds)}`}
            </p>
          </div>
          <div className="space-y-1 pt-5 text-sm text-muted-foreground">
            <p>
              In force now: <strong>{formatCooldown(state.cooldown_max_seconds)}</strong>
            </p>
            <p className="text-[11px]">
              This caps the NEXT cooldown. A cooldown already parking a provider keeps its
              own expiry — lowering this does not end one that is already running.
            </p>
          </div>
        </CardContent>
      </Card>

      <Card>
        <CardHeader>
          <CardTitle className="text-base">Per-target overrides</CardTitle>
          <CardDescription>
            Replace a scope&apos;s limits for one specific target — a noisy organization, a
            provider under an incident. An override replaces all three dimensions for that
            target; removing the row returns it to the scope limits above.
          </CardDescription>
        </CardHeader>
        <CardContent className="space-y-3">
          {draft.overrides.length === 0 && (
            <p className="text-sm text-muted-foreground">
              No overrides — every target uses its scope limits.
            </p>
          )}

          {draft.overrides.map((row) => (
            <div
              key={row.rowId}
              className="grid grid-cols-1 gap-3 rounded-md border p-3 sm:grid-cols-[10rem_1fr_repeat(3,7rem)_auto] sm:items-start"
            >
              <div className="space-y-1.5">
                <Label className="text-xs font-medium">Scope</Label>
                <Select
                  value={row.scope}
                  onValueChange={(value) =>
                    setOverride(row.rowId, { scope: value as TrafficScope })
                  }
                >
                  <SelectTrigger className="h-8 text-sm" aria-label="Override scope">
                    <SelectValue />
                  </SelectTrigger>
                  <SelectContent>
                    {TRAFFIC_SCOPES.map((scope) => (
                      <SelectItem key={scope} value={scope}>
                        {SCOPE_LABEL[scope]}
                      </SelectItem>
                    ))}
                  </SelectContent>
                </Select>
              </div>

              <div className="space-y-1.5">
                <Label htmlFor={`${row.rowId}-target`} className="text-xs font-medium">
                  Id
                </Label>
                <Input
                  id={`${row.rowId}-target`}
                  value={row.target}
                  placeholder="42"
                  aria-invalid={errors[`${row.rowId}.target`] ? true : undefined}
                  onChange={(e) => {
                    setOverride(row.rowId, { target: e.target.value });
                    setErrors((prev) => omit(prev, `${row.rowId}.target`));
                  }}
                  className="h-8 text-sm"
                />
                <p
                  className={
                    errors[`${row.rowId}.target`]
                      ? "text-[11px] text-destructive"
                      : "text-[11px] text-muted-foreground"
                  }
                >
                  {errors[`${row.rowId}.target`] ?? "The id alone, without the scope prefix"}
                </p>
              </div>

              {DIMENSIONS.map((dimension) => {
                const id = `${row.rowId}-${dimension}`;
                const message = errors[`${row.rowId}.${dimension}`];
                return (
                  <div key={dimension} className="space-y-1.5">
                    <Label htmlFor={id} className="text-xs font-medium">
                      {DIMENSION_LABEL[dimension]}
                    </Label>
                    <Input
                      id={id}
                      inputMode="numeric"
                      value={row.limit[dimension]}
                      aria-invalid={message ? true : undefined}
                      onChange={(e) => setOverrideLimit(row.rowId, dimension, e.target.value)}
                      className="h-8 text-sm"
                    />
                    <p
                      className={
                        message
                          ? "text-[11px] text-destructive"
                          : "text-[11px] text-muted-foreground"
                      }
                    >
                      {message ?? ZERO_NOTE}
                    </p>
                  </div>
                );
              })}

              <div className="space-y-1.5">
                <Label className="text-xs font-medium sm:invisible">Remove</Label>
                <Button
                  variant="ghost"
                  size="sm"
                  className="h-8"
                  aria-label={`Remove override for ${SCOPE_LABEL[row.scope]} ${row.target || "(unset)"}`}
                  onClick={() =>
                    setDraft((prev) =>
                      prev
                        ? {
                            ...prev,
                            overrides: prev.overrides.filter((r) => r.rowId !== row.rowId),
                          }
                        : prev,
                    )
                  }
                >
                  <Trash2 />
                </Button>
              </div>
            </div>
          ))}

          {errors["overrides"] && (
            <p className="text-sm text-destructive">{errors["overrides"]}</p>
          )}

          <Button
            variant="outline"
            size="sm"
            onClick={() =>
              setDraft((prev) =>
                prev ? { ...prev, overrides: [...prev.overrides, emptyOverrideRow()] } : prev,
              )
            }
          >
            <Plus /> Add override
          </Button>
        </CardContent>
      </Card>

      <AlertDialog open={confirming} onOpenChange={setConfirming}>
        <AlertDialogContent className="max-w-2xl">
          <AlertDialogHeader>
            <AlertDialogTitle>
              {turningOff.length > 0
                ? "Turn off admission control?"
                : "Apply these traffic limits?"}
            </AlertDialogTitle>
            <AlertDialogDescription>
              {state.hot
                ? "These take effect on the next request across every core replica."
                : "These are stored now and take effect after the next core restart."}
            </AlertDialogDescription>
          </AlertDialogHeader>

          {turningOff.length > 0 && (
            <div className="flex items-start gap-2 rounded-md border border-destructive/50 bg-destructive/5 p-3 text-sm">
              <ShieldOff className="mt-0.5 size-4 shrink-0 text-destructive" />
              <p>
                This stops{" "}
                {turningOff.map((r) => (
                  <code key={r} className="mx-0.5">
                    {REFUSAL_CODE[r]}
                  </code>
                ))}{" "}
                being returned to anyone. Traffic that would have been refused is admitted
                instead — including, for upstream cooldown, traffic sent to a provider that
                is still answering 429.
              </p>
            </div>
          )}

          <div className="max-h-80 overflow-y-auto rounded-md border">
            <table className="w-full text-sm">
              <thead className="bg-muted/50 text-xs uppercase tracking-wide text-muted-foreground">
                <tr>
                  <th className="px-3 py-2 text-left font-medium">Limit</th>
                  <th className="px-3 py-2 text-left font-medium">Now</th>
                  <th className="px-3 py-2 text-left font-medium">After</th>
                </tr>
              </thead>
              <tbody>
                {changes.map((change) => (
                  <tr key={change.label} className="border-t">
                    <td className="px-3 py-2">{change.label}</td>
                    <td className="px-3 py-2 text-muted-foreground">{change.from}</td>
                    <td className="px-3 py-2 font-medium">{change.to}</td>
                  </tr>
                ))}
              </tbody>
            </table>
          </div>

          <AlertDialogFooter>
            <AlertDialogCancel disabled={saving}>Cancel</AlertDialogCancel>
            <AlertDialogAction
              onClick={(e) => {
                e.preventDefault();
                void save();
              }}
              disabled={saving}
            >
              {saving ? <Loader2 className="animate-spin" /> : null} Apply
            </AlertDialogAction>
          </AlertDialogFooter>
        </AlertDialogContent>
      </AlertDialog>
    </div>
  );
}

function omit(errors: DraftErrors, key: string): DraftErrors {
  if (!(key in errors)) return errors;
  const next = { ...errors };
  delete next[key];
  return next;
}
