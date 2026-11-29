import { describe, expect, it } from "vitest";
import {
  WEB_SEARCH_METADATA_KEYS as K,
  baseUrlForVendorChange,
  categoryLabel,
  compactMetadata,
  defaultWebSearchForm,
  isValidPricePer1k,
  mergeMetadata,
  summarizeWebSearchProvider,
  validateWebSearchForm,
  webSearchFormFromMetadata,
  webSearchMetadataFromForm,
} from "./web-search-provider";

describe("defaultWebSearchForm", () => {
  it("disables fetch by default for Serper only", () => {
    expect(defaultWebSearchForm("serper").supportsFetch).toBe(false);
    expect(defaultWebSearchForm("exa").supportsFetch).toBe(true);
    expect(defaultWebSearchForm("deepseek_search").supportsFetch).toBe(true);
    expect(defaultWebSearchForm("exa")).toMatchObject({
      supportsSearch: true,
      mode: "auto",
      maxResults: "10",
      maxFetchCharacters: "100000",
      defaultSearch: false,
      defaultFetch: false,
    });
  });
});

describe("webSearchMetadataFromForm", () => {
  it("writes every managed key as a string for Exa", () => {
    const form = {
      ...defaultWebSearchForm("exa"),
      mode: "deep" as const,
      pricePer1kSearches: "5",
      pricePer1kFetches: "1.25",
      defaultSearch: true,
    };
    expect(webSearchMetadataFromForm(form, "exa")).toEqual({
      [K.supportsSearch]: "true",
      [K.supportsFetch]: "true",
      [K.mode]: "deep",
      [K.pricePer1kSearches]: "5",
      [K.pricePer1kFetches]: "1.25",
      [K.defaultSearch]: "true",
      [K.defaultFetch]: "",
      [K.maxResults]: "10",
      [K.maxFetchCharacters]: "100000",
    });
  });

  it("blanks mode for non-Exa types and prices/defaults for disabled capabilities", () => {
    const form = {
      ...defaultWebSearchForm("serper"),
      pricePer1kSearches: "0.75",
      pricePer1kFetches: "9",
      defaultFetch: true,
    };
    const metadata = webSearchMetadataFromForm(form, "serper");
    expect(metadata[K.mode]).toBe("");
    expect(metadata[K.supportsFetch]).toBe("false");
    expect(metadata[K.pricePer1kFetches]).toBe("");
    expect(metadata[K.defaultFetch]).toBe("");
    expect(metadata[K.pricePer1kSearches]).toBe("0.75");
  });
});

describe("webSearchFormFromMetadata", () => {
  it("round-trips the form through metadata", () => {
    const form = {
      ...defaultWebSearchForm("exa"),
      mode: "lite" as const,
      supportsFetch: false,
      pricePer1kSearches: "0.005",
      defaultSearch: true,
      maxResults: "25",
      maxFetchCharacters: "5000",
    };
    expect(webSearchFormFromMetadata(webSearchMetadataFromForm(form, "exa"), "exa")).toEqual(
      form,
    );
  });

  it("falls back to type defaults for missing or invalid values", () => {
    expect(webSearchFormFromMetadata(undefined, "serper")).toEqual(
      defaultWebSearchForm("serper"),
    );
    expect(webSearchFormFromMetadata({ [K.mode]: "turbo" }, "exa").mode).toBe("auto");
  });

  it("coerces non-string metadata values", () => {
    const form = webSearchFormFromMetadata({ [K.supportsSearch]: false, [K.maxResults]: 7 }, "exa");
    expect(form.supportsSearch).toBe(false);
    expect(form.maxResults).toBe("7");
  });
});

describe("mergeMetadata / compactMetadata", () => {
  it("keeps unmanaged keys and overrides managed ones, blanks remove", () => {
    const merged = mergeMetadata(
      { description: "x", custom_key: "keep", [K.defaultSearch]: "true" },
      { [K.defaultSearch]: "", description: "y" },
    );
    expect(merged).toEqual({ description: "y", custom_key: "keep", [K.defaultSearch]: "" });
    expect(compactMetadata(merged)).toEqual({ description: "y", custom_key: "keep" });
  });
});

