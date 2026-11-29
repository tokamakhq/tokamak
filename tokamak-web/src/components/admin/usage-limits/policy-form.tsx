import { useEffect, useMemo, useRef, useState } from "react";
import { useForm, useWatch } from "react-hook-form";
import { zodResolver } from "@hookform/resolvers/zod";
import { Button, Input, Label, Textarea, toast } from "@tokamak/ui";
import {
  UsageLimitClampError,
  UsageLimitUnknownModelError,
  type UsageLimitScopedService,
} from "@/services/usage-limits-service";
import { ModelSetPicker } from "./model-set-picker";
import { fetchJsonWithAuth } from "@/lib/api-client";
import { apiUrl } from "@/lib/api-origin";
import {
  applyClampViolations,
  policyFormSchema,
  type PolicyFormValues,
} from "./policy-form-schema";
import { useByokAccess } from "@/components/providers/byok-hooks";
import { EffectiveLimitsPreview } from "./effective-limits-preview";
import { useEffectiveLimits } from "./use-effective-limits";
import {
  commonTimeZones,
  defaultFormValues,
  filterLabel,
  formatPeriod,
  formPreviewPolicy,
  lastDayOf,
  limitLabel,
  normalizeTagKey,
  policyScope,
  scopeKindLabels,
  splitTags,
  toPayload,
  zonedDay,
  type ScopeLabelMap,
  type ScopeTargetLoader,
  type ScopeTargetOption,
} from "./shared";

const selectClass =
  "h-10 w-full min-w-0 rounded-md border border-input bg-background px-3 text-sm focus-visible:outline-2 focus-visible:outline-ring";
type ModelOption = {
  id: string;
  model_display_name: string;
  provider_name: string;
};
type Props = {
  service: UsageLimitScopedService;
  loadScopeTargets: ScopeTargetLoader;
  scopeLabels: ScopeLabelMap;
  onSaved: () => Promise<void> | void;
  initialScope?: { kind: UsageLimitScopeKind; id?: string };
  initialPolicy?: UsageLimitPolicy;
  onCancel?: () => void;
  /** The organization's default zone for a new budget. */
  defaultTimeZone?: string;
};

type PeriodChoice = {
  kind: UsageLimitWindowKind;
  title: string;
  detail: string;
};
const periodChoices: PeriodChoice[] = [
  { kind: "calendar_month", title: "Calendar month", detail: "Resets on the 1st" },
  { kind: "rolling", title: "Rolling days", detail: "Trailing window, daily buckets" },
  { kind: "calendar_week", title: "Calendar week", detail: "Monday to Sunday" },
  { kind: "calendar_quarter", title: "Quarter", detail: "Jan, Apr, Jul, Oct" },
  { kind: "calendar_year", title: "Year", detail: "Resets on 1 January" },
  { kind: "date_range", title: "Date range", detail: "One-off, never resets" },
  { kind: "fixed", title: "Fixed duration", detail: "From the first request" },
];
const alertChoices = [50, 80, 100];

