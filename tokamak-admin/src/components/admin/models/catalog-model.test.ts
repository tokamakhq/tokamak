import { describe, expect, it, vi } from "vitest";
import {
  attributesDraftFromModel,
  attributesFromDraft,
  canTransition,
  createLatestRequest,
  emptyAttributesDraft,
  displayToMicro,
  firstServing,
  formatUnitPrice,
  goLiveState,
  isConflictError,
  isPermutation,
  lifecycleActions,
  microToDisplay,
  moveOffering,
  orderDifference,
  priceDraftFromPricing,
  readSellPriceTarget,
  seenCostVersions,
  pricesEqual,
  pricingFromDraft,
  previewHeadline,
  signedUsd,
  summarisePrice,
  unratedUnitsNote,
  type AttributesDraft,
} from "./catalog-model";

function line(unit: PriceLine["unit"], amount: number): PriceLine {
  return { unit, amount_micro_usd: amount, currency: "USD" };
}

function offering(over: Partial<CatalogOffering> & { id: number }): CatalogOffering {
  return {
    public_id: `pmdl_${over.id}`,
    model_id: 1,
    provider_id: 7,
    provider_name: "Acme",
    provider_active: true,
    upstream_model_id: `up-${over.id}`,
    active: true,
    eligible: true,
    route_position: over.id,
    paused_at: null,
    paused_reason: null,
    missed_syncs: 0,
    token_limits: null,
    sell: { price: { lines: [line("per_1k_prompt_tokens", 3000)] }, source: "default", version_id: 1 },
    cost: { price: { lines: [line("per_1k_prompt_tokens", 2000)] }, source: "legacy", version_id: 2 },
    ...over,
  };
}

describe("microToDisplay", () => {
  it("shows a per-1K unit as exact USD per 1M", () => {
    expect(microToDisplay("per_1k_prompt_tokens", 3000)).toBe("3.00");
    expect(microToDisplay("per_1k_prompt_tokens", 150)).toBe("0.15");
    expect(microToDisplay("per_1k_cache_read_tokens", 1)).toBe("0.001");
    expect(microToDisplay("per_1k_completion_tokens", 1234567)).toBe("1234.567");
    expect(microToDisplay("per_1k_prompt_tokens", 0)).toBe("0.00");
  });

  it("shows a flat unit as exact USD per occurrence", () => {
    expect(microToDisplay("per_request", 1)).toBe("0.000001");
    expect(microToDisplay("per_image", 40000)).toBe("0.04");
    expect(microToDisplay("per_web_search", 10_000_000)).toBe("10.00");
  });
});

describe("displayToMicro", () => {
  it("parses USD per 1M into micro-USD per 1K without floating point", () => {
    expect(displayToMicro("per_1k_prompt_tokens", "3")).toBe(3000);
    expect(displayToMicro("per_1k_prompt_tokens", "0.15")).toBe(150);
    expect(displayToMicro("per_1k_prompt_tokens", "0.001")).toBe(1);
    expect(displayToMicro("per_1k_prompt_tokens", " 1234.567 ")).toBe(1234567);
    // 0.1 + 0.2 style float error must not appear.
    expect(displayToMicro("per_1k_prompt_tokens", "0.29")).toBe(290);
  });

  it("parses a flat unit as micro-USD per occurrence", () => {
    expect(displayToMicro("per_request", "0.000001")).toBe(1);
    expect(displayToMicro("per_image", "0.04")).toBe(40000);
  });

  it("refuses what the unit cannot hold exactly, negatives and junk", () => {
    expect(displayToMicro("per_1k_prompt_tokens", "0.0001")).toBeNull();
    expect(displayToMicro("per_request", "0.0000001")).toBeNull();
    expect(displayToMicro("per_1k_prompt_tokens", "-1")).toBeNull();
    expect(displayToMicro("per_1k_prompt_tokens", "abc")).toBeNull();
    expect(displayToMicro("per_1k_prompt_tokens", "1e3")).toBeNull();
    expect(displayToMicro("per_1k_prompt_tokens", "")).toBeNull();
    expect(displayToMicro("per_1k_prompt_tokens", ".")).toBeNull();
  });

  it("round-trips through microToDisplay", () => {
    for (const amount of [0, 1, 15, 150, 3000, 15000, 1234567]) {
      expect(displayToMicro("per_1k_prompt_tokens", microToDisplay("per_1k_prompt_tokens", amount))).toBe(amount);
      expect(displayToMicro("per_request", microToDisplay("per_request", amount))).toBe(amount);
    }
  });
});