describe("isValidPricePer1k", () => {
  it.each(["0", "0.75", "12", "1.234", "100.5"])("accepts %s", (value) => {
    expect(isValidPricePer1k(value)).toBe(true);
  });
  it.each(["", "-1", "1.2345", "abc", "1.", ".5", "1e3", "$1"])("rejects %s", (value) => {
    expect(isValidPricePer1k(value)).toBe(false);
  });
});

describe("validateWebSearchForm", () => {
  const valid = {
    ...defaultWebSearchForm("exa"),
    pricePer1kSearches: "5",
    pricePer1kFetches: "1",
  };

  it("accepts a valid form", () => {
    expect(validateWebSearchForm(valid, "exa")).toEqual({});
  });

  it("requires a web search type", () => {
    expect(validateWebSearchForm(valid, "openai").vendor).toBeDefined();
  });

  it("requires prices only for enabled capabilities", () => {
    const errors = validateWebSearchForm(
      { ...valid, pricePer1kSearches: "", supportsFetch: false, pricePer1kFetches: "" },
      "exa",
    );
    expect(errors.pricePer1kSearches).toMatch(/required/);
    expect(errors.pricePer1kFetches).toBeUndefined();
  });

  it("rejects prices with more than 3 decimals", () => {
    expect(
      validateWebSearchForm({ ...valid, pricePer1kFetches: "0.0001" }, "exa").pricePer1kFetches,
    ).toBeDefined();
  });

  it("requires search or fetch", () => {
    expect(
      validateWebSearchForm({ ...valid, supportsSearch: false, supportsFetch: false }, "exa")
        .supportsSearch,
    ).toBeDefined();
  });

  it("checks integer ranges", () => {
    expect(validateWebSearchForm({ ...valid, maxResults: "0" }, "exa").maxResults).toBeDefined();
    expect(validateWebSearchForm({ ...valid, maxResults: "51" }, "exa").maxResults).toBeDefined();
    expect(validateWebSearchForm({ ...valid, maxResults: "2.5" }, "exa").maxResults).toBeDefined();
    expect(validateWebSearchForm({ ...valid, maxResults: "50" }, "exa").maxResults).toBeUndefined();
    expect(
      validateWebSearchForm({ ...valid, maxFetchCharacters: "999" }, "exa").maxFetchCharacters,
    ).toBeDefined();
    expect(
      validateWebSearchForm({ ...valid, maxFetchCharacters: "1000001" }, "exa").maxFetchCharacters,
    ).toBeDefined();
  });
});

describe("baseUrlForVendorChange", () => {
  it("prefills when empty or holding another default, keeps custom URLs", () => {
    expect(baseUrlForVendorChange("", "exa")).toBe("https://api.exa.ai");
    expect(baseUrlForVendorChange("https://google.serper.dev", "deepseek_search")).toBe(
      "https://api.deepseek.com",
    );
    expect(baseUrlForVendorChange("https://proxy.example.com", "exa")).toBe(
      "https://proxy.example.com",
    );
    expect(baseUrlForVendorChange("https://api.exa.ai", "openai")).toBe("");
  });
});

describe("summarizeWebSearchProvider", () => {
  it("reports type, Exa mode and default flags", () => {
    expect(
      summarizeWebSearchProvider({
        vendor: "exa",
        metadata: { [K.mode]: "deep-lite", [K.defaultFetch]: "true" },
      }),
    ).toEqual({ typeLabel: "Exa", mode: "deep-lite", defaultSearch: false, defaultFetch: true });
    expect(summarizeWebSearchProvider({ vendor: "x", kind: "deepseek_search" })).toEqual({
      typeLabel: "DeepSeek",
      mode: undefined,
      defaultSearch: false,
      defaultFetch: false,
    });
  });
});

describe("categoryLabel", () => {
  it("renders web_search as WEB SEARCH", () => {
    expect(categoryLabel("web_search")).toBe("WEB SEARCH");
    expect(categoryLabel("llm")).toBe("LLM");
  });
});
