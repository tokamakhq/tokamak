import { describe, expect, it } from "vitest";

import type { ProposedModel } from "@/services/byok-service";
import {
  applyDiscount,
  bpsToPct,
  byokDaysForRange,
  claudeCodeEnvLines,
  discountPrice,
  draftPrice,
  formatPerM,
  formatSignedPct,
  initialDraft,
  internalVsList,
  customMappingError,
  kindAllowed,
  withCustomMappings,
  modelFallsBack,
  mappingsFor,
  matchingPreset,
  nextSortOrder,
  pctToBps,
  presetSelection,
  sourceLabel,
  sourceRowLabel,
} from "./byok-model";

const list = { input_per_m: "4", output_per_m: "20", cache_write_per_m: "5", cache_read_per_m: "0.20" };

describe("internal price arithmetic", () => {
  it("discounts every line exactly, without float drift", () => {
    expect(discountPrice(list, 2000)).toEqual({ input_per_m: "3.20", output_per_m: "16", cache_write_per_m: "4", cache_read_per_m: "0.16" });
    expect(applyDiscount("0.10", 2000)).toBe("0.08");
    expect(applyDiscount("1.25", 1250)).toBe("1.094"); // stored to $0.001 per 1M, half-up
    expect(applyDiscount("0.075", 1500)).toBe("0.064"); // what the server saves, not 0.06375
    expect(applyDiscount("0.001", 5000)).toBe("0.001");
  });

  it("parses a discount percentage into basis points and back", () => {
    expect(pctToBps("20")).toBe(2000);
    expect(pctToBps(" 12.5 ")).toBe(1250);
    expect(pctToBps("0.01")).toBe(1);
    for (const bad of ["0", "100", "-5", "abc", "12.345", ""]) expect(pctToBps(bad), bad).toBeNull();
    expect(bpsToPct(2000)).toBe("20");
    expect(bpsToPct(1250)).toBe("12.5");
  });

  it("gives the price a draft would store, or null while it is invalid", () => {
    expect(draftPrice({ source: "list", discountPct: "", custom: list }, list)).toBe(list);
    expect(draftPrice({ source: "discount", discountPct: "20", custom: list }, list)?.input_per_m).toBe("3.20");
    expect(draftPrice({ source: "discount", discountPct: "120", custom: list }, list)).toBeNull();
    expect(draftPrice({ source: "discount", discountPct: "20", custom: list }, null)).toBeNull();
    const custom = { input_per_m: "4.25", output_per_m: "12.75", cache_write_per_m: "2.55", cache_read_per_m: "0.17" };
    expect(draftPrice({ source: "custom", discountPct: "", custom }, list)).toEqual(custom);
    expect(draftPrice({ source: "custom", discountPct: "", custom: { ...custom, output_per_m: "-1" } }, list)).toBeNull();
    expect(draftPrice({ source: "custom", discountPct: "", custom: { ...custom, output_per_m: "" } }, list)).toBeNull();
  });

  it("opens the editor on the row's current source, and on custom when there is no list price", () => {
    expect(initialDraft({ source: "discount", discount_bps: 1500, price: null, list })).toMatchObject({ source: "discount", discountPct: "15" });
    expect(initialDraft({ source: "list", discount_bps: null, price: null, list })).toMatchObject({ source: "list", discountPct: "20", custom: list });
    expect(initialDraft({ source: "list", discount_bps: null, price: null, list: null })).toMatchObject({ source: "custom", custom: { input_per_m: "" } });
  });

  it("reads prices and sources as the mocks do", () => {
    expect(formatPerM("4")).toBe("$4");
    expect(formatPerM("3.2")).toBe("$3.20");
    expect(formatPerM("0.075")).toBe("$0.075");
    expect(formatPerM("12.50")).toBe("$12.50");
    expect(formatPerM(null)).toBe("—");
    expect(sourceLabel({ source: "discount", discount_bps: 2000 })).toBe("−20% contract");
    expect(sourceLabel({ source: "custom", discount_bps: null })).toBe("Custom");
    expect(sourceLabel({ source: "list", discount_bps: null })).toBe("List price");
    expect(formatSignedPct(internalVsList("4154.02", "5192.52"))).toBe("−20.0%");
    expect(formatSignedPct(internalVsList("1", "0"))).toBe("—");
  });
});

const model = (id: string, access: ProposedModel["access"], recommended = true): ProposedModel => ({
  model_public_id: id,
  upstream_model_id: id.split("/")[1],
  access,
  access_detail: null,
  recommended,
  list_price: null,
});

