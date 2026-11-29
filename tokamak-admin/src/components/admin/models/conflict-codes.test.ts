import { readFileSync } from "node:fs";
import { fileURLToPath } from "node:url";
import { describe, expect, it } from "vitest";

import { PRICE_VERSION_CONFLICT_CODES, STALE_SELL_VERSION_CODE, STALE_UPSTREAM_CODE } from "./catalog-model";

// The price editor tells a "the price changed meanwhile, reload" 409 apart
// from the write's other 409s by the server's error code. The codes are the
// backend's platform error UUIDs, so a renamed one there would silently turn
// the reload notice into a bare error: this pins them to the Go sources in
// the same repository.
const core = new URL("../../../../../tokamak-services/services/core/internal/", import.meta.url);

function source(rel: string): string {
  return readFileSync(fileURLToPath(new URL(rel, core)), "utf8");
}

describe("the price editor's conflict codes match the backend", () => {
  it("uses the catalog admin's stale-version code", () => {
    expect(source("domain/catalogadmin/service.go")).toContain(`"${STALE_SELL_VERSION_CODE}"`);
  });

  it("uses the catalog admin's stale-upstream code (expected_upstream_model_id)", () => {
    const svc = source("domain/catalogadmin/service.go");
    expect(svc).toContain(`ErrStaleUpstreamCode = "${STALE_UPSTREAM_CODE}"`);
  });

  it("uses the price repository's ErrPriceVersionConflict codes", () => {
    const repo = source("infra/database/repository/modelrepo/offering_price_repository.go");
    expect(repo).toContain("ErrPriceVersionConflict");
    for (const code of PRICE_VERSION_CONFLICT_CODES) {
      expect(repo).toContain(`"${code}"`);
    }
  });
});