describe("formatUnitPrice and summarisePrice", () => {
  it("labels each unit with its basis", () => {
    expect(formatUnitPrice(line("per_1k_prompt_tokens", 3000))).toBe("Input $3.00 / 1M");
    expect(formatUnitPrice(line("per_request", 2000))).toBe("Per request $0.002");
  });

  it("summarises a missing price as not priced", () => {
    expect(summarisePrice(null)).toBe("Not priced");
    expect(summarisePrice({ lines: null })).toBe("Not priced");
    expect(summarisePrice({ lines: [line("per_1k_prompt_tokens", 3000), line("per_1k_completion_tokens", 15000)] })).toBe(
      "Input $3.00 / 1M · Output $15.00 / 1M",
    );
  });
});

describe("price drafts", () => {
  it("turns a price into editable rows and back without loss", () => {
    const price = { lines: [line("per_1k_prompt_tokens", 150), line("per_image", 40000)] };
    const draft = priceDraftFromPricing(price);
    expect(draft).toEqual([
      { unit: "per_1k_prompt_tokens", amount: "0.15" },
      { unit: "per_image", amount: "0.04" },
    ]);
    expect(pricingFromDraft(draft)).toEqual({ pricing: price, errors: [] });
  });

  it("reports invalid, empty and duplicate rows", () => {
    expect(pricingFromDraft([]).errors).toEqual(["A price needs at least one line."]);
    expect(pricingFromDraft([{ unit: "per_1k_prompt_tokens", amount: "x" }]).errors).toEqual([
      "Input: enter a non-negative amount with at most 3 decimal places.",
    ]);
    expect(
      pricingFromDraft([
        { unit: "per_1k_prompt_tokens", amount: "1" },
        { unit: "per_1k_prompt_tokens", amount: "2" },
      ]).errors,
    ).toEqual(["Input is listed twice."]);
  });

  it("compares prices by unit and amount, not line order", () => {
    const a = { lines: [line("per_1k_prompt_tokens", 1), line("per_1k_completion_tokens", 2)] };
    const b = { lines: [line("per_1k_completion_tokens", 2), line("per_1k_prompt_tokens", 1)] };
    expect(pricesEqual(a, b)).toBe(true);
    expect(pricesEqual(a, { lines: [line("per_1k_prompt_tokens", 1)] })).toBe(false);
    expect(pricesEqual(null, { lines: [] })).toBe(true);
  });
});

describe("goLiveState", () => {
  it("is ready with a default price and one eligible, fully sold offering", () => {
    const s = goLiveState({ hasDefaultSell: true, offerings: [offering({ id: 1 })] });
    expect(s).toEqual({ ready: true, blocks: [], warnings: [] });
  });

  it("blocks without a default price or an eligible offering", () => {
    const s = goLiveState({ hasDefaultSell: false, offerings: [offering({ id: 1, eligible: false })] });
    expect(s.ready).toBe(false);
    expect(s.blocks).toEqual([
      "The model has no default sell price.",
      "No offering is eligible: an offering must be active, not paused and on an active provider.",
    ]);
  });

  it("blocks an eligible offering with no sell price or an unsold cost unit", () => {
    const s = goLiveState({
      hasDefaultSell: true,
      offerings: [
        offering({ id: 1, sell: { price: null, source: "none", version_id: null } }),
        offering({
          id: 2,
          cost: {
            price: { lines: [line("per_1k_prompt_tokens", 2000), line("per_1k_cache_read_tokens", 10)] },
            source: "synced",
            version_id: 3,
          },
        }),
      ],
    });
    expect(s.blocks).toEqual([
      "Offering 1 (up-1) has no sell price.",
      "Offering 2 (up-2) costs Cache read, which its sell price does not price.",
    ]);
  });

  it("only warns when an eligible offering sells below cost, and ignores ineligible ones", () => {
    const s = goLiveState({
      hasDefaultSell: true,
      offerings: [
        offering({ id: 1, cost: { price: { lines: [line("per_1k_prompt_tokens", 5000)] }, source: "manual", version_id: 9 } }),
        offering({ id: 2, eligible: false, sell: { price: null, source: "none", version_id: null } }),
      ],
    });
    expect(s.ready).toBe(true);
    expect(s.blocks).toEqual([]);
    expect(s.warnings).toEqual(["Offering 1 (up-1) sells Input at $3.00 / 1M, below its cost of $5.00 / 1M."]);
  });
});

