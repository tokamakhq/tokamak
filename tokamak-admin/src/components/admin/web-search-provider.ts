// Pure helpers for web search providers (category "web_search") in the admin
// Providers page. A web search provider is an ordinary provider row whose
// settings all live in string-valued metadata; the keys and vendor strings
// below must match the core service's provider metadata contract.

export const WEB_SEARCH_CATEGORY = "web_search";

export type WebSearchVendor = "serper" | "exa" | "deepseek_search";

export interface WebSearchVendorOption {
  value: WebSearchVendor;
  label: string;
  defaultBaseUrl: string;
  defaultSupportsFetch: boolean;
}

export const WEB_SEARCH_VENDORS: readonly WebSearchVendorOption[] = [
  {
    value: "serper",
    label: "Serper",
    defaultBaseUrl: "https://google.serper.dev",
    // Serper's page-fetch API is unverified, so fetch starts disabled.
    defaultSupportsFetch: false,
  },
  {
    value: "exa",
    label: "Exa",
    defaultBaseUrl: "https://api.exa.ai",
    defaultSupportsFetch: true,
  },
  {
    value: "deepseek_search",
    label: "DeepSeek",
    defaultBaseUrl: "https://api.deepseek.com",
    defaultSupportsFetch: true,
  },
];

export const EXA_MODES = ["auto", "lite", "deep-lite", "deep"] as const;
export type ExaMode = (typeof EXA_MODES)[number];

export const WEB_SEARCH_METADATA_KEYS = {
  supportsSearch: "web_search_supports_search",
  supportsFetch: "web_search_supports_fetch",
  mode: "web_search_mode",
  pricePer1kSearches: "web_search_price_per_1k_searches",
  pricePer1kFetches: "web_search_price_per_1k_fetches",
  defaultSearch: "web_search_default_search",
  defaultFetch: "web_search_default_fetch",
  maxResults: "web_search_max_results",
  maxFetchCharacters: "web_search_max_fetch_characters",
} as const;

export const MAX_RESULTS_RANGE = { min: 1, max: 50 } as const;
export const MAX_FETCH_CHARACTERS_RANGE = { min: 1000, max: 1_000_000 } as const;

export interface WebSearchFormFields {
  supportsSearch: boolean;
  supportsFetch: boolean;
  mode: ExaMode;
  pricePer1kSearches: string;
  pricePer1kFetches: string;
  defaultSearch: boolean;
  defaultFetch: boolean;
  maxResults: string;
  maxFetchCharacters: string;
}

export type WebSearchFormErrors = Partial<
  Record<keyof WebSearchFormFields | "vendor", string>
>;

export function isWebSearchVendor(value: string | undefined | null): value is WebSearchVendor {
  return WEB_SEARCH_VENDORS.some((option) => option.value === value);
}

export function webSearchVendorOption(
  value: string | undefined | null,
): WebSearchVendorOption | undefined {
  return WEB_SEARCH_VENDORS.find((option) => option.value === value);
}

function isExaMode(value: string | undefined): value is ExaMode {
  return EXA_MODES.some((mode) => mode === value);
}

export function defaultWebSearchForm(vendor?: string): WebSearchFormFields {
  return {
    supportsSearch: true,
    supportsFetch: webSearchVendorOption(vendor)?.defaultSupportsFetch ?? true,
    mode: "auto",
    pricePer1kSearches: "",
    pricePer1kFetches: "",
    defaultSearch: false,
    defaultFetch: false,
    maxResults: "10",
    maxFetchCharacters: "100000",
  };
}

/** Coerces provider metadata (typed loosely in API responses) to strings. */
export function stringMetadata(
  metadata: Record<string, unknown> | undefined | null,
): Record<string, string> {
  const result: Record<string, string> = {};
  if (!metadata) return result;
  for (const [key, value] of Object.entries(metadata)) {
    if (value === undefined || value === null) continue;
    result[key] = typeof value === "string" ? value : String(value);
  }
  return result;
}

function parseBool(value: string | undefined, fallback: boolean): boolean {
  if (value === undefined || value.trim() === "") return fallback;
  return value.trim().toLowerCase() === "true";
}

export function webSearchFormFromMetadata(
  metadata: Record<string, unknown> | undefined | null,
  vendor?: string,
): WebSearchFormFields {
  const meta = stringMetadata(metadata);
  const defaults = defaultWebSearchForm(vendor);
  const k = WEB_SEARCH_METADATA_KEYS;
  const mode = meta[k.mode]?.trim();
  return {
    supportsSearch: parseBool(meta[k.supportsSearch], defaults.supportsSearch),
    supportsFetch: parseBool(meta[k.supportsFetch], defaults.supportsFetch),
    mode: isExaMode(mode) ? mode : defaults.mode,
    pricePer1kSearches: meta[k.pricePer1kSearches]?.trim() ?? "",
    pricePer1kFetches: meta[k.pricePer1kFetches]?.trim() ?? "",
    defaultSearch: parseBool(meta[k.defaultSearch], false),
    defaultFetch: parseBool(meta[k.defaultFetch], false),
    maxResults: meta[k.maxResults]?.trim() || defaults.maxResults,
    maxFetchCharacters: meta[k.maxFetchCharacters]?.trim() || defaults.maxFetchCharacters,
  };
}

/**
 * Builds the managed web search metadata keys from the form. Keys that should
 * be absent are sent as "" — the core service drops empty values, so an empty
 * string removes a previously stored key when merged into an update.
 */
