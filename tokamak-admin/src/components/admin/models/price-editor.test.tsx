import { describe, expect, it } from "vitest";
import { renderToStaticMarkup } from "react-dom/server";

import { PreviewResult, StaleSellPriceNotice } from "./price-editor";
import {
  PRICE_VERSION_CONFLICT_CODES,
  STALE_OVERRIDE_NOTE,
  STALE_SELL_PRICE_NOTE,
  STALE_SELL_VERSION_CODE,
  closeOverrideIfOpen,
  defaultPriceTarget,
  isStaleOverrideClose,
  isUnlinkedOffering,
  overridePriceTarget,
  saveUnlinkedOfferingPrice,
  overrideOpenVersionId,
  previewExclusionNotes,
  previewRatedAny,
  saveSellPrice,
} from "./catalog-model";

const base: CatalogPricePreview = {
  since: "2026-10-24T00:00:00Z",
  offering_ids: [10],
  requests: 3,
  charged_usd: "0.001",
  settled_requests: 1,
  unsettled_estimate_usd: "0.002",
  current_usd: "0.003",
  proposed_usd: "0.006",
  difference_usd: "0.003",
  organizations: 2,
  fallback_share: 0,
  ambiguous_fallback_rows: 0,
  voice_rows: 0,
  unrateable_rows: 0,
  unreported_rows: 0,
  unknown_dialect_rows: 0,
  unrated_units: [],
};

describe("price preview exclusions", () => {
  it("counts the voice requests and the unrateable requests left out of the totals", () => {
    expect(previewExclusionNotes(base)).toEqual([]);
    const notes = previewExclusionNotes({ voice_rows: 4, unrateable_rows: 1 });
    expect(notes).toHaveLength(2);
    expect(notes[0]).toMatch(/^4 voice requests excluded/);
    expect(notes[1]).toMatch(/^1 request excluded: its stored token counts cannot be re-rated\.$/);
    expect(previewExclusionNotes({ voice_rows: 1 })[0]).toMatch(/^1 voice request excluded/);
  });

  it("shows the exclusions under the totals of a preview that rated requests", () => {
    const html = renderToStaticMarkup(<PreviewResult preview={{ ...base, voice_rows: 2, unrateable_rows: 3 }} />);
    expect(html).toContain("Last 30 days at the proposed price");
    expect(html).toContain("2 voice requests excluded");
    expect(html).toContain("3 requests excluded: their stored token counts cannot be re-rated.");
  });

  it("labels estimates apart from settled charges", () => {
    const html = renderToStaticMarkup(<PreviewResult preview={base} />);
    expect(html).toContain("Settled charges");
    expect(html).toContain("$0.001 (1 of 3 requests)");
    expect(html).toContain("Unsettled estimates (not charged)");
    expect(html).toContain("$0.002");
  });

  it("says no usage could be re-rated instead of showing $0 totals", () => {
    const empty = {
      ...base,
      requests: 0,
      organizations: 0,
      charged_usd: "0",
      settled_requests: 0,
      unsettled_estimate_usd: "0",
      current_usd: "0",
      proposed_usd: "0",
      difference_usd: "0",
      voice_rows: 5,
    };
    expect(previewRatedAny(empty)).toBe(false);
    const html = renderToStaticMarkup(<PreviewResult preview={empty} />);
    expect(html).toContain("No re-rateable usage in the last 30 days");
    expect(html).not.toContain("Settled charges");
    expect(html).not.toContain("Last 30 days at the proposed price");
    expect(html).toContain("5 voice requests excluded");
  });
});

describe("price preview follows settlement's rules", () => {
  it("counts requests without reported usage and requests of an unknown dialect", () => {
    const notes = previewExclusionNotes({ unreported_rows: 2, unknown_dialect_rows: 1 });
    expect(notes).toEqual([
      "2 requests excluded: the provider reported no usage, so settlement charged nothing for them.",
      "1 request excluded: its recorded source does not say which counts settlement charged.",
    ]);
    const html = renderToStaticMarkup(<PreviewResult preview={{ ...base, unreported_rows: 1 }} />);
    expect(html).toContain("1 request excluded: the provider reported no usage, so settlement charged nothing for it.");
  });
});

