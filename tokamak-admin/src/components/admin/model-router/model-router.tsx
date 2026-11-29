import { useCallback, useEffect, useMemo, useState } from "react";
import { Loader2, Pencil, Plus, RefreshCw, Route as RouteIcon, Trash2 } from "lucide-react";
import {
  Alert,
  AlertDescription,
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
  PageHeader,
  SectionCard,
  Select,
  SelectContent,
  SelectItem,
  SelectTrigger,
  SelectValue,
  toast,
} from "@tokamak/ui";
import { platformOrganizationsService, providerModelService, type PlatformOrganization } from "@/services/admin-service";
import {
  draftFromDefaults,
  modelRouterService,
  policyInput,
  type ModelRouterPolicy,
  type ModelRouterPolicyInput,
  type ModelRouterPolicyList,
} from "@/services/model-router-service";
import { fetchAllPages } from "@/lib/fetch-all-pages";
import { PolicyEditor } from "./policy-editor";
import { RoutePreview } from "./route-preview";
import { RoutingQuality } from "./routing-quality";

type EditTarget = { kind: "platform" } | { kind: "organization"; id: number; name: string };

const PAGE_LIMIT = 100;
const MAX_PAGES = 50;

async function loadModelOptions(): Promise<{ models: string[]; classifiers: string[] }> {
  const models = new Set<string>();
  const classifiers = new Set<string>();
  const rows = await fetchAllPages(
    (offset, limit) => providerModelService.listProviderModels({ limit, offset }),
    { limit: PAGE_LIMIT, maxPages: MAX_PAGES },
  );
  for (const pm of rows) {
    const isClassifier = pm.provider_vendor === "jev" || pm.model_public_id.startsWith("jev/");
    (isClassifier ? classifiers : models).add(pm.model_public_id);
  }
  return { models: [...models].sort(), classifiers: [...classifiers].sort() };
}

interface PageData {
  list: ModelRouterPolicyList;
  orgs: PlatformOrganization[];
  options: { models: string[]; classifiers: string[] };
}

// fetchPageData reads everything the page shows. The organization and model
// lists only feed pickers, so their failures degrade to empty lists.
async function fetchPageData(): Promise<PageData> {
  const [list, orgList, options] = await Promise.all([
    modelRouterService.list(),
    platformOrganizationsService.list(false).catch(() => ({ data: [] as PlatformOrganization[] })),
    loadModelOptions().catch(() => ({ models: [] as string[], classifiers: [] as string[] })),
  ]);
  return { list, orgs: orgList.data ?? [], options };
}

function PolicySummary({ policy }: { policy: ModelRouterPolicy }) {
  return (
    <div className="space-y-3 text-sm">
      <div className="flex flex-wrap gap-2">
        {policy.enabled ? <Badge>Serving tokamak/auto</Badge> : <Badge variant="secondary">Off</Badge>}
        <Badge variant="outline" className="font-mono">
          {policy.classifier_model}
        </Badge>
        <Badge variant="outline">floor {policy.min_confidence}</Badge>
        <Badge variant="outline">{policy.classifier_timeout_ms} ms</Badge>
        <Badge variant="outline">fallback {policy.fallback_tier || "strongest"}</Badge>
        {policy.tasks.length > 0 && <Badge variant="outline">{policy.tasks.length} kinds of work</Badge>}
        {policy.prefer_native_api && <Badge variant="outline">native API first</Badge>}
        {policy.escalate_on_correction && <Badge variant="outline">escalates on correction</Badge>}
        {policy.sticky_min_context_tokens > 0 && (
          <Badge variant="outline">sticky from {Math.round(policy.sticky_min_context_tokens / 1000)}K tokens</Badge>
        )}
        <span className="text-xs text-muted-foreground self-center">v{policy.version}</span>
      </div>
      <ol className="space-y-2">
        {policy.tiers.map((t, i) => (
          <li key={t.name} className="rounded-md border p-2.5">
            <div className="flex items-baseline gap-2">
              <span className="text-xs text-muted-foreground">{i + 1}</span>
              <span className="font-mono font-semibold">{t.name}</span>
              <span className="font-mono text-xs text-muted-foreground truncate">{t.models.join(" → ")}</span>
            </div>
            <p className="text-xs text-muted-foreground mt-1">{t.description}</p>
            {t.strengths && Object.keys(t.strengths).length > 0 && (
              <ul className="mt-1.5 space-y-0.5 text-xs">
                {t.models
                  .filter((m) => (t.strengths?.[m] ?? []).length > 0)
                  .map((m) => (
                    <li key={m} className="flex flex-wrap items-center gap-1">
                      <span className="font-mono text-muted-foreground">{m}</span>
                      {t.strengths?.[m]?.map((k) => (
                        <Badge key={k} variant="secondary" className="px-1.5 py-0 text-[10px]">
                          {k}
                        </Badge>
                      ))}
                    </li>
                  ))}
              </ul>
            )}
          </li>
        ))}
      </ol>
    </div>
  );
}

