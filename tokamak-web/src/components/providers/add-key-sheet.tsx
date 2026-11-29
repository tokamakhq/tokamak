import { useMemo, useState } from "react";
import { ArrowRight, Check, CircleCheck, CircleX, Zap } from "lucide-react";
import {
  Button,
  Checkbox,
  Input,
  Label,
  Sheet,
  SheetContent,
  SheetDescription,
  SheetHeader,
  SheetTitle,
  ToggleGroup,
  ToggleGroupItem,
  toast,
} from "@tokamak/ui";
import { formatInt } from "@tokamak/analytics";

import {
  byokService,
  type ByokSettings,
  type ByokTemplate,
  type DiscoverResult,
  type ProviderCredential,
  type ProviderKind,
} from "@/services/byok-service";
import { cn } from "@/lib/utils";
import { errorMessage } from "./byok-hooks";
import {
  ADDABLE_KINDS,
  accessPill,
  formatInOut,
  kindAllowed,
  kindMeta,
  mappingsFor,
  matchingPreset,
  modelTail,
  nextSortOrder,
  pctToBps,
  presetSelection,
  selectable,
  customMappingError,
  withCustomMappings,
  type CustomMappingRow,
  type SelectionPreset,
} from "./byok-model";
import { Callout, Cell, DataTable, ModelCell, Pill, RadioCard, Row, Stepper } from "./byok-ui";
import { CustomMappingEditor } from "./custom-mapping";

const STEPS = ["Provider", "Key", "Models", "Routing"];

interface Props {
  open: boolean;
  initialKind?: ProviderKind;
  onOpenChange: (open: boolean) => void;
  orgName?: string;
  settings?: ByokSettings;
  templates: ByokTemplate[];
  existing: ProviderCredential[];
  canManagePrices: boolean;
  onCreated: () => void;
}

/**
 * Add provider key: provider and secret (with a live probe that writes no
 * usage), then which template models the key serves, then routing and the
 * starting internal price. The wizard's state — the pasted secret included —
 * lives inside the sheet's content and is dropped when the sheet closes.
 */
export function AddKeySheet({ open, onOpenChange, ...rest }: Props) {
  // The wizard mounts per opening, so a closed sheet holds no secret and the
  // next opening starts at the first step.
  return (
    <Sheet open={open} onOpenChange={onOpenChange}>
      {open && <Wizard {...rest} onCancel={() => onOpenChange(false)} />}
    </Sheet>
  );
}