describe("lifecycle", () => {
  it("allows draft to live, live to retired and retired to live only", () => {
    expect(canTransition("draft", "live")).toBe(true);
    expect(canTransition("live", "retired")).toBe(true);
    expect(canTransition("retired", "live")).toBe(true);
    expect(canTransition("draft", "retired")).toBe(false);
    expect(canTransition("live", "draft")).toBe(false);
    expect(lifecycleActions("draft").map((a) => a.to)).toEqual(["live"]);
    expect(lifecycleActions("live").map((a) => a.to)).toEqual(["retired"]);
    expect(lifecycleActions("retired").map((a) => a.to)).toEqual(["live"]);
  });
});

describe("offering order", () => {
  const offerings = [
    offering({ id: 10 }),
    offering({ id: 11, sell: { price: { lines: [line("per_1k_prompt_tokens", 4000)] }, source: "override", version_id: 5 } }),
    offering({ id: 12, eligible: false }),
  ];

  it("moves one offering up or down and stays within bounds", () => {
    expect(moveOffering([10, 11, 12], 1, -1)).toEqual([11, 10, 12]);
    expect(moveOffering([10, 11, 12], 1, 1)).toEqual([10, 12, 11]);
    expect(moveOffering([10, 11, 12], 0, -1)).toEqual([10, 11, 12]);
    expect(moveOffering([10, 11, 12], 2, 1)).toEqual([10, 11, 12]);
  });

  it("checks the new order is a permutation of every offering", () => {
    expect(isPermutation([12, 10, 11], offerings)).toBe(true);
    expect(isPermutation([10, 11], offerings)).toBe(false);
    expect(isPermutation([10, 10, 11], offerings)).toBe(false);
  });

  it("finds the first eligible offering in an order", () => {
    expect(firstServing([12, 11, 10], offerings)?.id).toBe(11);
    expect(firstServing([12], offerings)).toBeNull();
  });

  it("reports the first offering's sell price before and after a reorder", () => {
    const d = orderDifference(offerings, [12, 11, 10]);
    expect(d.before?.id).toBe(10);
    expect(d.after?.id).toBe(11);
    expect(d.firstChanged).toBe(true);
    expect(d.priceChanged).toBe(true);
    expect(d.orderChanged).toBe(true);

    const same = orderDifference(offerings, [10, 12, 11]);
    expect(same.firstChanged).toBe(false);
    expect(same.priceChanged).toBe(false);
    expect(same.orderChanged).toBe(true);
  });
});

describe("signedUsd", () => {
  it("formats a decimal string with its sign, keeping every digit", () => {
    expect(signedUsd("1.800")).toBe("+$1.800");
    expect(signedUsd("-0.25")).toBe("−$0.25");
    expect(signedUsd("0")).toBe("$0");
    expect(signedUsd("12345678901234.000001")).toBe("+$12345678901234.000001");
  });
});