// ModelRouter is the console page for `tokamak/auto`: the platform policy,
// per-organization overrides, and a preview that runs the classifier on a
// sample conversation.
export function ModelRouter() {
  const [data, setData] = useState<ModelRouterPolicyList | null>(null);
  const [orgs, setOrgs] = useState<PlatformOrganization[]>([]);
  const [options, setOptions] = useState<{ models: string[]; classifiers: string[] }>({ models: [], classifiers: [] });
  const [loading, setLoading] = useState(true);
  const [error, setError] = useState<string | null>(null);
  const [editing, setEditing] = useState<{ target: EditTarget; initial: ModelRouterPolicyInput } | null>(null);
  const [newOrg, setNewOrg] = useState<string>("");
  const [removing, setRemoving] = useState<ModelRouterPolicy | null>(null);

  // Stable (setters never change), so the mount effect can depend on them.
  const applyLoaded = useCallback((loaded: PageData) => {
    setData(loaded.list);
    setOrgs(loaded.orgs);
    setOptions(loaded.options);
    setError(null);
    setLoading(false);
  }, []);

  const applyFailure = useCallback((err: unknown) => {
    console.error("Failed to load routing policies:", err);
    setError("Failed to load routing policies");
    setLoading(false);
  }, []);

  async function load() {
    setLoading(true);
    try {
      applyLoaded(await fetchPageData());
    } catch (err) {
      applyFailure(err);
    }
  }

  // After a save or a removal only the policies changed: re-read them and
  // keep the organization and model pickers already loaded, rather than
  // re-reading the whole organization list and every provider-model page.
  async function reloadPolicies() {
    setLoading(true);
    try {
      setData(await modelRouterService.list());
      setError(null);
      setLoading(false);
    } catch (err) {
      applyFailure(err);
    }
  }

  useEffect(() => {
    let active = true;
    fetchPageData().then(
      (loaded) => active && applyLoaded(loaded),
      (err: unknown) => active && applyFailure(err),
    );
    return () => {
      active = false;
    };
  }, [applyLoaded, applyFailure]);

  const overriddenIds = useMemo(
    () => new Set((data?.organizations ?? []).map((p) => p.organization_id)),
    [data],
  );
  const addable = orgs.filter((o) => !overriddenIds.has(o.id));

  async function save(policy: ModelRouterPolicyInput) {
    if (!editing) return;
    try {
      if (editing.target.kind === "platform") {
        await modelRouterService.savePlatform(policy);
      } else {
        await modelRouterService.saveOrganization(editing.target.id, policy);
      }
      toast.success("Routing policy saved");
      setEditing(null);
      await reloadPolicies();
    } catch (err) {
      console.error("Failed to save routing policy:", err);
      toast.error(err instanceof Error ? err.message : "Failed to save routing policy");
    }
  }

  async function remove(policy: ModelRouterPolicy) {
    if (policy.organization_id === undefined) return;
    try {
      await modelRouterService.deleteOrganization(policy.organization_id);
      toast.success("Override removed; the platform policy applies again");
      setRemoving(null);
      await reloadPolicies();
    } catch (err) {
      console.error("Failed to remove override:", err);
      toast.error("Failed to remove override");
    }
  }

  function startOrganization(id: number) {
    if (!data) return;
    const org = orgs.find((o) => o.id === id);
    const base = data.platform ? policyInput(data.platform) : draftFromDefaults(data.defaults);
    setEditing({ target: { kind: "organization", id, name: org?.name ?? `Organization ${id}` }, initial: base });
    setNewOrg("");
  }

  if (loading && !data) {
    return (
      <div className="flex items-center justify-center min-h-[400px]">
        <Loader2 className="w-8 h-8 animate-spin text-primary" />
      </div>
    );
  }
  if (error || !data) {
    return (
      <div className="rounded-lg border border-destructive/50 bg-destructive/10 p-6">
        <p className="text-sm text-muted-foreground">{error ?? "Failed to load routing policies"}</p>
        <Button onClick={load} variant="outline" className="mt-4">
          Retry
        </Button>
      </div>
    );
  }

  const editorTitle =
    editing?.target.kind === "organization" ? `Routing policy — ${editing.target.name}` : "Platform routing policy";

  return (
    <div className="space-y-6">
      <PageHeader
        title="Auto router"
        description="Clients send model: tokamak/auto; a Jev (TypeSafe) classifier picks the cheapest tier that answers well and its first available model serves the request."
        actions={
          <Button variant="outline" onClick={load}>
            <RefreshCw className="w-4 h-4 mr-2" />
            Refresh
          </Button>
        }
      />

      <Alert>
        <RouteIcon className="h-4 w-4" />
        <AlertDescription>
          <p>
            A routed request is exactly a request for the chosen model: its limits, pricing and usage row are that
            model's. The row records the tier and reason, and the response carries{" "}
            <code className="font-mono">X-Tokamak-Routed-Model</code>. Candidates an organization's access policy
            excludes are never dispatched. Classifying sends the latest human messages of each routed conversation
            (and nothing else from the request) to the classifier's provider, TypeSafe.
          </p>
        </AlertDescription>
      </Alert>

      <SectionCard
        title="Platform default"
        description="Governs every organization without an override."
        actions={
          <Button
            size="sm"
            variant={data.platform ? "outline" : "default"}
            onClick={() =>
              setEditing({
                target: { kind: "platform" },
                initial: data.platform ? policyInput(data.platform) : draftFromDefaults(data.defaults),
              })
            }
          >
            {data.platform ? <Pencil className="w-4 h-4 mr-2" /> : <Plus className="w-4 h-4 mr-2" />}
            {data.platform ? "Edit" : "Create"}
          </Button>
        }
      >
        {data.platform ? (
          <PolicySummary policy={data.platform} />
        ) : (
          <p className="text-sm text-muted-foreground">
            Not configured: tokamak/auto answers 404 for organizations without their own policy.
          </p>
        )}
      </SectionCard>

      <SectionCard
        title="Organization overrides"
        description="An override replaces the platform policy for one organization — narrower candidates, a different bar, or off."
        actions={
          <div className="flex gap-2">
            <Select value={newOrg} onValueChange={(v) => startOrganization(Number(v))}>
              <SelectTrigger className="h-8 w-56 text-sm" aria-label="Add an override for an organization">
                <SelectValue placeholder="Add override…" />
              </SelectTrigger>
              <SelectContent>
                {addable.map((o) => (
                  <SelectItem key={o.id} value={String(o.id)}>
                    {o.name}
                  </SelectItem>
                ))}
              </SelectContent>
            </Select>
          </div>
        }
      >
        {data.organizations.length === 0 ? (
          <p className="text-sm text-muted-foreground">No overrides.</p>
        ) : (
          <div className="space-y-4">
            {data.organizations.map((p) => (
              <div key={p.organization_id} className="rounded-lg border p-3 space-y-2">
                <div className="flex items-center gap-2">
                  <span className="font-semibold">{p.organization_name || `Organization ${p.organization_id}`}</span>
                  <div className="ml-auto flex gap-2">
                    <Button
                      size="sm"
                      variant="outline"
                      onClick={() =>
                        setEditing({
                          target: {
                            kind: "organization",
                            id: p.organization_id ?? 0,
                            name: p.organization_name || `Organization ${p.organization_id}`,
                          },
                          initial: policyInput(p),
                        })
                      }
                    >
                      <Pencil className="w-4 h-4 mr-2" />
                      Edit
                    </Button>
                    <Button size="sm" variant="outline" onClick={() => setRemoving(p)} aria-label="Remove override">
                      <Trash2 className="w-4 h-4" />
                    </Button>
                  </div>
                </div>
                <PolicySummary policy={p} />
              </div>
            ))}
          </div>
        )}
      </SectionCard>

      <RoutingQuality organizations={orgs.map((o) => ({ id: o.id, name: o.name }))} />

      <RoutePreview
        organizations={data.organizations.map((p) => ({ id: p.organization_id ?? 0, name: p.organization_name ?? "" }))}
      />

      {editing && (
        <PolicyEditor
          key={editing.target.kind === "organization" ? `org-${editing.target.id}` : "platform"}
          open
          title={editorTitle}
          description="Tiers are ordered cheapest first. Uncertain classifications escalate; an unavailable model yields to the next."
          initial={editing.initial}
          modelOptions={options.models}
          classifierOptions={options.classifiers}
          defaultTasks={data.defaults.tasks ?? []}
          onCancel={() => setEditing(null)}
          onSave={save}
        />
      )}

      <AlertDialog open={removing !== null} onOpenChange={(open) => !open && setRemoving(null)}>
        <AlertDialogContent>
          <AlertDialogHeader>
            <AlertDialogTitle>Remove this override?</AlertDialogTitle>
            <AlertDialogDescription>
              {removing?.organization_name || "The organization"} goes back to the platform policy
              {data.platform?.enabled ? "" : ", which is off"}.
            </AlertDialogDescription>
          </AlertDialogHeader>
          <AlertDialogFooter>
            <AlertDialogCancel>Cancel</AlertDialogCancel>
            <AlertDialogAction onClick={() => removing && void remove(removing)}>Remove</AlertDialogAction>
          </AlertDialogFooter>
        </AlertDialogContent>
      </AlertDialog>
    </div>
  );
}