function Wizard({ initialKind, orgName, settings, templates, existing, canManagePrices, onCreated, onCancel }: Omit<Props, "open" | "onOpenChange"> & { onCancel: () => void }) {
  const firstKind = initialKind ?? ADDABLE_KINDS.find((k) => kindAllowed(k, settings?.allowed_kinds)) ?? "anthropic";
  const [step, setStep] = useState<1 | 2 | 3>(1);
  const [kind, setKind] = useState<ProviderKind>(firstKind);
  const defaultAlias = (k: ProviderKind) => `${orgName ? `${orgName} ` : ""}${kindMeta(k).label}`;
  const [alias, setAlias] = useState(() => defaultAlias(firstKind));
  const [aliasTouched, setAliasTouched] = useState(false);
  const [secret, setSecret] = useState("");
  const [discovery, setDiscovery] = useState<DiscoverResult | null>(null);
  const [discovering, setDiscovering] = useState(false);
  const [discoverError, setDiscoverError] = useState<string | null>(null);
  const [selected, setSelected] = useState<Set<string>>(new Set());
  const [customRows, setCustomRows] = useState<CustomMappingRow[]>([]);
  const [pinned, setPinned] = useState(false);
  const [priority, setPriority] = useState(() => String(nextSortOrder(existing)));
  const [priceMode, setPriceMode] = useState<"list" | "discount">("list");
  const [discountPct, setDiscountPct] = useState("20");
  const [saving, setSaving] = useState(false);

  const meta = kindMeta(kind);
  const template = templates.find((t) => t.kind === kind);
  const endpoint = template?.endpoint || meta.endpoint;
  const models = useMemo(() => discovery?.models ?? [], [discovery]);
  const preset = matchingPreset(models, selected);
  const mappings = withCustomMappings(mappingsFor(models, selected), customRows);
  const selectedCount = mappings.filter((m) => m.enabled).length;
  const customValid = customRows.every((r) => customMappingError(kind, r) === null);
  const discountBps = priceMode === "discount" ? pctToBps(discountPct) : null;
  const priorityValid = /^\d{1,4}$/.test(priority.trim());

  const goTo = (next: 1 | 2 | 3) => setStep(next);
  const changeKind = (next: ProviderKind) => {
    setKind(next);
    setDiscovery(null);
    setDiscoverError(null);
    setCustomRows([]);
    if (!aliasTouched) setAlias(defaultAlias(next));
  };
  const discover = async () => {
    if (!secret.trim()) return;
    setDiscovering(true);
    setDiscoverError(null);
    try {
      const result = await byokService.discover(kind, secret.trim());
      setDiscovery(result);
      setSelected(presetSelection(result.models, "recommended"));
    } catch (err) {
      setDiscovery(null);
      setDiscoverError(errorMessage(err, "The key could not be tested."));
    } finally {
      setDiscovering(false);
    }
  };
  const toggle = (id: string, on: boolean) =>
    setSelected((prev) => {
      const next = new Set(prev);
      if (on) next.add(id);
      else next.delete(id);
      return next;
    });

  const save = async () => {
    if (!discovery) return;
    setSaving(true);
    try {
      await byokService.createCredential({
        kind,
        alias: alias.trim(),
        api_key: secret.trim(),
        pinned,
        sort_order: Number(priority.trim()),
        models: mappings,
      });
      setSecret("");
      if (discountBps !== null) {
        if (!canManagePrices) {
          toast.warning("Key added. Internal prices need the model price permission, so the discount was not applied.");
        } else {
          try {
            await byokService.bulkDiscount(discountBps, kind);
          } catch (err) {
            toast.error(`Key added, but the discount was not applied: ${errorMessage(err, "request failed")}`);
          }
        }
      }
      toast.success(`${alias.trim()} added`);
      onCreated();
    } catch (err) {
      toast.error(errorMessage(err, "The key could not be added."));
    } finally {
      setSaving(false);
    }
  };

  const descriptions = {
    1: `Connect your own ${meta.label} account${orgName ? ` to ${orgName}` : ""}.`,
    2: "Choose which Tokamak models this key serves.",
    3: `Decide how ${orgName ?? "your organization"} uses this key.`,
  } as const;

  return (
    <SheetContent className={cn("w-full gap-0 p-0", step === 2 ? "sm:max-w-[880px]" : "sm:max-w-[640px]")} data-testid="byok-add-key-sheet">
      <SheetHeader className="border-b border-border px-5 py-4">
        <SheetTitle>Add provider key</SheetTitle>
        <SheetDescription>{descriptions[step]}</SheetDescription>
      </SheetHeader>
      <div className="flex-1 space-y-5 overflow-y-auto px-5 py-5">
        <Stepper steps={STEPS} current={step} />

        {step === 1 && (
          <>
            <fieldset className="space-y-1.5">
              <legend className="mb-1.5 text-xs font-medium">Provider</legend>
              <div className="grid grid-cols-1 gap-3 sm:grid-cols-3">
                {ADDABLE_KINDS.map((k) => (
                  <RadioCard
                    key={k}
                    name="byok-kind"
                    value={k}
                    checked={kind === k}
                    disabled={!kindAllowed(k, settings?.allowed_kinds)}
                    onSelect={(v) => changeKind(v)}
                    title={kindMeta(k).label}
                    description={kindAllowed(k, settings?.allowed_kinds) ? kindMeta(k).host : "Not allowed for this organization"}
                    data-testid={`byok-kind-${k}`}
                  />
                ))}
                <RadioCard name="byok-kind" value="google" checked={false} disabled onSelect={() => undefined} title="Google" description="Coming soon" />
              </div>
            </fieldset>
            <div className="space-y-1.5">
              <Label htmlFor="byok-alias" className="text-xs">Name</Label>
              <Input
                id="byok-alias"
                value={alias}
                maxLength={80}
                onChange={(e) => {
                  setAlias(e.target.value);
                  setAliasTouched(true);
                }}
                data-testid="byok-alias"
              />
              <p className="text-xs text-muted-foreground">Shown in analytics and the key list.</p>
            </div>
            <div className="space-y-1.5">
              <Label htmlFor="byok-secret" className="text-xs">API key</Label>
              <Input
                id="byok-secret"
                type="password"
                autoComplete="new-password"
                spellCheck={false}
                className="font-mono text-xs"
                placeholder={kind === "anthropic" ? "sk-ant-…" : "sk-proj-…"}
                value={secret}
                onChange={(e) => {
                  setSecret(e.target.value);
                  setDiscovery(null);
                  setDiscoverError(null);
                }}
                data-testid="byok-secret"
              />
              <p className="text-xs text-muted-foreground">
                Write-only. After saving you will only see its first and last characters. Sent only to {endpoint || `the ${meta.label} API`}.
              </p>
            </div>
            {discovery ? (
              <ProbeBox discovery={discovery} testing={discovering} onTest={() => void discover()} />
            ) : discoverError ? (
              <Callout tone="danger" title="The key could not be tested" actions={<Button size="sm" variant="outline" disabled={discovering} onClick={() => void discover()}><Zap aria-hidden /> Test again</Button>}>
                {discoverError}
              </Callout>
            ) : (
              <div className="flex items-center justify-between gap-3 rounded-lg border border-dashed p-3">
                <p className="text-xs text-muted-foreground">Test the key before choosing models. The probe lists the models this key can reach and writes no usage.</p>
                <Button size="sm" variant="outline" disabled={!secret.trim() || discovering} onClick={() => void discover()} data-testid="byok-discover">
                  <Zap aria-hidden /> {discovering ? "Testing…" : "Test"}
                </Button>
              </div>
            )}
          </>
        )}

        {step === 2 && discovery && (
          <>
            <div className="flex flex-wrap items-start justify-between gap-3">
              <div className="min-w-0">
                <p className="text-sm font-semibold">
                  {meta.label} template <span className="font-mono text-xs text-muted-foreground">{discovery.template_version}</span>
                </p>
                <p className="text-xs text-muted-foreground">Your key is mapped onto Tokamak model ids, so routing, the auto-router, access policies and tokamak launch keep working.</p>
              </div>
              <ToggleGroup
                type="single"
                variant="segmented"
                size="sm"
                value={preset}
                onValueChange={(v) => v && setSelected(presetSelection(models, v as SelectionPreset))}
                aria-label="Select models"
              >
                <ToggleGroupItem value="recommended">Recommended</ToggleGroupItem>
                <ToggleGroupItem value="all">All</ToggleGroupItem>
                <ToggleGroupItem value="none">None</ToggleGroupItem>
              </ToggleGroup>
            </div>
            <div className="rounded-xl border border-border bg-card">
              <DataTable
                data-testid="byok-wizard-models"
                head={[{ label: <span className="sr-only">Enabled</span> }, { label: "Tokamak model" }, { label: "Sent upstream as" }, { label: "Access" }, { label: "List in / out per 1M", right: true }]}
              >
                {models.map((m) => {
                  const access = accessPill(m.access);
                  const can = selectable(m);
                  return (
                    <Row key={m.model_public_id}>
                      <Cell>
                        <Checkbox
                          aria-label={`Serve ${m.model_public_id} with this key`}
                          checked={can && selected.has(m.model_public_id)}
                          disabled={!can}
                          onCheckedChange={(v) => toggle(m.model_public_id, v === true)}
                        />
                      </Cell>
                      <Cell><ModelCell name={modelTail(m.model_public_id)} sub={m.model_public_id} /></Cell>
                      <Cell><span className="whitespace-nowrap font-mono text-xs">{m.upstream_model_id}</span></Cell>
                      <Cell><span title={m.access_detail ?? undefined}><Pill tone={access.tone} dot={m.access !== "unlisted"}>{access.label}</Pill></span></Cell>
                      <Cell right className="whitespace-nowrap">{formatInOut(m.list_price)}</Cell>
                    </Row>
                  );
                })}
              </DataTable>
              {models.length === 0 && <p className="p-4 text-sm text-muted-foreground">The template has no models this key can serve.</p>}
            </div>
            <CustomMappingEditor kind={kind} rows={customRows} onChange={setCustomRows} />
            <ClientDefaults discovery={discovery} />
          </>
        )}

        {step === 3 && discovery && (
          <>
            <fieldset className="space-y-2">
              <legend className="mb-1.5 text-xs font-medium">When this key can't serve a request</legend>
              <RadioCard
                name="byok-pinned"
                value="fallback"
                checked={!pinned}
                onSelect={() => setPinned(false)}
                title="Fall back to Tokamak (default)"
                description={settings && !settings.allow_fallback ? "Tokamak fallback is switched off for this organization, so a failure returns 503." : "One retry on Tokamak capacity, charged at list price and tagged “fallback” in analytics."}
              />
              <RadioCard
                name="byok-pinned"
                value="pinned"
                checked={pinned}
                onSelect={() => setPinned(true)}
                title="Always use this key"
                description={`Pin the provider: no fallback for any ${meta.label} request, even ones another key was serving. Fails with 503.`}
                data-testid="byok-pin"
              />
            </fieldset>
            <div className="space-y-1.5">
              <Label htmlFor="byok-priority" className="text-xs">Priority</Label>
              <Input id="byok-priority" inputMode="numeric" className="w-[90px]" value={priority} onChange={(e) => setPriority(e.target.value)} aria-invalid={!priorityValid} />
              <p className="text-xs text-muted-foreground">Lower runs first when several keys cover the same model.</p>
            </div>
            <fieldset className="space-y-2">
              <legend className="mb-1.5 text-xs font-medium">Internal price for these models</legend>
              <RadioCard name="byok-price" value="list" checked={priceMode === "list"} onSelect={() => setPriceMode("list")} title="Tokamak list price" description="Recommended to start. Change per model later under Models & prices." />
              <RadioCard
                name="byok-price"
                value="discount"
                checked={priceMode === "discount"}
                onSelect={() => setPriceMode("discount")}
                title="Discount on list price"
                description={`E.g. your committed-spend discount with ${meta.label}. Applied to every ${meta.label} model your keys serve.`}
                data-testid="byok-price-discount"
              />
              {priceMode === "discount" && (
                <div className="flex items-center gap-2 pl-7">
                  <Input aria-label="Discount percent" inputMode="decimal" className="w-[90px]" value={discountPct} onChange={(e) => setDiscountPct(e.target.value)} aria-invalid={discountBps === null} />
                  <span className="text-sm text-muted-foreground">% off list</span>
                  {!canManagePrices && <span className="text-xs text-warning">Needs the model price permission.</span>}
                </div>
              )}
            </fieldset>
            <div className="rounded-lg border bg-muted/20 p-4">
              <p className="mb-2 text-sm font-semibold">Review</p>
              <dl className="grid grid-cols-[120px_1fr] gap-x-4 gap-y-2 text-[13px]">
                <dt className="text-muted-foreground">Key</dt>
                <dd>{alias.trim()} · {meta.label}</dd>
                <dt className="text-muted-foreground">Models</dt>
                <dd>{selectedCount} Tokamak {selectedCount === 1 ? "model" : "models"}</dd>
                <dt className="text-muted-foreground">Billing</dt>
                <dd>
                  <b>$0.00</b> charged for requests this key serves{settings && settings.fee_bps > 0 ? ` (plus a ${(settings.fee_bps / 100).toLocaleString("en-US")}% platform fee)` : ""} · internal price = {discountBps !== null ? `list − ${discountPct.trim()}%` : "list"}
                </dd>
                <dt className="text-muted-foreground">Fallback</dt>
                <dd>{pinned || (settings && !settings.allow_fallback) ? "None — requests fail with 503 when this key can't serve them" : "Charged at list price from your Tokamak credit"}</dd>
              </dl>
            </div>
          </>
        )}
      </div>
      <div className="flex items-center justify-between gap-2 border-t border-border px-5 py-3">
        <Button variant="ghost" onClick={onCancel}>Cancel</Button>
        <div className="flex items-center gap-2">
          {step === 2 && <span className="text-xs text-muted-foreground">{selectedCount} of {models.length + customRows.filter((r) => r.model_public_id.trim() && !models.some((m) => m.model_public_id === r.model_public_id.trim())).length} selected</span>}
          {step > 1 && <Button variant="outline" onClick={() => goTo((step - 1) as 1 | 2)}>Back</Button>}
          {step === 1 && (
            <Button disabled={!discovery?.probe.ok || !alias.trim()} onClick={() => goTo(2)} data-testid="byok-continue-models">
              <ArrowRight aria-hidden /> Continue — choose models
            </Button>
          )}
          {step === 2 && (
            <Button disabled={selectedCount === 0 || !customValid} onClick={() => goTo(3)} data-testid="byok-continue-routing">
              <ArrowRight aria-hidden /> Continue — routing
            </Button>
          )}
          {step === 3 && (
            <Button disabled={saving || !priorityValid || (priceMode === "discount" && discountBps === null)} onClick={() => void save()} data-testid="byok-save-key">
              <Check aria-hidden /> {saving ? "Saving…" : "Save and start routing"}
            </Button>
          )}
        </div>
      </div>
    </SheetContent>
  );
}

