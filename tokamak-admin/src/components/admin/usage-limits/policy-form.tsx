import { useEffect, useMemo, useState } from "react";
import { useForm } from "react-hook-form";
import { zodResolver } from "@hookform/resolvers/zod";
import { Loader2, Plus, Settings2 } from "lucide-react";
import {
  Badge,
  Button,
  Input,
  Label,
  Select,
  SelectContent,
  SelectItem,
  SelectTrigger,
  SelectValue,
  Switch,
  Textarea,
  ToggleGroup,
  ToggleGroupItem,
  toast,
} from "@tokamak/ui";
import {
  UsageLimitClampError,
  type UsageLimitScopedService,
} from "@/services/usage-limits-service";
import {
  applyClampViolations,
  policyFormSchema,
  type PolicyFormValues,
} from "./policy-form-schema";
import { EffectiveLimitsPreview } from "./effective-limits-preview";
import {
  matchEffectiveGroup,
  useEffectiveLimits,
} from "./use-effective-limits";
import { ScopeTargetPicker } from "./scope-target-picker";
import {
  defaultFormValues,
  filterLabel,
  formatCount,
  formatDimensionLimit,
  formatWindow,
  formPreviewPolicy,
  limitLabel,
  policyScope,
  scopeKindLabels,
  templatesForScopes,
  toPayload,
  type ScopeLabelMap,
  type ScopeTargetLoader,
  type ScopeTargetOption,
  type UsageLimitTemplate,
} from "./shared";

type CreateMode = "simple" | "advanced";

type PolicyFormProps = {
  service: UsageLimitScopedService;
  loadScopeTargets: ScopeTargetLoader;
  scopeLabels: ScopeLabelMap;
  onSaved: () => Promise<void> | void;
  /** Locks scope_kind/scope_id when a surface pre-selects its scope. */
  initialScope?: { kind: UsageLimitScopeKind; id?: string };
};

function FieldError({ message }: { message?: string }) {
  if (!message) return null;
  return (
    <p className="text-xs text-destructive" data-testid="usage-limit-field-error">
      {message}
    </p>
  );
}

