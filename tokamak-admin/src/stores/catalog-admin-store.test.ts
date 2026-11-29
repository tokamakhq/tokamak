import { beforeEach, describe, expect, it, vi } from "vitest";

const getModel = vi.fn();
const listModels = vi.fn();

vi.mock("@/services/admin-service", () => ({
  catalogAdminService: {
    getModel: (id: number) => getModel(id),
    listModels: (p: unknown) => listModels(p),
  },
}));

import { useCatalogAdminStore } from "./catalog-admin-store";
import { modelsAccess } from "./platform-rbac-store";

function model(id: number, over: Partial<CatalogModel> = {}): CatalogModel {
  return {
    id,
    public_id: `acme/m${id}`,
    display_name: `M${id}`,
    family: "",
    description: null,
    context_length: null,
    max_completion_tokens: null,
    supports_images: false,
    supports_embeddings: false,
    supports_reasoning: false,
    supports_instruct: false,
    supports_audio: false,
    supports_video: false,
    supports_tools: false,
    supports_browser: false,
    requires_feature_flag: null,
    lifecycle: "draft",
    created_at: "",
    updated_at: "",
    ...over,
  };
}

function offering(id: number, modelId: number, over: Partial<CatalogOffering> = {}): CatalogOffering {
  return {
    id,
    public_id: `pmdl_${id}`,
    model_id: modelId,
    provider_id: 1,
    provider_name: "P",
    provider_active: true,
    upstream_model_id: `u${id}`,
    active: true,
    eligible: true,
    route_position: id,
    paused_at: null,
    paused_reason: null,
    missed_syncs: 0,
    token_limits: null,
    sell: { price: null, source: "none", version_id: null },
    cost: { price: null, source: "none", version_id: null },
    ...over,
  };
}

function deferred<T>() {
  let resolve!: (v: T) => void;
  const promise = new Promise<T>((r) => {
    resolve = r;
  });
  return { promise, resolve };
}

describe("useCatalogAdminStore", () => {
  beforeEach(() => {
    useCatalogAdminStore.getState().reset();
    getModel.mockReset();
    listModels.mockReset();
  });

  it("drops a model that arrives after the operator opened another", async () => {
    const first = deferred<CatalogModelDetail>();
    const second = deferred<CatalogModelDetail>();
    getModel.mockReturnValueOnce(first.promise).mockReturnValueOnce(second.promise);

    const a = useCatalogAdminStore.getState().loadModel(1);
    const b = useCatalogAdminStore.getState().loadModel(2);
    second.resolve({ model: model(2), offerings: [] });
    await b;
    first.resolve({ model: model(1), offerings: [] });
    await a;

    const s = useCatalogAdminStore.getState();
    expect(s.detailId).toBe(2);
    expect(s.detail?.model.id).toBe(2);
  });

  it("drops a response that arrives after a reset", async () => {
    const late = deferred<CatalogModelList>();
    listModels.mockReturnValueOnce(late.promise);
    const p = useCatalogAdminStore.getState().loadModels();
    useCatalogAdminStore.getState().reset();
    late.resolve({ data: [{ id: 1, public_id: "x", display_name: "x", lifecycle: "live", default_sell_price: null, cost_range: [], offering_count: 0, eligible_offering_count: 0 }], total: 1 });
    await p;
    expect(useCatalogAdminStore.getState().models).toEqual([]);
  });

  it("drops a model read that resolves after an identity reset", async () => {
    const late = deferred<CatalogModelDetail>();
    getModel.mockReturnValueOnce(late.promise);
    const p = useCatalogAdminStore.getState().loadModel(1);
    useCatalogAdminStore.getState().reset();
    late.resolve({ model: model(1), offerings: [offering(10, 1)] });
    await p;
    expect(useCatalogAdminStore.getState().detail).toBeNull();
    expect(useCatalogAdminStore.getState().detailStatus).toBe("idle");
  });

  it("drops a model read still pending when an offering write's result is applied", async () => {
    getModel.mockResolvedValueOnce({ model: model(1), offerings: [offering(10, 1)] });
    await useCatalogAdminStore.getState().loadModel(1);
    const pending = deferred<CatalogModelDetail>();
    getModel.mockReturnValueOnce(pending.promise);
    const p = useCatalogAdminStore.getState().loadModel(1);
    expect(useCatalogAdminStore.getState().detailStatus).toBe("loading");

    useCatalogAdminStore.getState().applyOffering(offering(10, 1, { active: false, eligible: false }));
    expect(useCatalogAdminStore.getState().detailStatus).toBe("ready");
    // The read was sent before the write: its pre-write offering is dropped.
    pending.resolve({ model: model(1), offerings: [offering(10, 1)] });
    await p;
    expect(useCatalogAdminStore.getState().detail?.offerings[0].active).toBe(false);
  });

  it("replaces an offering without mutating the previous state", async () => {
    getModel.mockResolvedValueOnce({ model: model(1), offerings: [offering(10, 1), offering(11, 1)] });
    await useCatalogAdminStore.getState().loadModel(1);
    const before = useCatalogAdminStore.getState().detail!;
    const beforeOfferings = before.offerings;

    useCatalogAdminStore.getState().applyOffering(offering(11, 1, { active: false, eligible: false }));

    const after = useCatalogAdminStore.getState().detail!;
    expect(after).not.toBe(before);
    expect(after.offerings).not.toBe(beforeOfferings);
    expect(beforeOfferings[1].active).toBe(true);
    expect(after.offerings[1].active).toBe(false);
    expect(after.offerings[0]).toBe(beforeOfferings[0]);
  });

  it("ignores an offering of another model and updates the list row on a model change", async () => {
    listModels.mockResolvedValueOnce({
      data: [{ id: 1, public_id: "acme/m1", display_name: "M1", lifecycle: "draft", default_sell_price: null, cost_range: [], offering_count: 0, eligible_offering_count: 0 }],
      total: 1,
    });
    await useCatalogAdminStore.getState().loadModels();
    getModel.mockResolvedValueOnce({ model: model(1), offerings: [] });
    await useCatalogAdminStore.getState().loadModel(1);

    useCatalogAdminStore.getState().applyOffering(offering(99, 2));
    expect(useCatalogAdminStore.getState().detail?.offerings).toEqual([]);

    useCatalogAdminStore.getState().applyModel(model(1, { lifecycle: "live" }));
    expect(useCatalogAdminStore.getState().detail?.model.lifecycle).toBe("live");
    expect(useCatalogAdminStore.getState().models[0].lifecycle).toBe("live");
  });
});

