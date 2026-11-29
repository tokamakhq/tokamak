import { describe, expect, it } from "vitest";

import { apiOrigin, apiUrl } from "./api-origin";

// vitest.config.ts stubs TOKAMAK_API_BASE_URL to "/", the same-origin shape the
// dev workflow ships, so these tests exercise the relative case that a bare
// `${TOKAMAK_API_BASE_URL}v1/models` gets wrong ("/v1/models" is not a URL a
// user can paste into curl).
describe("apiOrigin", () => {
  it("resolves a relative base to an absolute URL with a trailing slash", () => {
    const origin = apiOrigin();
    expect(origin).toMatch(/^https?:\/\/[^/]+\/$/);
    // These tests run without a DOM, so the placeholder page stands in for
    // window.location.origin; in a browser the same code yields the page's own
    // origin, which is the whole point.
    expect(origin).toBe("http://localhost/");
  });

  it("never yields the production origin on a non-production page", () => {
    // The page under test is not api.tokamak.sh, so neither may the answer be.
    expect(apiOrigin()).not.toContain("api.tokamak.sh");
  });
});

describe("apiUrl", () => {
  it("joins a path whether or not it carries a leading slash", () => {
    const a = apiUrl("v1/models");
    const b = apiUrl("/v1/models");
    expect(a).toBe(b);
    expect(a.endsWith("/v1/models")).toBe(true);
    expect(a).not.toContain("//v1");
  });
});