export function PolicyForm({
  service,
  loadScopeTargets,
  scopeLabels,
  onSaved,
  initialScope,
}: PolicyFormProps) {
  const templates = useMemo(
    () => templatesForScopes(service.allowedScopes),
    [service],
  );
  const defaultScopeKind =
    initialScope?.kind ??
    (service.allowedScopes.includes("platform")
      ? "platform"
      : service.allowedScopes[0]);
  const baseValues = useMemo<PolicyFormValues>(
    () => ({
      ...defaultFormValues,
      scope_kind: defaultScopeKind,
      scope_id: initialScope?.id ?? "",
    }),
    [defaultScopeKind, initialScope?.id],
  );

  const [createMode, setCreateMode] = useState<CreateMode>("simple");
  const [selectedTemplateID, setSelectedTemplateID] = useState<string | null>(
    null,
  );
  const [scopeSearch, setScopeSearch] = useState("");
  const [scopeOptions, setScopeOptions] = useState<ScopeTargetOption[]>([]);
  const [isScopeTargetLoading, setIsScopeTargetLoading] = useState(false);
  const [scopeTargetError, setScopeTargetError] = useState<string | null>(null);

  const form = useForm<PolicyFormValues>({
    resolver: zodResolver(policyFormSchema),
    defaultValues: baseValues,
    mode: "onSubmit",
  });
  const values = form.watch();
  const { errors, isSubmitting } = form.formState;

  const previewPolicy = useMemo(() => formPreviewPolicy(values), [values]);
  const { result: effective, isLoading: isEffectiveLoading } =
    useEffectiveLimits(service, values.scope_kind, values.scope_id);
  const effectiveGroup = useMemo(
    () =>
      matchEffectiveGroup(
        effective,
        values.provider,
        values.model,
        values.source,
      ),
    [effective, values.provider, values.model, values.source],
  );

  const inheritedPlaceholder = useMemo(() => {
    const byDimension = new Map(
      (effectiveGroup?.dimensions ?? []).map((dimension) => [
        dimension.dimension,
        dimension,
      ]),
    );
    return (dimension: UsageLimitDimension, fallback: string): string => {
      const inherited = byDimension.get(dimension);
      if (!inherited) return fallback;
      return `≤ ${formatDimensionLimit(dimension, inherited.limit)} / ${formatWindow(
        inherited.window_seconds,
      )} (${scopeKindLabels[inherited.source_scope_kind]})`;
    };
  }, [effectiveGroup]);

  // Debounced scope-target search, mirroring the original implementation.
  useEffect(() => {
    if (values.scope_kind === "platform") {
      setScopeOptions([]);
      setIsScopeTargetLoading(false);
      setScopeTargetError(null);
      return;
    }
    let cancelled = false;
    setIsScopeTargetLoading(true);
    setScopeTargetError(null);
    const timeoutID = window.setTimeout(() => {
      loadScopeTargets(values.scope_kind, scopeSearch)
        .then((options) => {
          if (!cancelled) setScopeOptions(options);
        })
        .catch((error) => {
          if (cancelled) return;
          setScopeOptions([]);
          setScopeTargetError(
            error instanceof Error
              ? error.message
              : `Failed to load ${values.scope_kind} targets`,
          );
        })
        .finally(() => {
          if (!cancelled) setIsScopeTargetLoading(false);
        });
    }, 200);
    return () => {
      cancelled = true;
      window.clearTimeout(timeoutID);
    };
  }, [values.scope_kind, scopeSearch, loadScopeTargets]);

  function applyTemplate(template: UsageLimitTemplate) {
    setSelectedTemplateID(template.id);
    setScopeSearch("");
    setScopeOptions([]);
    const templateScope =
      (template.values.scope_kind ?? defaultScopeKind) as UsageLimitScopeKind;
    const scopeKind = service.allowedScopes.includes(templateScope)
      ? templateScope
      : defaultScopeKind;
    const keepScopeID =
      initialScope?.kind === scopeKind
        ? (initialScope.id ?? "")
        : form.getValues("scope_kind") === scopeKind
          ? form.getValues("scope_id")
          : "";
    form.reset({
      ...baseValues,
      ...template.values,
      scope_kind: scopeKind,
      scope_id: scopeKind === "platform" ? "" : keepScopeID,
    });
  }

  function updateScopeKind(value: string) {
    if (
      value !== "platform" &&
      value !== "organization" &&
      value !== "user"
    ) {
      return;
    }
    setScopeSearch("");
    setScopeOptions([]);
    form.setValue("scope_kind", value, { shouldValidate: false });
    form.setValue(
      "scope_id",
      initialScope?.kind === value ? (initialScope.id ?? "") : "",
    );
    form.clearErrors("scope_id");
  }

  function selectScopeTarget(value: string) {
    const option = scopeOptions.find((item) => item.value === value);
    form.setValue("scope_id", value, { shouldValidate: false });
    form.clearErrors("scope_id");
    if (option) {
      setScopeSearch(option.label);
    }
  }

  async function onSubmit(formValues: PolicyFormValues) {
    try {
      const result = await service.createPolicy(toPayload(formValues));
      const exceeding = result.warnings?.children_exceeding?.length ?? 0;
      if (exceeding > 0) {
        toast.warning(
          `Created — but ${exceeding} existing child ${
            exceeding === 1 ? "policy" : "policies"
          } exceed this limit and are now capped by it`,
        );
      } else {
        toast.success("Usage limit created");
      }
      form.reset(baseValues);
      setSelectedTemplateID(null);
      setScopeSearch("");
      setScopeOptions([]);
      await onSaved();
    } catch (error) {
      if (error instanceof UsageLimitClampError) {
        applyClampViolations(error.violations, form.setError);
        toast.error("Limit exceeds a parent policy — see the highlighted fields");
        return;
      }
      toast.error(
        error instanceof Error ? error.message : "Failed to create limit",
      );
    }
  }

  const scopeSelectItems = service.allowedScopes.map((scope) => (
    <SelectItem key={scope} value={scope}>
      {scopeKindLabels[scope]}
    </SelectItem>
  ));
  const scopeKindLocked = Boolean(initialScope) && service.allowedScopes.length === 1;

  return (
    <form
      onSubmit={form.handleSubmit(onSubmit)}
      className="rounded-lg border bg-card p-5 space-y-4 h-fit"
      data-testid="usage-limit-create-form"
    >
      <div className="flex flex-wrap items-center justify-between gap-3">
        <div className="min-w-0">
          <h2 className="text-sm font-semibold">New policy</h2>
          <div className="mt-1 flex items-center gap-2 text-xs text-muted-foreground">
            <span>
              {templates.find((t) => t.id === selectedTemplateID)?.label ??
                "Custom policy"}
            </span>
            <Badge
              variant={
                values.enforcement_mode === "block" ? "default" : "outline"
              }
            >
              {values.enforcement_mode}
            </Badge>
          </div>
        </div>
        <ToggleGroup
          type="single"
          variant="segmented"
          size="xs"
          value={createMode}
          onValueChange={(value) => {
            if (value === "simple" || value === "advanced") {
              setCreateMode(value);
            }
          }}
          data-testid="usage-limit-create-mode"
        >
          <ToggleGroupItem value="simple">Simple</ToggleGroupItem>
          <ToggleGroupItem value="advanced">Advanced</ToggleGroupItem>
        </ToggleGroup>
      </div>

      {createMode === "simple" && templates.length > 0 && (
        <div className="grid grid-cols-1 gap-2">
          {templates.map((template) => {
            const Icon = template.icon;
            const selected = selectedTemplateID === template.id;
            return (
              <button
                key={template.id}
                type="button"
                data-testid={`usage-limit-template-${template.id}`}
                className={[
                  "flex items-center gap-3 rounded-md border px-3 py-2 text-left transition-colors",
                  selected
                    ? "border-primary bg-primary/10 text-foreground"
                    : "border-border bg-background/30 hover:bg-background/60",
                ].join(" ")}
                onClick={() => applyTemplate(template)}
              >
                <Icon className="h-4 w-4 text-primary" />
                <span className="min-w-0 flex-1">
                  <span className="block text-sm font-medium">
                    {template.label}
                  </span>
                  <span className="block truncate text-xs text-muted-foreground">
                    {template.badge}
                  </span>
                </span>
              </button>
            );
          })}
        </div>
      )}

      <div className="grid grid-cols-1 gap-3">
        <div className="space-y-1.5">
          <Label htmlFor="scope_kind">
            {createMode === "simple" ? "Apply to" : "Scope"}
          </Label>
          <Select
            value={values.scope_kind}
            onValueChange={updateScopeKind}
            disabled={scopeKindLocked}
          >
            <SelectTrigger
              id="scope_kind"
              className="w-full"
              data-testid={
                createMode === "simple"
                  ? "usage-limit-simple-scope"
                  : "usage-limit-scope"
              }
            >
              <SelectValue />
            </SelectTrigger>
            <SelectContent>{scopeSelectItems}</SelectContent>
          </Select>
        </div>
        <div className="space-y-1.5">
          <Label htmlFor="scope_target">Target</Label>
          <ScopeTargetPicker
            scopeKind={values.scope_kind}
            value={values.scope_id}
            options={scopeOptions}
            search={scopeSearch}
            isLoading={isScopeTargetLoading}
            error={scopeTargetError}
            onSearchChange={setScopeSearch}
            onValueChange={selectScopeTarget}
          />
          <FieldError message={errors.scope_id?.message} />
        </div>
      </div>

      <EffectiveLimitsPreview
        result={effective}
        isLoading={isEffectiveLoading}
        scopeKind={values.scope_kind}
      />

      {createMode === "simple" ? (
        <>
          <div className="grid grid-cols-2 gap-3">
            <div className="space-y-1.5">
              <Label htmlFor="limit_usd">Budget</Label>
              <Input
                id="limit_usd"
                inputMode="decimal"
                placeholder={inheritedPlaceholder("usd", "")}
                {...form.register("limit_usd")}
              />
              <FieldError message={errors.limit_usd?.message} />
            </div>
            <div className="space-y-1.5">
              <Label htmlFor="limit_requests">Requests</Label>
              <Input
                id="limit_requests"
                inputMode="numeric"
                placeholder={inheritedPlaceholder("requests", "Optional")}
                {...form.register("limit_requests")}
              />
              <FieldError message={errors.limit_requests?.message} />
            </div>
          </div>

          <div className="grid grid-cols-2 gap-3">
            <div className="space-y-1.5">
              <Label htmlFor="allocation">Sharing</Label>
              <Select
                value={values.allocation}
                onValueChange={(value: string) =>
                  form.setValue("allocation", value as UsageLimitAllocation)
                }
              >
                <SelectTrigger
                  id="allocation"
                  className="w-full"
                  data-testid="usage-limit-allocation"
                >
                  <SelectValue />
                </SelectTrigger>
                <SelectContent>
                  <SelectItem value="shared">Shared</SelectItem>
                  <SelectItem value="per_user">Per user</SelectItem>
                </SelectContent>
              </Select>
            </div>
            <div className="space-y-1.5">
              <Label htmlFor="enforcement_mode">Mode</Label>
              <Select
                value={values.enforcement_mode}
                onValueChange={(value: string) =>
                  form.setValue(
                    "enforcement_mode",
                    value as UsageLimitEnforcementMode,
                  )
                }
              >
                <SelectTrigger
                  id="enforcement_mode"
                  className="w-full"
                  data-testid="usage-limit-enforcement"
                >
                  <SelectValue />
                </SelectTrigger>
                <SelectContent>
                  <SelectItem value="observe">Observe</SelectItem>
                  <SelectItem value="block">Block</SelectItem>
                </SelectContent>
              </Select>
            </div>
          </div>

          <div className="border-t pt-3">
            <div className="mb-2 flex items-center gap-2 text-sm font-medium">
              <Settings2 className="h-4 w-4 text-muted-foreground" />
              Policy preview
            </div>
            <dl className="grid grid-cols-2 gap-x-3 gap-y-2 text-xs">
              <dt className="text-muted-foreground">Target</dt>
              <dd className="text-right font-medium">
                {policyScope(previewPolicy, scopeLabels)}
              </dd>
              <dt className="text-muted-foreground">Limit</dt>
              <dd className="text-right font-medium">
                {limitLabel(previewPolicy) || "-"}
              </dd>
              <dt className="text-muted-foreground">Traffic</dt>
              <dd className="text-right font-medium">
                {filterLabel(previewPolicy)}
              </dd>
              <dt className="text-muted-foreground">Window</dt>
              <dd className="text-right font-medium">
                {formatCount(previewPolicy.window_seconds)}s
              </dd>
            </dl>
          </div>
        </>
      ) : (
        <>
          <div className="grid grid-cols-2 gap-3">
            <div className="space-y-1.5">
              <Label htmlFor="allocation">Allocation</Label>
              <Select
                value={values.allocation}
                onValueChange={(value: string) =>
                  form.setValue("allocation", value as UsageLimitAllocation)
                }
              >
                <SelectTrigger
                  id="allocation"
                  className="w-full"
                  data-testid="usage-limit-allocation"
                >
                  <SelectValue />
                </SelectTrigger>
                <SelectContent>
                  <SelectItem value="shared">Shared</SelectItem>
                  <SelectItem value="per_user">Per user</SelectItem>
                </SelectContent>
              </Select>
            </div>
            <div className="space-y-1.5">
              <Label htmlFor="window_seconds">Window seconds</Label>
              <Input
                id="window_seconds"
                inputMode="numeric"
                {...form.register("window_seconds")}
              />
              <FieldError message={errors.window_seconds?.message} />
            </div>
          </div>

          <div className="grid grid-cols-3 gap-3">
            <div className="space-y-1.5">
              <Label htmlFor="limit_usd">USD</Label>
              <Input
                id="limit_usd"
                inputMode="decimal"
                placeholder={inheritedPlaceholder("usd", "25")}
                {...form.register("limit_usd")}
              />
              <FieldError message={errors.limit_usd?.message} />
            </div>
            <div className="space-y-1.5">
              <Label htmlFor="limit_requests">Requests</Label>
              <Input
                id="limit_requests"
                inputMode="numeric"
                placeholder={inheritedPlaceholder("requests", "100")}
                {...form.register("limit_requests")}
              />
              <FieldError message={errors.limit_requests?.message} />
            </div>
            <div className="space-y-1.5">
              <Label htmlFor="limit_total_tokens">Tokens</Label>
              <Input
                id="limit_total_tokens"
                inputMode="numeric"
                placeholder={inheritedPlaceholder("total_tokens", "500000")}
                {...form.register("limit_total_tokens")}
              />
              <FieldError message={errors.limit_total_tokens?.message} />
            </div>
          </div>

          <div className="grid grid-cols-3 gap-3">
            <div className="space-y-1.5">
              <Label htmlFor="provider">Provider</Label>
              <Input id="provider" {...form.register("provider")} />
            </div>
            <div className="space-y-1.5">
              <Label htmlFor="model">Model</Label>
              <Input id="model" {...form.register("model")} />
            </div>
            <div className="space-y-1.5">
              <Label htmlFor="source">Source</Label>
              <Select
                value={values.source}
                onValueChange={(value: string) =>
                  form.setValue(
                    "source",
                    value as PolicyFormValues["source"],
                  )
                }
              >
                <SelectTrigger
                  id="source"
                  className="w-full"
                  data-testid="usage-limit-source"
                >
                  <SelectValue />
                </SelectTrigger>
                <SelectContent>
                  <SelectItem value="any">Any</SelectItem>
                  <SelectItem value="proxy">Proxy</SelectItem>
                  <SelectItem value="otlp">OTLP</SelectItem>
                </SelectContent>
              </Select>
            </div>
          </div>

          <div className="space-y-1.5">
            <Label htmlFor="description">Description</Label>
            <Textarea
              id="description"
              rows={3}
              {...form.register("description")}
            />
          </div>

          <div className="flex items-center justify-between gap-3">
            <div className="flex items-center gap-2">
              <Switch
                checked={values.enabled}
                onCheckedChange={(checked: boolean) =>
                  form.setValue("enabled", checked)
                }
              />
              <span className="text-sm text-muted-foreground">Enabled</span>
            </div>
            <Select
              value={values.enforcement_mode}
              onValueChange={(value: string) =>
                form.setValue(
                  "enforcement_mode",
                  value as UsageLimitEnforcementMode,
                )
              }
            >
              <SelectTrigger
                className="w-[132px]"
                data-testid="usage-limit-enforcement"
              >
                <SelectValue />
              </SelectTrigger>
              <SelectContent>
                <SelectItem value="observe">Observe</SelectItem>
                <SelectItem value="block">Block</SelectItem>
              </SelectContent>
            </Select>
          </div>
        </>
      )}

      <Button
        type="submit"
        className="w-full"
        disabled={isSubmitting}
        data-testid="usage-limit-create"
      >
        {isSubmitting ? (
          <Loader2 className="h-4 w-4 animate-spin" />
        ) : (
          <Plus className="h-4 w-4" />
        )}
        Create
      </Button>
    </form>
  );
}