describe("useCatalogAdminStore order and provider names", () => {
  beforeEach(() => {
    useCatalogAdminStore.getState().reset();
    getModel.mockReset();
    listModels.mockReset();
  });

  it("ignores a reorder for another model than the one open", async () => {
    getModel.mockResolvedValueOnce({ model: model(1), offerings: [offering(10, 1), offering(11, 1)] });
    await useCatalogAdminStore.getState().loadModel(1);
    const before = useCatalogAdminStore.getState().detail;

    useCatalogAdminStore.getState().applyOfferings(2, [offering(21, 2)]);
    expect(useCatalogAdminStore.getState().detail).toBe(before);

    useCatalogAdminStore.getState().applyOfferings(1, [offering(11, 1), offering(10, 1)]);
    expect(useCatalogAdminStore.getState().detail?.offerings.map((o) => o.id)).toEqual([11, 10]);
  });

  it("learns provider names from offerings, looks each unknown provider up once, and forgets on reset", async () => {
    getModel.mockResolvedValueOnce({ model: model(1), offerings: [offering(10, 1, { provider_id: 7, provider_name: "Acme" })] });
    await useCatalogAdminStore.getState().loadModel(1);
    expect(useCatalogAdminStore.getState().providerNames).toEqual({ 7: "Acme" });

    listModels.mockResolvedValue({ data: [{ id: 3 }], total: 1 });
    getModel.mockResolvedValue({ model: model(3), offerings: [offering(30, 3, { provider_id: 9, provider_name: "Beta" })] });
    await useCatalogAdminStore.getState().resolveProviderNames([7, 9, 9]);
    await useCatalogAdminStore.getState().resolveProviderNames([9]);
    expect(listModels).toHaveBeenCalledTimes(1);
    expect(listModels).toHaveBeenCalledWith({ provider_id: 9 });
    expect(useCatalogAdminStore.getState().providerNames).toEqual({ 7: "Acme", 9: "Beta" });

    useCatalogAdminStore.getState().reset();
    expect(useCatalogAdminStore.getState().providerNames).toEqual({});
  });

  it("leaves a provider with no offering unnamed", async () => {
    listModels.mockResolvedValueOnce({ data: [], total: 0 });
    await useCatalogAdminStore.getState().resolveProviderNames([4]);
    expect(useCatalogAdminStore.getState().providerNames).toEqual({});
  });
});

describe("modelsAccess", () => {
  it("needs admin.models.manage, and does not treat a failed load as a refusal", () => {
    expect(modelsAccess({ permissions: new Set(), lastCheckedAt: null, lastError: null })).toBe("loading");
    expect(modelsAccess({ permissions: new Set(), lastCheckedAt: 1, lastError: "boom" })).toBe("error");
    expect(modelsAccess({ permissions: new Set(["admin.settings.manage"]), lastCheckedAt: 1, lastError: null })).toBe(
      "denied",
    );
    expect(modelsAccess({ permissions: new Set(["admin.models.manage"]), lastCheckedAt: 1, lastError: null })).toBe(
      "allowed",
    );
  });
});