describe("model attribute drafts", () => {
  const model: CatalogModel = {
    id: 1,
    public_id: "acme/x",
    display_name: "X",
    family: "x",
    description: null,
    context_length: 200000,
    max_completion_tokens: null,
    supports_images: true,
    supports_embeddings: false,
    supports_reasoning: false,
    supports_instruct: false,
    supports_audio: false,
    supports_video: false,
    supports_tools: true,
    supports_browser: false,
    requires_feature_flag: null,
    lifecycle: "draft",
    created_at: "",
    updated_at: "",
  };

  it("builds a create request from a fresh draft", () => {
    const draft = { ...emptyAttributesDraft(), public_id: " acme/new ", context_length: "128000" };
    const { value, errors } = attributesFromDraft(draft);
    expect(errors).toEqual([]);
    expect(value.public_id).toBe("acme/new");
    expect(value.context_length).toBe(128000);
    expect(value.max_completion_tokens).toBeUndefined();
    expect(value.supports_tools).toBe(false);
  });

  it("refuses a missing, long or spaced public id and bad token counts", () => {
    expect(attributesFromDraft(emptyAttributesDraft()).errors).toEqual(["Enter a public id."]);
    expect(attributesFromDraft({ ...emptyAttributesDraft(), public_id: "a b" }).errors).toEqual([
      "The public id cannot contain spaces.",
    ]);
    expect(attributesFromDraft({ ...emptyAttributesDraft(), public_id: "x".repeat(65) }).errors).toEqual([
      "The public id is at most 64 characters.",
    ]);
    expect(
      attributesFromDraft({ ...emptyAttributesDraft(), public_id: "a", context_length: "1.5", max_completion_tokens: "-1" })
        .errors,
    ).toEqual(["Context length must be a whole number.", "Max output tokens must be a whole number."]);
  });

  it("round-trips a model and sends only what changed on an update", () => {
    const draft = attributesDraftFromModel(model);
    expect(attributesFromDraft(draft, model)).toEqual({ value: {}, errors: [] });
    const { value } = attributesFromDraft({ ...draft, display_name: "X two", supports_tools: false, requires_feature_flag: "" }, model);
    expect(value).toEqual({ display_name: "X two", supports_tools: false });
  });

  it("compares raw text, sends it as typed and clears a blank description", () => {
    const indented = { ...model, description: "    code\n" };
    const draft = attributesDraftFromModel(indented);
    expect(attributesFromDraft(draft, indented)).toEqual({ value: {}, errors: [] });
    expect(attributesFromDraft({ ...draft, display_name: "X two" }, indented).value).toEqual({ display_name: "X two" });
    expect(attributesFromDraft({ ...draft, description: "  other\n" }, indented).value).toEqual({
      description: "  other\n",
    });
    expect(attributesFromDraft({ ...draft, description: "  \n" }, indented).value).toEqual({ description: "" });
  });

  describe("one dirty check for every field", () => {
    // Stored values with whitespace and an id the form's validation would refuse:
    // none of it is the operator's edit, so none of it may be sent or validated.
    const padded: CatalogModel = {
      ...model,
      public_id: " acme/x ",
      display_name: " X ",
      family: " x ",
      description: "  d\n",
      max_completion_tokens: 1000,
      requires_feature_flag: "  previewmodel  ",
    };
    // An edit of each field the dialog has.
    const edit: { [K in keyof AttributesDraft]: AttributesDraft[K] } = {
      public_id: "acme/y",
      display_name: "Y",
      family: "y",
      description: "e",
      context_length: "100",
      max_completion_tokens: "50",
      requires_feature_flag: "beta",
      supports_images: !padded.supports_images,
      supports_audio: !padded.supports_audio,
      supports_video: !padded.supports_video,
      supports_reasoning: !padded.supports_reasoning,
      supports_tools: !padded.supports_tools,
      supports_embeddings: !padded.supports_embeddings,
      supports_instruct: !padded.supports_instruct,
      supports_browser: !padded.supports_browser,
    };
    const keys = Object.keys(emptyAttributesDraft()) as (keyof AttributesDraft)[];

    it("covers every field of the draft", () => {
      expect(Object.keys(edit).sort()).toEqual([...keys].sort());
    });

    it("sends nothing for an untouched padded model", () => {
      expect(attributesFromDraft(attributesDraftFromModel(padded), padded)).toEqual({ value: {}, errors: [] });
    });

    it.each(keys)("an untouched %s is not sent while every other field is edited", (key) => {
      const draft = { ...attributesDraftFromModel(padded), ...edit, [key]: attributesDraftFromModel(padded)[key] };
      const { value, errors } = attributesFromDraft(draft, padded);
      expect(errors).toEqual([]);
      expect(Object.keys(value).sort()).toEqual(keys.filter((k) => k !== key).sort());
    });

    it.each(keys)("an edited %s alone is sent", (key) => {
      const draft = { ...attributesDraftFromModel(padded), [key]: edit[key] };
      expect(Object.keys(attributesFromDraft(draft, padded).value)).toEqual([key]);
    });

    it("validates only the fields being sent", () => {
      const spaced = { ...padded, public_id: "a b", context_length: null };
      const draft = { ...attributesDraftFromModel(spaced), display_name: "Y" };
      expect(attributesFromDraft(draft, spaced)).toEqual({ value: { display_name: "Y" }, errors: [] });
      expect(attributesFromDraft({ ...draft, public_id: "c d" }, spaced).errors).toEqual([
        "The public id cannot contain spaces.",
      ]);
    });

    it("sends nothing for a cleared token count, which the PATCH cannot clear", () => {
      const draft = attributesDraftFromModel(padded);
      expect(Object.keys(attributesFromDraft({ ...draft, context_length: "" }, padded).value)).toEqual([]);
      expect(Object.keys(attributesFromDraft({ ...draft, max_completion_tokens: " " }, padded).value)).toEqual([]);
    });

    it("sends an explicit edit and an explicit clear of the feature flag", () => {
      const draft = attributesDraftFromModel(padded);
      expect(attributesFromDraft({ ...draft, requires_feature_flag: " beta " }, padded).value).toEqual({
        requires_feature_flag: "beta",
      });
      expect(attributesFromDraft({ ...draft, requires_feature_flag: "" }, padded).value).toEqual({
        requires_feature_flag: "",
      });
    });
  });
});