// An error as fetchJsonWithAuth throws it (ApiError's status and code).
function apiError(status: number, code: string, message = "refused"): Error {
  return Object.assign(new Error(message), { status, code });
}

describe("a sell-price save is conditional on the version the editor opened", () => {
  const price: CatalogPricing = { lines: [{ unit: "per_1k_prompt_tokens", amount_micro_usd: 1000, currency: "USD" }] };

  it("sends the opened version as expected_open_version_id, 0 when none was open", async () => {
    const sent: unknown[] = [];
    const service = {
      appendSellPrice: async (modelId: number, data: unknown) => {
        sent.push({ modelId, data });
        return {};
      },
    };
    await expect(saveSellPrice(service, 7, { price, reason: "r", openVersionId: 41 })).resolves.toEqual({ kind: "saved" });
    await saveSellPrice(service, 7, { offering_id: 3, price, reason: "r", openVersionId: 0 });
    expect(sent).toEqual([
      { modelId: 7, data: { price, reason: "r", expected_open_version_id: 41 } },
      { modelId: 7, data: { offering_id: 3, price, reason: "r", expected_open_version_id: 0 } },
    ]);
  });

  it("reports a stale-version 409 as stale, and any other failure with its message", async () => {
    const failing = (err: Error) => ({
      appendSellPrice: async () => {
        throw err;
      },
    });
    const draft = { price, reason: "r", openVersionId: 41 };
    await expect(saveSellPrice(failing(apiError(409, STALE_SELL_VERSION_CODE)), 7, draft)).resolves.toEqual({
      kind: "stale",
    });
    // A concurrent writer of the key won past the optimistic check: the
    // repository's ErrPriceVersionConflict is the same reload case.
    for (const code of PRICE_VERSION_CONFLICT_CODES) {
      await expect(saveSellPrice(failing(apiError(409, code)), 7, draft)).resolves.toEqual({ kind: "stale" });
    }
    // Another 409 of the same write (routing left unbillable) is not stale.
    await expect(saveSellPrice(failing(apiError(409, "other", "would route unbillable")), 7, draft)).resolves.toEqual({
      kind: "error",
      message: "would route unbillable",
    });
    await expect(saveSellPrice(failing(apiError(500, STALE_SELL_VERSION_CODE, "down")), 7, draft)).resolves.toEqual({
      kind: "error",
      message: "down",
    });
  });

  it("asks the operator to reload and re-preview after a stale save", () => {
    const html = renderToStaticMarkup(<StaleSellPriceNotice busy={false} onReload={() => {}} />);
    expect(html).toContain(STALE_SELL_PRICE_NOTE);
    expect(STALE_SELL_PRICE_NOTE).toMatch(/Reload the current price, then preview your change again/);
    expect(html).toContain("Reload the current price");
  });

  it("opens an override editor on the offering's own override, never the default", () => {
    const sell = (source: CatalogSellSource, version_id: number | null) => ({ sell: { price: null, source, version_id } });
    expect(overrideOpenVersionId(sell("override", 12))).toBe(12);
    expect(overrideOpenVersionId(sell("default", 9))).toBe(0);
    expect(overrideOpenVersionId(sell("none", null))).toBe(0);
  });
});