export function PolicyForm({
  service,
  loadScopeTargets,
  scopeLabels,
  onSaved,
  initialScope,
  initialPolicy,
  onCancel,
  defaultTimeZone,
}: Props) {
  const initial = useMemo<PolicyFormValues>(
    () =>
      initialPolicy
        ? {
            scope_kind: initialPolicy.scope_kind,
            scope_id: String(initialPolicy.scope_id ?? ""),
            allocation: initialPolicy.allocation,
            window_kind: initialPolicy.window_kind ?? "fixed",
            window_seconds: String(initialPolicy.window_seconds),
            rolling_days: String(initialPolicy.rolling_days ?? 7),
            starts_on: zonedDay(initialPolicy.starts_at, initialPolicy.time_zone || "UTC"),
            // ends_at is the exclusive midnight after the last day.
            ends_on: lastDayOf(initialPolicy.ends_at, initialPolicy.time_zone || "UTC"),
            time_zone: initialPolicy.time_zone || "UTC",
            model_ids: initialPolicy.model_ids ?? [],
            model_patterns: initialPolicy.model_patterns ?? [],
            alert_thresholds: initialPolicy.alert_thresholds ?? [],
            name: initialPolicy.name ?? "",
            limit_usd: String(initialPolicy.limit_usd ?? ""),
            limit_requests: String(initialPolicy.limit_requests ?? ""),
            limit_total_tokens: String(initialPolicy.limit_total_tokens ?? ""),
            provider: initialPolicy.provider ?? "",
            model: initialPolicy.model ?? "",
            source: initialPolicy.source ?? "any",
            exclude_org_key: initialPolicy.exclude_org_key ?? false,
            enabled: initialPolicy.enabled,
            enforcement_mode: initialPolicy.enforcement_mode,
            description: initialPolicy.description ?? "",
            tag_match: (initialPolicy.tag_match ?? []).join(", "),
            tag_key: initialPolicy.tag_key ?? "",
          }
        : {
            ...defaultFormValues,
            // Organization budgets default to a calendar month in the
            // organization's zone; platform policies keep the legacy default.
            ...(service.getWorkspace
              ? { window_kind: "calendar_month" as const, time_zone: defaultTimeZone || "UTC" }
              : {}),
            scope_kind: initialScope?.kind ?? service.allowedScopes[0],
            scope_id: initialScope?.id ?? "",
          },
    [initialPolicy, initialScope?.kind, initialScope?.id, service, defaultTimeZone],
  );
  const byok = useByokAccess();
  const form = useForm<PolicyFormValues>({
    resolver: zodResolver(policyFormSchema),
    defaultValues: initial,
  });
  const values = useWatch({ control: form.control }) as PolicyFormValues;
  const { errors, isSubmitting } = form.formState;
  const [advanced, setAdvanced] = useState(false);
  const [review, setReview] = useState(false);
  const [options, setOptions] = useState<ScopeTargetOption[]>([]);
  const [targetError, setTargetError] = useState<string | null>(null);
  const [targetLoading, setTargetLoading] = useState(false);
  const [models, setModels] = useState<ModelOption[]>([]);
  const [catalogError, setCatalogError] = useState(false);
  const [saveError, setSaveError] = useState<string | null>(null);
  const [rejectedModels, setRejectedModels] = useState<string[]>([]);
  const [serverErrorField, setServerErrorField] = useState<
    keyof PolicyFormValues | null
  >(null);
  useEffect(() => {
    if (review || !serverErrorField) return;
    const frame = requestAnimationFrame(() => form.setFocus(serverErrorField));
    return () => cancelAnimationFrame(frame);
  }, [review, serverErrorField, form]);
  const [query, setQuery] = useState("");
  const alive = useRef(true);
  const saving = useRef(false);
  const reviewHeading = useRef<HTMLHeadingElement>(null);
  useEffect(() => {
    alive.current = true;
    return () => {
      alive.current = false;
    };
  }, []);
  useEffect(() => {
    if (review) reviewHeading.current?.focus();
  }, [review]);
  useEffect(() => {
    let cancelled = false;
    const timer = window.setTimeout(() => {
      setTargetLoading(true);
      setTargetError(null);
      loadScopeTargets(values.scope_kind, query)
        .then((data) => {
          if (!cancelled) setOptions(data);
        })
        .catch(() => {
          if (!cancelled)
            setTargetError("Targets could not be loaded. Try searching again.");
        })
        .finally(() => {
          if (!cancelled) setTargetLoading(false);
        });
    }, 150);
    return () => {
      cancelled = true;
      window.clearTimeout(timer);
    };
  }, [loadScopeTargets, values.scope_kind, query]);
  useEffect(() => {
    let cancelled = false;
    fetchJsonWithAuth<{ data: ModelOption[] }>(apiUrl("v1/models"), {
      headers: { "X-PROVIDER-DATA": "true" },
    })
      .then((data) => {
        if (!cancelled) setModels(data.data ?? []);
      })
      .catch(() => {
        if (!cancelled) setCatalogError(true);
      });
    return () => {
      cancelled = true;
    };
  }, []);
  const {
    result: effective,
    isLoading: effectiveLoading,
    error: effectiveError,
  } = useEffectiveLimits(
    service,
    values.scope_kind,
    values.scope_id,
    initialPolicy?.id,
  );
  const labels = new Map(scopeLabels);
  for (const option of options)
    labels.set(`${values.scope_kind}:${option.value}`, option.label);
  const preview = formPreviewPolicy(values);
  const target = policyScope(preview, labels);
  const selected = options.find((o) => o.value === values.scope_id);
  const fieldError = (field: keyof PolicyFormValues) =>
    errors[field]?.message ? (
      <p
        id={`${field}-error`}
        role="alert"
        className="text-sm text-destructive"
      >
        {errors[field]?.message}
      </p>
    ) : null;
  const inputProps = (field: keyof PolicyFormValues) => ({
    "aria-invalid": Boolean(errors[field]),
    "aria-describedby": errors[field] ? `${field}-error` : undefined,
  });
  async function submit(data: PolicyFormValues) {
    if (!review) {
      setReview(true);
      return;
    }
    if (saving.current) return;
    saving.current = true;
    setSaveError(null);
    setServerErrorField(null);
    try {
      const payload = toPayload(data);
      if (initialPolicy) {
        payload.limit_usd = data.limit_usd.trim() || null;
        payload.limit_requests = data.limit_requests.trim()
          ? Number(data.limit_requests)
          : null;
        payload.limit_total_tokens = data.limit_total_tokens.trim()
          ? Number(data.limit_total_tokens)
          : null;
        payload.provider = data.provider.trim() || null;
        payload.model = data.model.trim() || null;
        payload.source = data.source === "any" ? null : data.source;
        payload.description = data.description.trim() || null;
      }
      // The UI shows the legacy free-text model only in the advanced editor;
      // a model set replaces it. Applied after the edit branch, which would
      // otherwise send the stored legacy model back beside the new set.
      if (data.model_ids.length || data.model_patterns.length) payload.model = null;
      const result = initialPolicy
        ? await service.updatePolicy(initialPolicy.id, payload)
        : await service.createPolicy(payload);
      if (!alive.current) return;
      toast.success(initialPolicy ? "Budget updated" : "Budget saved");
      if (result.warnings?.children_exceeding?.length)
        toast.warning(
          "Some existing budgets exceed this constraint. All applicable limits remain enforced.",
        );
      await onSaved();
    } catch (error) {
      if (!alive.current) return;
      if (error instanceof UsageLimitUnknownModelError) {
        setRejectedModels(error.models);
        setReview(false);
        setSaveError(error.message);
      } else if (error instanceof UsageLimitClampError) {
        applyClampViolations(error.violations, form.setError);
        const dimension = error.violations[0]?.dimension;
        const field =
          dimension === "requests"
            ? "limit_requests"
            : dimension === "total_tokens"
              ? "limit_total_tokens"
              : "limit_usd";
        if (field !== "limit_usd") setAdvanced(true);
        setServerErrorField(field);
        setReview(false);
        setSaveError(
          "A parent limit is stricter. Review the highlighted amount.",
        );
      } else
        setSaveError(
          error instanceof Error
            ? error.message
            : "Budget could not be saved. Your entries are retained.",
        );
    } finally {
      saving.current = false;
    }
  }
  function changeScope(kind: UsageLimitScopeKind) {
    form.setValue("scope_kind", kind);
    // per_user means nothing for an agent (one principal) and per_tag means
    // nothing anywhere else.
    if (kind === "agent" ? values.allocation === "per_user" : values.allocation === "per_tag")
      form.setValue("allocation", "shared");
    form.setValue(
      "scope_id",
      kind === initialScope?.kind ? (initialScope.id ?? "") : "",
    );
    setQuery("");
    setOptions([]);
  }
  return (
    <form
      onSubmit={(event) => void form.handleSubmit(submit)(event)}
      className="min-w-0 space-y-5 rounded-lg border bg-card p-4 sm:p-6"
      data-testid="usage-limit-create-form"
    >
      <div className="flex flex-wrap items-center justify-between gap-2">
        <h2 ref={reviewHeading} tabIndex={-1} className="text-lg font-semibold">
          {review
            ? "Review budget"
            : initialPolicy
              ? "Edit budget"
              : "Set a budget"}
        </h2>
        {!review && (
          <Button
            type="button"
            variant="outline"
            aria-pressed={advanced}
            onClick={() => setAdvanced((v) => !v)}
          >
            {advanced ? "Standard editor" : "Advanced editor"}
          </Button>
        )}
      </div>
      {saveError && (
        <p role="alert" className="text-sm text-destructive">
          {saveError}
        </p>
      )}
      {!review && (
        <>
          <div className="space-y-2">
            <Label htmlFor="budget-name">Name</Label>
            <Input
              id="budget-name"
              placeholder="e.g. Opus research"
              {...form.register("name")}
              {...inputProps("name")}
            />
            {fieldError("name")}
          </div>
          <fieldset className="space-y-3">
            <legend className="mb-2 font-medium">Who is this for?</legend>
            <Label htmlFor="scope_kind">Audience</Label>
            <select
              id="scope_kind"
              className={selectClass}
              value={values.scope_kind}
              disabled={Boolean(initialPolicy)}
              onChange={(e) =>
                changeScope(e.target.value as UsageLimitScopeKind)
              }
            >
              {service.allowedScopes.map((kind) => (
                <option key={kind} value={kind}>
                  {scopeKindLabels[kind]}
                </option>
              ))}
            </select>
            {values.scope_kind === "team" && (
              <p className="text-sm text-muted-foreground">
                A shared cap on requests made with keys attributed to this team.
                Membership alone does not attribute a request. This team uses
                the organization’s credit.
              </p>
            )}
            {values.scope_kind === "agent" && (
              <p className="text-sm text-muted-foreground">
                Applies to requests made with this agent’s keys. An agent’s
                budget may also read the request’s <code>X-Tokamak-Tag</code>{" "}
                labels, so the server holding the key can give its own users
                separate allowances. Organization budgets still apply.
              </p>
            )}
            {values.scope_kind !== "platform" && (
              <>
                {initialPolicy ||
                (values.scope_kind === "organization" && initialScope?.id) ? (
                  <p className="rounded-md bg-muted p-3 text-sm">{target}</p>
                ) : (
                  <>
                    <Label htmlFor="budget-target-search">
                      Find{" "}
                      {values.scope_kind === "team"
                        ? "a team"
                        : values.scope_kind === "agent"
                          ? "an agent"
                          : "a member"}
                    </Label>
                    <Input
                      id="budget-target-search"
                      value={query}
                      onChange={(e) => setQuery(e.target.value)}
                      disabled={Boolean(initialPolicy)}
                    />
                    <Label htmlFor="scope_id">
                      {scopeKindLabels[values.scope_kind]}
                    </Label>
                    <select
                      id="scope_id"
                      value={values.scope_id}
                      className={selectClass}
                      {...form.register("scope_id")}
                      {...inputProps("scope_id")}
                      disabled={Boolean(initialPolicy) || targetLoading}
                    >
                      <option value="">
                        {targetLoading ? "Loading targets…" : "Select a target"}
                      </option>
                      {values.scope_id && !selected && (
                        <option value={values.scope_id}>{target}</option>
                      )}
                      {options.map((o) => (
                        <option key={o.value} value={o.value}>
                          {o.label}
                        </option>
                      ))}
                    </select>
                  </>
                )}
                {targetError && (
                  <p role="alert" className="text-sm text-destructive">
                    {targetError}
                  </p>
                )}
                {fieldError("scope_id")}
              </>
            )}
          </fieldset>
          <fieldset className="space-y-3">
            <legend className="mb-2 font-medium">
              How much and for how long?
            </legend>
            <div className="grid gap-4 sm:grid-cols-2">
              <div className="space-y-2">
                <Label htmlFor="limit_usd">Usage budget (USD)</Label>
                <Input
                  id="limit_usd"
                  inputMode="decimal"
                  {...form.register("limit_usd")}
                  {...inputProps("limit_usd")}
                />
                {fieldError("limit_usd")}
              </div>
            </div>
            <div
              role="radiogroup"
              aria-label="Period"
              className="grid grid-cols-2 gap-2 sm:grid-cols-4"
            >
              {periodChoices.map((choice) => {
                const checked = values.window_kind === choice.kind;
                return (
                  <button
                    key={choice.kind}
                    type="button"
                    role="radio"
                    aria-checked={checked}
                    data-testid={`budget-period-${choice.kind}`}
                    onClick={() => form.setValue("window_kind", choice.kind, { shouldDirty: true })}
                    className={`rounded-md border p-3 text-left text-sm ${
                      checked ? "border-primary bg-primary/5 ring-1 ring-primary" : "hover:bg-muted"
                    }`}
                  >
                    <span className="block font-medium">{choice.title}</span>
                    <span className="block text-xs text-muted-foreground">{choice.detail}</span>
                  </button>
                );
              })}
            </div>
            {values.window_kind === "rolling" && (
              <div className="flex flex-wrap items-center gap-2 text-sm">
                <Label htmlFor="rolling_days">Rolling days</Label>
                <Input
                  id="rolling_days"
                  inputMode="numeric"
                  className="w-20"
                  {...form.register("rolling_days")}
                  {...inputProps("rolling_days")}
                />
                <span className="text-muted-foreground">
                  The limit is compared to the sum of the last {values.rolling_days || "N"} daily buckets; the oldest day is released at local midnight.
                </span>
                {fieldError("rolling_days")}
              </div>
            )}
            {values.window_kind === "date_range" && (
              <div className="grid gap-4 sm:grid-cols-2">
                <div className="space-y-2">
                  <Label htmlFor="starts_on">First day</Label>
                  <Input id="starts_on" type="date" {...form.register("starts_on")} />
                </div>
                <div className="space-y-2">
                  <Label htmlFor="ends_on">Last day</Label>
                  <Input id="ends_on" type="date" {...form.register("ends_on")} {...inputProps("ends_on")} />
                  {fieldError("ends_on")}
                </div>
              </div>
            )}
            {values.window_kind === "fixed" && (
              <div className="space-y-2">
                <Label htmlFor="budget-fixed">Duration</Label>
                <select
                  id="budget-fixed"
                  className={selectClass}
                  value={["18000", "86400", "604800", "2592000"].includes(values.window_seconds) ? values.window_seconds : "custom"}
                  onChange={(e) => {
                    if (e.target.value === "custom") {
                      form.setValue("window_seconds", "");
                      setAdvanced(true);
                    } else form.setValue("window_seconds", e.target.value);
                  }}
                >
                  <option value="18000">5 hours</option>
                  <option value="86400">24 hours</option>
                  <option value="604800">7 days</option>
                  <option value="2592000">30 days</option>
                  <option value="custom">Custom duration</option>
                </select>
              </div>
            )}
            {values.window_kind !== "fixed" && (
              <div className="flex flex-wrap items-center gap-2 text-sm">
                <Label htmlFor="time_zone">Time zone</Label>
                <select
                  id="time_zone"
                  className={`${selectClass} w-auto`}
                  {...form.register("time_zone")}
                >
                  {[...new Set([values.time_zone, defaultTimeZone, Intl.DateTimeFormat().resolvedOptions().timeZone, ...commonTimeZones].filter(Boolean) as string[])].map((zone) => (
                    <option key={zone} value={zone}>
                      {zone}
                      {zone === defaultTimeZone ? " (organization default)" : ""}
                    </option>
                  ))}
                </select>
              </div>
            )}
            <p className="text-sm text-muted-foreground">
              {values.window_kind === "fixed"
                ? "The window opens on the first matching request and lasts for the selected duration. 30 days is not a calendar month."
                : values.window_kind === "date_range"
                  ? `Counts from 00:00 on the first day to the end of the last day, in ${values.time_zone}. Outside the range the budget neither counts nor blocks.`
                  : values.window_kind === "rolling"
                    ? `Days are ${values.time_zone} calendar days.`
                    : `Boundaries are 00:00 in ${values.time_zone}. A partial first period uses the full configured cap.`}
              {initialPolicy
                ? " An already-open window keeps its original reset time; period changes apply to the next window."
                : ""}
            </p>
            {values.scope_kind === "agent" && (
              <div className="space-y-3" data-testid="budget-agent-tags">
                <div className="space-y-2">
                  <Label htmlFor="tag_match">Only requests tagged</Label>
                  <Input
                    id="tag_match"
                    placeholder="e.g. tier:guest (blank means all of the agent’s requests)"
                    {...form.register("tag_match")}
                    {...inputProps("tag_match")}
                  />
                  {fieldError("tag_match")}
                </div>
                <Label htmlFor="allocation">Allocation</Label>
                <select
                  id="allocation"
                  className={selectClass}
                  {...form.register("allocation")}
                >
                  <option value="shared">One shared budget</option>
                  <option value="per_tag">A separate budget per tag value</option>
                </select>
                {values.allocation === "per_tag" && (
                  <div className="space-y-2">
                    <Label htmlFor="tag_key">Tag key</Label>
                    <Input
                      id="tag_key"
                      placeholder="user"
                      {...form.register("tag_key")}
                      {...inputProps("tag_key")}
                    />
                    {fieldError("tag_key")}
                  </div>
                )}
                <p className="text-sm text-muted-foreground">
                  {values.allocation === "per_tag"
                    ? `For example, $0.25 per ${normalizeTagKey(values.tag_key) || "user"}: gives every value — ${normalizeTagKey(values.tag_key) || "user"}:u_1, ${normalizeTagKey(values.tag_key) || "user"}:u_2 — its own $0.25. A request must carry exactly one ${normalizeTagKey(values.tag_key) || "user"}: tag or it is refused with 400. Tags only divide what the agent may already spend; they never raise it.`
                    : "For example, $5 for requests tagged tier:guest gives every guest one shared $5 pool."}
                </p>
              </div>
            )}
            {(values.scope_kind === "organization" || values.scope_kind === "team") && (
              <>
                <Label htmlFor="allocation">Allocation</Label>
                <select
                  id="allocation"
                  className={selectClass}
                  {...form.register("allocation")}
                >
                  <option value="shared">One shared budget</option>
                  <option value="per_user">A separate budget per member</option>
                </select>
                <p className="text-sm text-muted-foreground">
                  {values.allocation === "shared"
                    ? `For example, a $100 budget gives the ${values.scope_kind === "team" ? "team" : "organization"} one $100 pool across its traffic.`
                    : "For example, $100 per member allows each member $100; ten members may use $1,000 in total, subject to shared limits. Service-account traffic without a human user shares its own allocation."}
                </p>
              </>
            )}
          </fieldset>
          <ModelSetPicker
            models={models}
            ids={values.model_ids}
            patterns={values.model_patterns}
            rejected={rejectedModels}
            catalogUnavailable={catalogError}
            onChange={(next) => {
              form.setValue("model_ids", next.ids, { shouldDirty: true });
              form.setValue("model_patterns", next.patterns, { shouldDirty: true });
              setRejectedModels((prev) => prev.filter((m) => next.ids.includes(m) || next.patterns.includes(m)));
            }}
          />
          <fieldset className="space-y-3">
            <legend className="mb-2 font-medium">
              What happens at the limit?
            </legend>
            <Label htmlFor="enforcement_mode">Request behavior</Label>
            <select
              id="enforcement_mode"
              className={selectClass}
              {...form.register("enforcement_mode")}
            >
              <option value="observe">Track only — requests continue</option>
              <option value="block">Stop requests at the limit</option>
            </select>
            <p className="text-sm text-muted-foreground">
              {values.enforcement_mode === "observe"
                ? "Records usage against this threshold and sends its alerts, without blocking requests. Other blocking limits still apply."
                : "Matching requests are refused when their reservation would exceed a limit. Reservations count until settlement; actual cost replaces the estimate. A budget does not reserve a separate wallet."}
            </p>
          </fieldset>
          <fieldset className="space-y-2" data-testid="budget-alerts">
            <legend className="mb-2 font-medium">Alerts</legend>
            <div className={`flex flex-wrap gap-4 text-sm ${values.allocation === "per_tag" ? "hidden" : ""}`}>
              {alertChoices.map((pct) => (
                <label key={pct} className="flex items-center gap-2">
                  <input
                    type="checkbox"
                    checked={values.alert_thresholds.includes(pct)}
                    onChange={(e) =>
                      form.setValue(
                        "alert_thresholds",
                        e.target.checked
                          ? [...values.alert_thresholds, pct].sort((a, b) => a - b)
                          : values.alert_thresholds.filter((v) => v !== pct),
                        { shouldDirty: true },
                      )
                    }
                  />
                  {pct}%
                </label>
              ))}
            </div>
            <p className="text-sm text-muted-foreground">
              {values.allocation === "per_tag"
                ? "A per-tag allowance belongs to one of the agent’s own users, so it never emails. Alert on the agent’s shared budgets instead."
                : "Emailed to the organization's budget managers and to the members this budget applies to, once per period. The budget page keeps the delivery log."}
            </p>
          </fieldset>
          {byok.enabled && (
            <fieldset className="space-y-2" data-testid="budget-org-key-scope">
              <legend className="mb-2 font-medium">Requests served by your own provider keys</legend>
              <label className="flex items-start gap-2 text-sm">
                <input type="radio" name="org-key-scope" checked={!values.exclude_org_key} onChange={() => form.setValue("exclude_org_key", false, { shouldDirty: true })} />
                <span>
                  <span className="font-medium">Include your-key traffic</span>
                  <span className="block text-muted-foreground">Count requests your keys serve at your internal price, so a team cannot get around this budget through a key.</span>
                </span>
              </label>
              <label className="flex items-start gap-2 text-sm">
                <input type="radio" name="org-key-scope" checked={values.exclude_org_key} onChange={() => form.setValue("exclude_org_key", true, { shouldDirty: true })} />
                <span>
                  <span className="font-medium">Only Tokamak-charged spend</span>
                  <span className="block text-muted-foreground">Cap what reaches your credit; requests your keys serve are not limited by this budget.</span>
                </span>
              </label>
            </fieldset>
          )}
          {advanced && (
            <fieldset className="space-y-4 rounded-md border p-3">
              <legend className="px-1 font-medium">
                Advanced traffic and limits
              </legend>
              {values.window_kind === "fixed" && (
                <div className="space-y-2">
                  <Label htmlFor="window_seconds">
                    Custom duration (seconds, maximum 366 days)
                  </Label>
                  <Input
                    id="window_seconds"
                    inputMode="numeric"
                    {...form.register("window_seconds")}
                    {...inputProps("window_seconds")}
                  />
                  {fieldError("window_seconds")}
                </div>
              )}
              <div className="grid gap-4 sm:grid-cols-2">
                {(["limit_requests", "limit_total_tokens"] as const).map(
                  (field) => (
                    <div key={field} className="space-y-2">
                      <Label htmlFor={field}>
                        {field === "limit_requests"
                          ? "Request limit"
                          : "Token limit"}
                      </Label>
                      <Input
                        id={field}
                        inputMode="numeric"
                        {...form.register(field)}
                        {...inputProps(field)}
                      />
                      {fieldError(field)}
                    </div>
                  ),
                )}
              </div>
              <div className="grid gap-4 sm:grid-cols-2">
                <div className="space-y-2">
                  <Label htmlFor="provider">Provider (blank means all)</Label>
                  <Input
                    id="provider"
                    list="budget-providers"
                    {...form.register("provider")}
                  />
                  <datalist id="budget-providers">
                    {[
                      ...new Set(
                        models.map((m) => m.provider_name).filter(Boolean),
                      ),
                    ].map((name) => (
                      <option key={name} value={name} />
                    ))}
                  </datalist>
                </div>
                <div className="space-y-2">
                  <Label htmlFor="model">Model (blank means all)</Label>
                  <Input
                    id="model"
                    list="budget-models"
                    {...form.register("model")}
                  />
                  <datalist id="budget-models">
                    {[...new Map(models.map((m) => [m.id, m])).values()].map(
                      (m) => (
                        <option key={m.id} value={m.id}>
                          {m.model_display_name}
                        </option>
                      ),
                    )}
                  </datalist>
                </div>
              </div>
              {catalogError && (
                <p role="status" className="text-sm text-muted-foreground">
                  Model suggestions could not be loaded. Existing filters are
                  retained.
                </p>
              )}
              <Label htmlFor="source">Source</Label>
              <Input
                id="source"
                list="budget-sources"
                {...form.register("source")}
              />
              <datalist id="budget-sources">
                <option value="any">All sources</option>
                <option value="proxy">API requests</option>
                <option value="otlp">Imported telemetry</option>
              </datalist>
              <Label htmlFor="description">Description</Label>
              <Textarea id="description" {...form.register("description")} />
              <label className="flex items-center gap-2 text-sm">
                <input type="checkbox" {...form.register("enabled")} />
                Budget enabled
              </label>
            </fieldset>
          )}
        </>
      )}
      <section
        className="space-y-2 rounded-md bg-muted/40 p-4"
        aria-label="Budget consequences"
      >
        <p className="break-words text-sm">
          <strong>
            {values.enforcement_mode === "block"
              ? "Stop matching requests at"
              : "Track up to"}{" "}
            {limitLabel(preview) || "the amount you enter"}
          </strong>{" "}
          for <strong>{target}</strong> per{" "}
          <strong>{formatPeriod(preview)}</strong>
          ,{" "}
          {values.allocation === "per_user"
            ? "separately per member"
            : values.allocation === "per_tag"
              ? `separately per ${normalizeTagKey(values.tag_key) || "tag"}: value`
              : "in one shared pool"}
          {values.scope_kind === "agent" && splitTags(values.tag_match).length > 0
            ? `, for requests tagged ${splitTags(values.tag_match).join(" + ")}`
            : ""}
          .{" "}
          {values.enforcement_mode === "observe"
            ? "Requests continue after this threshold."
            : "Stricter matching limits may stop requests sooner."}
        </p>
        <p className="break-words text-sm">
          Traffic: {filterLabel(preview)}.{" "}
          {!values.enabled && "This budget is disabled."} This does not buy or
          transfer credit.
        </p>
        {!advanced &&
          !review &&
          (values.provider ||
            values.model ||
            values.source !== "any" ||
            values.limit_requests ||
            values.limit_total_tokens) && (
            <p className="text-sm">
              Advanced values are active and retained. Open Advanced editor to
              change them.
            </p>
          )}
      </section>
      {effectiveError ? (
        <p role="alert" className="text-sm text-destructive">
          Inherited limits could not be loaded. The server will still enforce
          them when saving.
        </p>
      ) : (
        <EffectiveLimitsPreview
          result={effective}
          isLoading={effectiveLoading}
          scopeKind={values.scope_kind}
        />
      )}
      <div className="flex flex-wrap gap-2">
        {review && (
          <Button
            type="button"
            variant="outline"
            disabled={isSubmitting}
            onClick={() => setReview(false)}
          >
            Edit answers
          </Button>
        )}
        <Button
          type="submit"
          disabled={isSubmitting || targetLoading}
          data-testid="usage-limit-create"
        >
          {isSubmitting
            ? "Saving…"
            : review
              ? initialPolicy
                ? "Save changes"
                : "Save budget"
              : "Review budget"}
        </Button>
        {onCancel && (
          <Button
            type="button"
            variant="ghost"
            disabled={isSubmitting}
            onClick={onCancel}
          >
            Cancel
          </Button>
        )}
      </div>
    </form>
  );
}