describe("add-key model selection", () => {
  const models = [
    model("anthropic/claude-opus-5-5", "verified"),
    model("anthropic/claude-sonnet-5", "verified"),
    model("anthropic/claude-fable-5", "denied"),
    model("anthropic/claude-opus-4-6", "unlisted"),
    model("anthropic/claude-opus-4-8", "verified", false),
  ];

  it("recommends the template's recommended models the key verifiably reaches", () => {
    expect([...presetSelection(models, "recommended")]).toEqual(["anthropic/claude-opus-5-5", "anthropic/claude-sonnet-5"]);
  });

  it("never selects a model the provider refused, even under All", () => {
    const all = presetSelection(models, "all");
    expect(all.has("anthropic/claude-fable-5")).toBe(false);
    expect(all.size).toBe(4);
    expect(presetSelection(models, "none").size).toBe(0);
  });

  it("names the preset the selection matches, if any", () => {
    expect(matchingPreset(models, presetSelection(models, "recommended"))).toBe("recommended");
    expect(matchingPreset(models, presetSelection(models, "all"))).toBe("all");
    expect(matchingPreset(models, new Set())).toBe("none");
    expect(matchingPreset(models, new Set(["anthropic/claude-opus-4-8"]))).toBe("");
  });

  it("sends every template model, enabled only where selected and reachable", () => {
    const mappings = mappingsFor(models, new Set(["anthropic/claude-opus-5-5", "anthropic/claude-fable-5"]));
    expect(mappings).toHaveLength(5);
    expect(mappings.filter((m) => m.enabled).map((m) => m.model_public_id)).toEqual(["anthropic/claude-opus-5-5"]);
    expect(mappings[0]).toEqual({ model_public_id: "anthropic/claude-opus-5-5", upstream_model_id: "claude-opus-5-5", enabled: true });
  });

  it("queues a new key after the existing ones", () => {
    expect(nextSortOrder([])).toBe(1);
    expect(nextSortOrder([{ sort_order: 1 }, { sort_order: 4 }])).toBe(5);
  });

  it("offers a kind unless the platform narrowed allowed_kinds", () => {
    expect(kindAllowed("openai", [])).toBe(false); // the server allows nothing for an empty list
    expect(kindAllowed("openai", undefined)).toBe(true);
    expect(kindAllowed("openai", ["anthropic"])).toBe(false);
  });
});

describe("shared labels", () => {
  it("maps an analytics range to a byok/usage window", () => {
    expect(byokDaysForRange("today")).toBe(1);
    expect(byokDaysForRange("7d")).toBe(7);
    expect(byokDaysForRange("week")).toBe(7);
    expect(byokDaysForRange("30d")).toBe(30);
    expect(byokDaysForRange("90d")).toBe(90);
    expect(byokDaysForRange(undefined)).toBe(7);
  });

  it("writes Claude Code tier env lines in opus, sonnet, haiku order", () => {
    expect(
      claudeCodeEnvLines([
        { model_public_id: "anthropic/claude-haiku-4-5-20251001", claude_tier: "haiku" },
        { model_public_id: "anthropic/claude-opus-5-5", claude_tier: "opus" },
        { model_public_id: "anthropic/claude-fable-5" },
        { model_public_id: "anthropic/claude-sonnet-5", claude_tier: "sonnet" },
      ]),
    ).toEqual([
      "ANTHROPIC_DEFAULT_OPUS_MODEL=anthropic/claude-opus-5-5",
      "ANTHROPIC_DEFAULT_SONNET_MODEL=anthropic/claude-sonnet-5",
      "ANTHROPIC_DEFAULT_HAIKU_MODEL=anthropic/claude-haiku-4-5-20251001",
    ]);
  });

  it("labels a by-source row by who served it", () => {
    const base = { requests: 1, usage_cost_usd: "1", charged_usd: "0" };
    expect(sourceRowLabel({ ...base, source: "tokamak" }).name).toBe("Billed by Tokamak");
    expect(sourceRowLabel({ ...base, source: "org_key", alias: "Acme Anthropic (prod)" }).name).toBe("Acme Anthropic (prod)");
    expect(sourceRowLabel({ ...base, source: "org_key_fallback", alias: "Acme OpenAI" }).sub).toBe("Acme OpenAI failed → Tokamak");
  });
});

describe("modelFallsBack", () => {
  it("follows the server, and the routing choice only when the server did not say", () => {
    expect(modelFallsBack({ falls_back: false }, "org_first")).toBe(false); // pinned, or fallback off
    expect(modelFallsBack({ falls_back: true }, "org_first")).toBe(true);
    expect(modelFallsBack({}, "org_only")).toBe(false);
    expect(modelFallsBack({}, "org_first")).toBe(true);
  });
});

describe("custom mappings", () => {
  it("accepts a model of the key's provider with an upstream id, and ignores an empty row", () => {
    expect(customMappingError("anthropic", { model_public_id: "anthropic/claude-sonnet-5", upstream_model_id: "claude-sonnet-5-20260801" })).toBeNull();
    expect(customMappingError("anthropic", { model_public_id: "", upstream_model_id: "" })).toBeNull();
    expect(customMappingError("anthropic", { model_public_id: "openai/gpt-6-sol", upstream_model_id: "x" })).toMatch(/anthropic\//);
    expect(customMappingError("anthropic", { model_public_id: "anthropic/claude-sonnet-5", upstream_model_id: "" })).toMatch(/upstream|provider/i);
    expect(customMappingError("openai", { model_public_id: "openai/gpt-6-sol", upstream_model_id: "gpt 6" })).toMatch(/spaces/);
  });

  it("replaces a template row for the same model and drops empty rows", () => {
    const base = [
      { model_public_id: "anthropic/claude-sonnet-5", upstream_model_id: "claude-sonnet-5", enabled: false },
      { model_public_id: "anthropic/claude-opus-5-5", upstream_model_id: "claude-opus-5-5", enabled: true },
    ];
    const out = withCustomMappings(base, [
      { model_public_id: " anthropic/claude-sonnet-5 ", upstream_model_id: "claude-sonnet-5-20260801" },
      { model_public_id: "", upstream_model_id: "" },
    ]);
    expect(out).toEqual([
      { model_public_id: "anthropic/claude-opus-5-5", upstream_model_id: "claude-opus-5-5", enabled: true },
      { model_public_id: "anthropic/claude-sonnet-5", upstream_model_id: "claude-sonnet-5-20260801", enabled: true },
    ]);
  });
});