export function webSearchMetadataFromForm(
  form: WebSearchFormFields,
  vendor: string,
): Record<string, string> {
  const k = WEB_SEARCH_METADATA_KEYS;
  return {
    [k.supportsSearch]: form.supportsSearch ? "true" : "false",
    [k.supportsFetch]: form.supportsFetch ? "true" : "false",
    [k.mode]: vendor === "exa" ? form.mode : "",
    [k.pricePer1kSearches]: form.supportsSearch ? form.pricePer1kSearches.trim() : "",
    [k.pricePer1kFetches]: form.supportsFetch ? form.pricePer1kFetches.trim() : "",
    [k.defaultSearch]: form.supportsSearch && form.defaultSearch ? "true" : "",
    [k.defaultFetch]: form.supportsFetch && form.defaultFetch ? "true" : "",
    [k.maxResults]: form.maxResults.trim(),
    [k.maxFetchCharacters]: form.maxFetchCharacters.trim(),
  };
}

/** Overlays `updates` onto `existing`, keeping keys the form does not manage. */
export function mergeMetadata(
  existing: Record<string, unknown> | undefined | null,
  updates: Record<string, string>,
): Record<string, string> {
  return { ...stringMetadata(existing), ...updates };
}

/** Drops empty values (what the backend would drop anyway), for create payloads. */
export function compactMetadata(metadata: Record<string, string>): Record<string, string> {
  return Object.fromEntries(
    Object.entries(metadata).filter(([, value]) => value.trim() !== ""),
  );
}

const PRICE_PATTERN = /^\d+(\.\d{1,3})?$/;

/** A per-1k USD price: non-negative decimal with at most 3 decimal places. */
export function isValidPricePer1k(value: string): boolean {
  return PRICE_PATTERN.test(value.trim());
}

function validateIntegerInRange(
  value: string,
  range: { min: number; max: number },
  label: string,
): string | undefined {
  const trimmed = value.trim();
  if (!/^\d+$/.test(trimmed)) {
    return `${label} must be a whole number between ${range.min} and ${range.max}.`;
  }
  const n = Number(trimmed);
  if (n < range.min || n > range.max) {
    return `${label} must be between ${range.min} and ${range.max}.`;
  }
  return undefined;
}

function validatePrice(value: string, label: string): string | undefined {
  if (value.trim() === "") {
    return `${label} is required (use 0 for free).`;
  }
  if (!isValidPricePer1k(value)) {
    return `${label} must be a non-negative USD amount with at most 3 decimal places.`;
  }
  return undefined;
}

export function validateWebSearchForm(
  form: WebSearchFormFields,
  vendor: string,
): WebSearchFormErrors {
  const errors: WebSearchFormErrors = {};
  if (!isWebSearchVendor(vendor)) {
    errors.vendor = "Choose a web search provider type (Serper, Exa or DeepSeek).";
  }
  if (!form.supportsSearch && !form.supportsFetch) {
    errors.supportsSearch = "Enable search, fetch, or both.";
  }
  if (vendor === "exa" && !isExaMode(form.mode)) {
    errors.mode = `Mode must be one of ${EXA_MODES.join(", ")}.`;
  }
  if (form.supportsSearch) {
    const priceError = validatePrice(form.pricePer1kSearches, "Price per 1K searches");
    if (priceError) errors.pricePer1kSearches = priceError;
  }
  if (form.supportsFetch) {
    const priceError = validatePrice(form.pricePer1kFetches, "Price per 1K fetches");
    if (priceError) errors.pricePer1kFetches = priceError;
  }
  const maxResultsError = validateIntegerInRange(
    form.maxResults,
    MAX_RESULTS_RANGE,
    "Max results",
  );
  if (maxResultsError) errors.maxResults = maxResultsError;
  const maxFetchError = validateIntegerInRange(
    form.maxFetchCharacters,
    MAX_FETCH_CHARACTERS_RANGE,
    "Max fetch characters",
  );
  if (maxFetchError) errors.maxFetchCharacters = maxFetchError;
  return errors;
}

/**
 * Base URL to show after the type changes: prefill the new type's default when
 * the field is empty or still holds another web search type's default, and
 * keep anything the admin typed.
 */
export function baseUrlForVendorChange(currentBaseUrl: string, nextVendor: string): string {
  const next = webSearchVendorOption(nextVendor);
  const current = currentBaseUrl.trim();
  const holdsDefault =
    current === "" || WEB_SEARCH_VENDORS.some((option) => option.defaultBaseUrl === current);
  if (!holdsDefault) return currentBaseUrl;
  return next ? next.defaultBaseUrl : "";
}

/** Summary used by the provider list: type label, Exa mode and default flags. */
export interface WebSearchProviderSummary {
  typeLabel: string | undefined;
  mode: string | undefined;
  defaultSearch: boolean;
  defaultFetch: boolean;
}

export function summarizeWebSearchProvider(provider: {
  vendor?: string;
  kind?: string;
  metadata?: Record<string, unknown>;
}): WebSearchProviderSummary {
  const option = webSearchVendorOption(provider.vendor) ?? webSearchVendorOption(provider.kind);
  const meta = stringMetadata(provider.metadata);
  const k = WEB_SEARCH_METADATA_KEYS;
  return {
    typeLabel: option?.label,
    mode: option?.value === "exa" ? meta[k.mode]?.trim() || "auto" : undefined,
    defaultSearch: meta[k.defaultSearch]?.trim() === "true",
    defaultFetch: meta[k.defaultFetch]?.trim() === "true",
  };
}

export function categoryLabel(category: string): string {
  return category.replace(/_/g, " ").toUpperCase();
}
