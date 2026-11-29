import { useEffect, useState } from "react";
import { Link } from "@tanstack/react-router";
import { CircleDollarSign, Loader2, Pencil, RefreshCw, Search } from "lucide-react";
import {
  Alert,
  AlertDescription,
  AlertTitle,
  Badge,
  Button,
  Input,
  PageHeader,
} from "@tokamak/ui";
import { fetchAllPages } from "@/lib/fetch-all-pages";
import { catalogAdminService, providerModelService } from "@/services/admin-service";
import { useModelsAccess } from "./models/use-models-access";
import { isStaleOverrideClose, isUnlinkedOffering, updateOfferingIfUpstream } from "./models/catalog-model";
import { UnlinkedPriceDialog } from "./models/price-editor";
import { ReasonDialog } from "./models/reason-dialog";

function matchesSearch(
  query: string,
  values: Array<string | number | null | undefined>,
): boolean {
  const normalizedQuery = query.trim().toLowerCase();
  if (!normalizedQuery) return true;

  return values.some((value) =>
    String(value ?? "")
      .toLowerCase()
      .includes(normalizedQuery),
  );
}

function countLabel(total: number, filtered: number, query: string): string {
  return query.trim() ? `${filtered}/${total}` : String(total);
}

// The backend stores pricing as Lines[] in micro-USD per 1K tokens
// ($1 = 1_000_000 µUSD), but admins think in $ per 1M tokens. µUSD/1K → $/1M
// divides by 1000 (250 µUSD/1K = $0.25/1M). This page writes one kind of
// price only: that of an offering with no model.

interface FlatPricing {
  prompt: number | null;
  completion: number | null;
  cacheCreation: number | null;
  cacheRead: number | null;
}

function flattenPricing(pricing: ProviderModel["pricing"]): FlatPricing {
  const flat: FlatPricing = {
    prompt: null,
    completion: null,
    cacheCreation: null,
    cacheRead: null,
  };
  for (const line of pricing?.lines ?? []) {
    const dollarsPerM = line.amount_micro_usd / 1000;
    switch (line.unit) {
      case "per_1k_prompt_tokens":
        flat.prompt = dollarsPerM;
        break;
      case "per_1k_completion_tokens":
        flat.completion = dollarsPerM;
        break;
      case "per_1k_cache_creation_tokens":
        flat.cacheCreation = dollarsPerM;
        break;
      case "per_1k_cache_read_tokens":
        flat.cacheRead = dollarsPerM;
        break;
    }
  }
  return flat;
}

function formatRate(dollarsPerM: number | null): string {
  if (dollarsPerM === null) return "—";
  return `$${Number(dollarsPerM.toFixed(4))}`;
}


const PAGE_LIMIT = 100;
const MAX_PAGES = 50;