describe("every sell-price write path is conditional on the version its caller read", () => {
  const price = (amount: number): CatalogPricing => ({
    lines: [{ unit: "per_1k_prompt_tokens", amount_micro_usd: amount, currency: "USD" }],
  });
  const version = (id: number, amount: number, open: boolean): CatalogSellPriceVersion => ({
    id,
    model_id: 7,
    offering_id: null,
    price: price(amount),
    effective_from: "2026-11-01T00:00:00Z",
    superseded_at: open ? null : "2026-11-02T00:00:00Z",
    open,
    created_by: null,
    reason: "r",
  });

  it("pins the default editor's draft and expected version to one read of the history", () => {
    const opened = defaultPriceTarget({ default: [version(41, 100, true), version(40, 90, false)] });
    expect(opened).toEqual({ current: price(100), openVersionId: 41 });
    // A refresh that lands while the editor is open yields a new target; the
    // one the editor opened on is unchanged, draft and version together.
    const refreshed = defaultPriceTarget({ default: [version(42, 120, true), version(41, 100, false)] });
    expect(refreshed).toEqual({ current: price(120), openVersionId: 42 });
    expect(opened).toEqual({ current: price(100), openVersionId: 41 });
    expect(defaultPriceTarget({ default: [] })).toEqual({ current: null, openVersionId: 0 });
  });

  it("opens an override editor on the offering's override price and version", () => {
    expect(
      overridePriceTarget({ sell: { price: price(300), source: "override", version_id: 12 }, upstream_model_id: "up-a" }),
    ).toEqual({
      current: price(300),
      openVersionId: 12,
      upstreamModelId: "up-a",
    });
    expect(
      overridePriceTarget({ sell: { price: price(100), source: "default", version_id: 9 }, upstream_model_id: "up-a" }),
    ).toEqual({
      current: price(100),
      openVersionId: 0,
      upstreamModelId: "up-a",
    });
  });

  it("removes an override only as the version the dialog opened on, and reports a stale refusal", async () => {
    const sent: unknown[] = [];
    const service = {
      closeSellOverride: async (offeringId: number, data: unknown) => {
        sent.push({ offeringId, data });
        return {} as CatalogOffering;
      },
    };
    const offering = { id: 3, sell: { price: price(300), source: "override" as const, version_id: 12 } };
    await closeOverrideIfOpen(service, offering, "back");
    expect(sent).toEqual([{ offeringId: 3, data: { expected_open_version_id: 12, reason: "back" } }]);

    const failing = (err: Error) => ({
      closeSellOverride: async (): Promise<CatalogOffering> => {
        throw err;
      },
    });
    const stale = await closeOverrideIfOpen(failing(apiError(409, STALE_SELL_VERSION_CODE)), offering, "back").catch(
      (e: unknown) => e,
    );
    expect(isStaleOverrideClose(stale)).toBe(true);
    expect((stale as Error).message).toBe(STALE_OVERRIDE_NOTE);
    const raced = await closeOverrideIfOpen(
      failing(apiError(409, "2349ba10-6013-43b0-9813-25970005928f")),
      offering,
      "back",
    ).catch((e: unknown) => e);
    expect(isStaleOverrideClose(raced)).toBe(true);
    const other = await closeOverrideIfOpen(failing(apiError(409, "other", "would route unbillable")), offering, "b").catch(
      (e: unknown) => e,
    );
    expect(isStaleOverrideClose(other)).toBe(false);
    expect((other as Error).message).toBe("would route unbillable");
  });

  it("prices an offering with no model only over the price the editor opened on", async () => {
    const sent: unknown[] = [];
    const service = {
      setUnlinkedOfferingPrice: async (offeringId: number, data: unknown) => {
        sent.push({ offeringId, data });
        return {};
      },
    };
    await expect(
      saveUnlinkedOfferingPrice(service, 20, { opened: price(4), upstreamModelId: "up-a", price: price(6), reason: "r" }),
    ).resolves.toEqual({ kind: "saved" });
    expect(sent).toEqual([
      {
        offeringId: 20,
        data: { expected_price: price(4), expected_upstream_model_id: "up-a", price: price(6), reason: "r" },
      },
    ]);
    const failing = (err: Error) => ({
      setUnlinkedOfferingPrice: async () => {
        throw err;
      },
    });
    const draft = { opened: price(4), upstreamModelId: "up-a", price: price(6), reason: "r" };
    await expect(saveUnlinkedOfferingPrice(failing(apiError(409, STALE_SELL_VERSION_CODE)), 20, draft)).resolves.toEqual({
      kind: "stale",
    });
    await expect(
      saveUnlinkedOfferingPrice(failing(apiError(409, "other", "would route unbillable")), 20, draft),
    ).resolves.toEqual({ kind: "error", message: "would route unbillable" });
  });

  it("offers the price editor on the pricing page only for an offering linked to no model", () => {
    expect(isUnlinkedOffering({ model_catalog_id: undefined, offering_id: 20 })).toBe(true);
    expect(isUnlinkedOffering({ model_catalog_id: "acme/m", offering_id: 20 })).toBe(false);
    expect(isUnlinkedOffering({ model_catalog_id: undefined, offering_id: undefined })).toBe(false);
  });
});