describe("cost decision binding", () => {
  const version = (id: number): CatalogCostVersion => ({
    id,
    offering_id: 5,
    price: { lines: [line("per_1k_prompt_tokens", 3000)] },
    source: "synced",
    effective_from: "2026-11-01T00:00:00Z",
    superseded_at: null,
    open: true,
    created_by: null,
    reason: "",
  });
  const row = (over: Partial<CatalogDiscoveredModel>): CatalogDiscoveredModel => ({
    id: 1,
    provider_id: 2,
    upstream_model_id: "acme/x",
    reported_price: null,
    reported_limits: null,
    suggested_model_public_id: null,
    offering_id: 5,
    first_seen_at: "",
    last_seen_at: "",
    ignored_at: null,
    acknowledged_cost_version_id: null,
    ...over,
  });

  it("names the synced and effective versions the row shows", () => {
    expect(seenCostVersions(row({ effective_cost: version(7), newest_synced_cost: version(9) }))).toEqual({
      seen_synced_cost_id: 9,
      seen_effective_cost_id: 7,
    });
  });

  it("sends null for a version the row does not show", () => {
    expect(seenCostVersions(row({}))).toEqual({ seen_synced_cost_id: null, seen_effective_cost_id: null });
  });

  it("recognises a 409 and nothing else", () => {
    const conflict = Object.assign(new Error("the prices changed since you looked"), { status: 409 });
    expect(isConflictError(conflict)).toBe(true);
    expect(isConflictError(Object.assign(new Error("x"), { status: 500 }))).toBe(false);
    expect(isConflictError("409")).toBe(false);
  });
});

describe("latest request guard", () => {
  it("drops a preview that resolves after the draft was edited", async () => {
    const latest = createLatestRequest();
    let shown: string | null = null;
    let resolvePreview: (v: string) => void = () => {};
    const pending = new Promise<string>((r) => (resolvePreview = r));

    // Preview asked for draft A.
    const token = latest.begin();
    const run = pending.then((result) => {
      if (latest.isCurrent(token)) shown = result;
    });
    // The admin edits the draft while it is pending.
    latest.invalidate();
    resolvePreview("totals for draft A");
    await run;

    expect(shown).toBeNull();
  });

  it("keeps the result of an unedited draft and lets a newer request win", () => {
    const latest = createLatestRequest();
    const first = latest.begin();
    expect(latest.isCurrent(first)).toBe(true);
    const second = latest.begin();
    expect(latest.isCurrent(first)).toBe(false);
    expect(latest.isCurrent(second)).toBe(true);
  });
});