export function ModelPricing() {
  const [models, setModels] = useState<ProviderModel[]>([]);
  const [editing, setEditing] = useState<(ProviderModel & { offering_id: number }) | null>(null);
  // An offering with no model is activated or deactivated here: it has no
  // model page, yet inference routes it.
  const [toggling, setToggling] = useState<(ProviderModel & { offering_id: number }) | null>(null);
  const canManage = useModelsAccess().access === "allowed";
  const [isLoading, setIsLoading] = useState(true);
  const [error, setError] = useState<string | null>(null);
  const [searchQuery, setSearchQuery] = useState("");

  useEffect(() => {
    void loadModels();
  }, []);

  // Resolves to the list (and so each row's current price) as fetched, or
  // null when the read failed. quiet: keep the page (and an open editor)
  // mounted instead of swapping in the loading or error view; the caller
  // reports a failure.
  async function loadModels(quiet = false): Promise<ProviderModel[] | null> {
    try {
      if (!quiet) {
        setIsLoading(true);
        setError(null);
      }
      const all = await fetchAllPages(
        (offset, limit) => providerModelService.listProviderModels({ limit, offset }),
        { limit: PAGE_LIMIT, maxPages: MAX_PAGES },
      );
      setModels(all);
      return all;
    } catch (err) {
      console.error("Failed to load provider models:", err);
      if (!quiet) setError("Failed to load provider models");
      return null;
    } finally {
      if (!quiet) setIsLoading(false);
    }
  }

  // The unlinked price editor's reload: it closes only once the list was
  // fetched and still holds the edited offering, linked to no model, so the
  // editor is reopened on that offering's current price. Otherwise it stays
  // open with the error.
  async function reloadPrices(offeringId: number) {
    const all = await loadModels(true);
    if (!all) {
      throw new Error("Could not load the current price, so nothing was reloaded. Try again.");
    }
    if (!all.some((m) => m.offering_id === offeringId && isUnlinkedOffering(m))) {
      throw new Error(
        "This offering is no longer listed as an offering with no model, so there is no price to reload here. Close the editor and find it again.",
      );
    }
  }

  const filteredModels = models.filter((m) =>
    matchesSearch(searchQuery, [m.model_public_id, m.model_display_name, m.provider_vendor]),
  );

  if (isLoading) {
    return (
      <div className="flex items-center justify-center min-h-[400px]">
        <div className="text-center">
          <Loader2 className="w-8 h-8 animate-spin mx-auto mb-4 text-primary" />
          <p className="text-sm text-muted-foreground">Loading model pricing...</p>
        </div>
      </div>
    );
  }

  if (error) {
    return (
      <div className="rounded-lg border border-destructive/50 bg-destructive/10 p-6">
        <h3 className="text-lg font-semibold text-destructive mb-2">Error</h3>
        <p className="text-sm text-muted-foreground">{error}</p>
        <Button onClick={() => void loadModels()} variant="outline" className="mt-4">
          Retry
        </Button>
      </div>
    );
  }

  return (
    <div className="space-y-6">
      <PageHeader
        title="Model Pricing"
        description="Each provider model's current price in $ per 1M tokens"
        actions={
          <Button variant="outline" onClick={() => void loadModels()}>
            <RefreshCw className="w-4 h-4 mr-2" />
            Refresh
          </Button>
        }
      />

      <Alert>
        <AlertTitle>Prices are set in the Models area</AlertTitle>
        <AlertDescription>
          <p>
            Sell prices and costs are versioned per model and offering. This list shows each row's current price
            and changes only the price of an offering linked to no model. Open{" "}
            <Link to="/models" className="underline underline-offset-2">
              Models
            </Link>{" "}
            to set a default sell price or an override.
          </p>
        </AlertDescription>
      </Alert>

      <div className="relative max-w-sm">
        <Search className="absolute left-3 top-1/2 -translate-y-1/2 w-4 h-4 text-muted-foreground" />
        <Input
          placeholder="Search models..."
          value={searchQuery}
          onChange={(e) => setSearchQuery(e.target.value)}
          className="pl-9"
        />
      </div>

      <div className="text-sm text-muted-foreground">
        Showing {countLabel(models.length, filteredModels.length, searchQuery)} models
      </div>

      <div className="grid gap-2">
        {filteredModels.length === 0 ? (
          <div className="text-center py-12 text-muted-foreground border rounded-lg">
            {searchQuery ? "No models match your search" : "No provider models found"}
          </div>
        ) : (
          filteredModels.map((model) => {
            const flat = flattenPricing(model.pricing);
            return (
              <div
                key={model.id}
                className="bg-card rounded-lg border p-4 flex items-center gap-4"
              >
                <div className="bg-emerald-100 dark:bg-emerald-900/20 p-2.5 rounded-lg shrink-0">
                  <CircleDollarSign className="w-5 h-5 text-emerald-600" />
                </div>
                <div className="min-w-0 flex-1">
                  <h3 className="text-sm font-semibold font-mono truncate">
                    {model.model_public_id}
                  </h3>
                  <p className="text-xs text-muted-foreground truncate">
                    {model.model_display_name} · {model.provider_vendor}
                  </p>
                </div>
                {!model.active && (
                  <Badge variant="secondary" className="shrink-0">
                    Inactive
                  </Badge>
                )}
                <div className="text-sm shrink-0 text-right">
                  <div>
                    <span className="text-muted-foreground">In</span> {formatRate(flat.prompt)}
                    <span className="text-muted-foreground mx-1">/</span>
                    <span className="text-muted-foreground">Out</span> {formatRate(flat.completion)}
                  </div>
                  <div className="text-xs text-muted-foreground">
                    {model.pricing_source === "manual" ? "manual" : "synced"}
                  </div>
                  {(flat.cacheCreation !== null || flat.cacheRead !== null) && (
                    <div className="text-xs text-muted-foreground">
                      Cache write {formatRate(flat.cacheCreation)} · read {formatRate(flat.cacheRead)}
                    </div>
                  )}
                </div>
                {canManage && isUnlinkedOffering(model) && (
                  <>
                    <Button
                      variant="outline"
                      size="sm"
                      className="shrink-0"
                      aria-label={`Set the price of ${model.model_public_id}`}
                      onClick={() => setEditing(model)}
                    >
                      <Pencil className="mr-2 h-4 w-4" />
                      Set price
                    </Button>
                    <Button
                      variant="outline"
                      size="sm"
                      className="shrink-0"
                      aria-label={`${model.active ? "Deactivate" : "Activate"} ${model.model_public_id}`}
                      onClick={() => setToggling(model)}
                    >
                      {model.active ? "Deactivate" : "Activate"}
                    </Button>
                  </>
                )}
              </div>
            );
          })
        )}
      </div>
      {editing && (
        <UnlinkedPriceDialog
          open
          onOpenChange={(o) => !o && setEditing(null)}
          offeringId={editing.offering_id}
          label={`${editing.model_public_id} (${editing.provider_vendor})`}
          price={{ lines: editing.pricing?.lines ?? [] }}
          upstreamModelId={editing.provider_original_model_id}
          onSaved={async () => {
            await loadModels();
          }}
          onReload={() => reloadPrices(editing.offering_id)}
        />
      )}
      {toggling && (
        <ReasonDialog
          open
          onOpenChange={(o) => !o && setToggling(null)}
          title={`${toggling.active ? "Deactivate" : "Activate"} ${toggling.model_public_id}`}
          description={
            toggling.active
              ? `${toggling.model_public_id} (${toggling.provider_vendor}) is linked to no model. The server refuses to deactivate it when that would take away the only billable route its routing name has.`
              : `${toggling.model_public_id} (${toggling.provider_vendor}) is linked to no model. The server only keeps a billable route its routing name already has; it does not check this offering's own price, so set a complete price before activating it.`
          }
          confirmLabel={toggling.active ? "Deactivate" : "Activate"}
          onConfirm={async (reason) => {
            // Made for the upstream id the list showed: a remap meanwhile is
            // refused, with the reload-and-reconfirm note.
            try {
              await updateOfferingIfUpstream(
                catalogAdminService,
                { id: toggling.offering_id, upstreamModelId: toggling.provider_original_model_id },
                { active: !toggling.active },
                reason,
              );
            } catch (err) {
              // The list then shows the offering as it is now.
              if (isStaleOverrideClose(err)) await loadModels(true);
              throw err;
            }
            await loadModels();
          }}
        />
      )}
    </div>
  );
}
