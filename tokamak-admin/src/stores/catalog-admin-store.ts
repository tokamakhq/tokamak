import { create } from "zustand";
import { catalogAdminService } from "@/services/admin-service";

// The Models area's state: the model list and the one model open in
// the detail page. Every update replaces the object it changes; nothing is
// mutated in place. A response that arrives after the operator moved to
// another model, or after an identity change, is dropped.

export interface CatalogListFilters {
  lifecycle?: CatalogLifecycle;
  q?: string;
}

type Status = "idle" | "loading" | "ready" | "error";

interface CatalogAdminState {
  models: CatalogModelSummary[];
  listStatus: Status;
  listError: string | null;
  filters: CatalogListFilters;

  detailId: number | null;
  detail: CatalogModelDetail | null;
  detailStatus: Status;
  detailError: string | null;

  // The manage API's own answer on whether this operator may use the Models
  // area, asked only when the permission projection lacks
  // admin.models.manage: the server stays the authority.
  manageProbe: "idle" | "probing" | "allowed" | "denied" | "error";
  manageProbeError: string | null;
  probeManageAccess: () => Promise<void>;

  loadModels: (filters?: CatalogListFilters) => Promise<void>;
  // Only the newest read writes the page: one superseded by a newer read, a
  // write's result or an identity reset is dropped.
  loadModel: (modelId: number) => Promise<void>;
  applyModel: (model: CatalogModel) => void;
  applyOffering: (offering: CatalogOffering) => void;
  // The new route order of one model's offerings.
  applyOfferings: (modelId: number, offerings: CatalogOffering[]) => void;

  // Provider names by numeric id. The providers list carries only public
  // ids, so a name is learned from an offering on that provider. A provider
  // with no offering yet stays unnamed.
  providerNames: Record<number, string>;
  noteProviderNames: (offerings: CatalogOffering[]) => void;
  resolveProviderNames: (providerIds: number[]) => Promise<void>;
  reset: () => void;
}

const initial = {
  models: [] as CatalogModelSummary[],
  listStatus: "idle" as Status,
  listError: null as string | null,
  filters: {} as CatalogListFilters,
  detailId: null as number | null,
  detail: null as CatalogModelDetail | null,
  detailStatus: "idle" as Status,
  detailError: null as string | null,
  providerNames: {} as Record<number, string>,
  manageProbe: "idle" as CatalogAdminState["manageProbe"],
  manageProbeError: null as string | null,
};

let listGeneration = 0;
let detailGeneration = 0;
let identityGeneration = 0;
// Provider ids already asked about under this identity, so each is looked up
// once.
let askedProviders = new Set<number>();

// A write's response is newer than any detail read sent before it: such a
// read, still in flight, would put the pre-write state back over it. Each
// apply* is a successful write's result, so it supersedes the pending read.
// The status the dropped read set to "loading" goes back to what the
// page shows.
function dropPendingDetailRead() {
  detailGeneration += 1;
  const { detail, detailStatus } = useCatalogAdminStore.getState();
  if (detailStatus === "loading") {
    useCatalogAdminStore.setState({ detailStatus: detail ? "ready" : "idle" });
  }
}

function message(err: unknown, fallback: string): string {
  return err instanceof Error && err.message ? err.message : fallback;
}

export const useCatalogAdminStore = create<CatalogAdminState>((set, get) => ({
  ...initial,

  async probeManageAccess() {
    const generation = identityGeneration;
    set({ manageProbe: "probing", manageProbeError: null });
    try {
      await catalogAdminService.listModels();
      if (generation !== identityGeneration) return;
      set({ manageProbe: "allowed" });
    } catch (err) {
      if (generation !== identityGeneration) return;
      const status = (err as { status?: number } | null)?.status;
      if (status === 403) set({ manageProbe: "denied" });
      else set({ manageProbe: "error", manageProbeError: message(err, "Failed to check model management access") });
    }
  },

  async loadModels(filters) {
    const next = filters ?? get().filters;
    const generation = ++listGeneration;
    set({ filters: next, listStatus: "loading", listError: null });
    try {
      const res = await catalogAdminService.listModels({
        lifecycle: next.lifecycle,
        q: next.q?.trim() || undefined,
      });
      if (generation !== listGeneration) return;
      set({ models: res.data ?? [], listStatus: "ready" });
    } catch (err) {
      if (generation !== listGeneration) return;
      set({ listStatus: "error", listError: message(err, "Failed to load models") });
    }
  },

  async loadModel(modelId) {
    const generation = ++detailGeneration;
    const keep = get().detailId === modelId ? get().detail : null;
    set({ detailId: modelId, detail: keep, detailStatus: "loading", detailError: null });
    try {
      const detail = await catalogAdminService.getModel(modelId);
      if (generation !== detailGeneration) return;
      set({ detail, detailStatus: "ready" });
      get().noteProviderNames(detail.offerings);
    } catch (err) {
      if (generation === detailGeneration) {
        set({ detailStatus: "error", detailError: message(err, "Failed to load the model") });
      }
    }
  },

  applyModel(model) {
    const { detail, models } = get();
    if (detail && detail.model.id === model.id) dropPendingDetailRead();
    set({
      detail: detail && detail.model.id === model.id ? { ...detail, model } : detail,
      models: models.map((m) =>
        m.id === model.id
          ? { ...m, public_id: model.public_id, display_name: model.display_name, lifecycle: model.lifecycle }
          : m,
      ),
    });
  },

  applyOffering(offering) {
    const { detail } = get();
    if (!detail || offering.model_id !== detail.model.id) return;
    dropPendingDetailRead();
    const exists = detail.offerings.some((o) => o.id === offering.id);
    set({
      detail: {
        ...detail,
        offerings: exists
          ? detail.offerings.map((o) => (o.id === offering.id ? offering : o))
          : [...detail.offerings, offering],
      },
    });
  },

  applyOfferings(modelId, offerings) {
    const { detail } = get();
    if (!detail || detail.model.id !== modelId) return;
    if (offerings.some((o) => o.model_id !== modelId)) return;
    dropPendingDetailRead();
    set({ detail: { ...detail, offerings: [...offerings] } });
  },

  noteProviderNames(offerings) {
    const known = get().providerNames;
    const fresh = offerings.filter((o) => o.provider_name && known[o.provider_id] !== o.provider_name);
    if (fresh.length === 0) return;
    const next = { ...known };
    for (const o of fresh) next[o.provider_id] = o.provider_name;
    set({ providerNames: next });
  },

  async resolveProviderNames(providerIds) {
    const generation = identityGeneration;
    const wanted = [...new Set(providerIds)].filter(
      (id) => get().providerNames[id] === undefined && !askedProviders.has(id),
    );
    for (const id of wanted) askedProviders.add(id);
    await Promise.all(
      wanted.map(async (providerId) => {
        try {
          // A model offered on the provider, then that model's offering on it.
          const list = await catalogAdminService.listModels({ provider_id: providerId });
          const first = list.data?.[0];
          if (!first || generation !== identityGeneration) return;
          const detail = await catalogAdminService.getModel(first.id);
          if (generation !== identityGeneration) return;
          get().noteProviderNames(detail.offerings.filter((o) => o.provider_id === providerId));
        } catch {
          // The id stays as the label; names are presentation only.
        }
      }),
    );
  },

  reset() {
    listGeneration += 1;
    detailGeneration += 1;
    identityGeneration += 1;
    askedProviders = new Set<number>();
    set({ ...initial });
  },
}));