function ProbeBox({ discovery, testing, onTest }: { discovery: DiscoverResult; testing: boolean; onTest: () => void }) {
  const { probe } = discovery;
  const listed = discovery.models.filter((m) => m.access !== "unlisted").length;
  const color = probe.ok ? "var(--success)" : "var(--destructive)";
  const Icon = probe.ok ? CircleCheck : CircleX;
  return (
    <div
      className="flex items-center gap-3 rounded-lg border p-3"
      style={{ borderColor: `color-mix(in srgb, ${color} 40%, transparent)`, background: `color-mix(in srgb, ${color} 7%, transparent)` }}
      data-testid="byok-probe"
      role="status"
    >
      <Icon className="size-[18px] shrink-0" style={{ color }} aria-hidden />
      <div className="min-w-0 flex-1">
        <p className="text-sm font-semibold">{probe.ok ? `Key works · ${formatInt(probe.latency_ms)} ms` : "The provider rejected this key"}</p>
        <p className="text-xs text-muted-foreground">
          {probe.ok
            ? [probe.account_label, `${listed} ${listed === 1 ? "model" : "models"} listed`, "probe wrote no usage"].filter(Boolean).join(" · ")
            : probe.reason || "Check the key and try again."}
        </p>
      </div>
      <Button size="sm" variant="outline" disabled={testing} onClick={onTest}><Zap aria-hidden /> {testing ? "Testing…" : "Test again"}</Button>
    </div>
  );
}

function ClientDefaults({ discovery }: { discovery: DiscoverResult }) {
  const d = discovery.client_defaults;
  const rows: [string, string | undefined][] = [
    ["Claude Code · Opus", d.opus],
    ["Claude Code · Sonnet", d.sonnet],
    ["Claude Code · Haiku", d.haiku],
    ["1M context alias", d.one_m_alias],
    ["Codex default", d.codex],
  ];
  const present = rows.filter(([, v]) => v);
  if (present.length === 0) return null;
  return (
    <div className="rounded-lg border p-3" data-testid="byok-client-defaults">
      <p className="mb-2 text-xs font-semibold uppercase tracking-wide text-muted-foreground">Client defaults from this template</p>
      <dl className="grid grid-cols-[150px_1fr] gap-x-4 gap-y-2 text-[13px]">
        {present.map(([label, value]) => (
          <div key={label} className="contents">
            <dt className="text-muted-foreground">{label}</dt>
            <dd className="font-mono text-xs">{value}</dd>
          </div>
        ))}
      </dl>
    </div>
  );
}