describe("unratedUnitsNote", () => {
  it("is null when every unit was rated", () => {
    expect(unratedUnitsNote([])).toBeNull();
    expect(unratedUnitsNote(undefined)).toBeNull();
  });
  it("names the units the stored usage cannot price", () => {
    const note = unratedUnitsNote(["per_image"] as PriceLine["unit"][]);
    expect(note).toMatch(/^Not included: .+ — the stored usage cannot price these\.$/);
  });
});

describe("previewHeadline", () => {
  it("is a plain headline when every unit was rated", () => {
    expect(previewHeadline("1.800", [])).toBe("Last 30 days at the proposed price: +$1.800");
    expect(previewHeadline("-0.25", undefined)).toBe("Last 30 days at the proposed price: −$0.25");
  });
  it("marks the totals partial and names the excluded units", () => {
    const text = previewHeadline("1.800", ["per_image"] as PriceLine["unit"][]);
    expect(text).toMatch(/^Last 30 days at the proposed price \(partial — excludes .+\): \+\$1\.800$/);
  });
});

describe("readSellPriceTarget", () => {
  const price = (micro: number): CatalogPricing => ({ lines: [line("per_1k_prompt_tokens", micro)] });
  const offering = (id: number, upstream: string): CatalogOffering =>
    ({
      id,
      upstream_model_id: upstream,
      sell: { price: price(500), source: "override", version_id: 13 },
    }) as unknown as CatalogOffering;
  const history = {
    default: [
      { id: 40, open: false, price: price(50) },
      { id: 42, open: true, price: price(200) },
    ],
    overrides: [],
  } as unknown as CatalogSellPriceHistory;
  const notFound = Object.assign(new Error("not found"), { status: 404 });

  function service(over: Partial<Parameters<typeof readSellPriceTarget>[0]> = {}) {
    return {
      getModel: async () => ({ model: {} as CatalogModel, offerings: [offering(9, "up-c")] }),
      listSellPrices: async () => history,
      ...over,
    };
  }

  function spied() {
    const base = service();
    return { getModel: vi.fn(base.getModel), listSellPrices: vi.fn(base.listSellPrices) };
  }

  it("reads the model default's open version from the sell-price history", async () => {
    const svc = spied();
    await expect(readSellPriceTarget(svc, 1)).resolves.toEqual({
      kind: "found",
      target: { current: price(200), openVersionId: 42 },
    });
    // Exactly the model's history, and nothing else.
    expect(svc.listSellPrices.mock.calls).toEqual([[1]]);
    expect(svc.getModel).not.toHaveBeenCalled();
  });

  it("reads an override's version and upstream id from the model's offering", async () => {
    const svc = spied();
    await expect(readSellPriceTarget(svc, 1, 9)).resolves.toEqual({
      kind: "found",
      target: { current: price(500), openVersionId: 13, upstreamModelId: "up-c" },
      offering: offering(9, "up-c"),
    });
    // Exactly the model's detail, and nothing else.
    expect(svc.getModel.mock.calls).toEqual([[1]]);
    expect(svc.listSellPrices).not.toHaveBeenCalled();
  });

  it("is gone when the offering left the model or the model is not found", async () => {
    await expect(readSellPriceTarget(service(), 1, 10)).resolves.toEqual({ kind: "gone" });
    const missing = service({
      getModel: () => Promise.reject(notFound),
      listSellPrices: () => Promise.reject(notFound),
    });
    await expect(readSellPriceTarget(missing, 1, 9)).resolves.toEqual({ kind: "gone" });
    await expect(readSellPriceTarget(missing, 1)).resolves.toEqual({ kind: "gone" });
  });

  it("rejects on any other failure, so nothing is refilled", async () => {
    const down = service({ getModel: () => Promise.reject(new Error("down")) });
    await expect(readSellPriceTarget(down, 1, 9)).rejects.toThrow("down");
  });
});
