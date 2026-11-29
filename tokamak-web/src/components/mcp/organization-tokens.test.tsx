import { describe, expect, it } from "vitest";
import { renderToStaticMarkup } from "react-dom/server";

import { ApiError } from "@/lib/api-client";
import { OrganizationMcpTokens } from "./organization-tokens";
import { mcpActorLabel, mcpTokenErrorMessage, mcpApplicationSelectionError } from "./organization-tokens-model";

// Static markup only: the web app's Vitest runs in node, no DOM.

describe("OrganizationMcpTokens", () => {
  it("presents tokens as the organization's, not an agent's or a person's", () => {
    const html = renderToStaticMarkup(<OrganizationMcpTokens organizationId={42} />);
    expect(html).toContain("Create MCP token");
    expect(html).toContain("belongs to this organization, not to a person or an agent");
    expect(html).toContain("X-Tokamak-User-Email");
    expect(html).toContain("X-Tokamak-Act-For");
    expect(html).toContain("never from a model");
    expect(html).not.toContain("Agents");
  });
});

describe("mcpTokenErrorMessage", () => {
  it("names each refusal without agent wording", () => {
    expect(mcpTokenErrorMessage(new ApiError(409, "", "mcp_disabled"))).toContain("turned off");
    expect(mcpTokenErrorMessage(new ApiError(403, "", "permission_denied"))).toContain("organization admins");
    expect(mcpTokenErrorMessage(new ApiError(409, "", "token_limit"))).toContain("organization already holds the maximum");
    expect(mcpTokenErrorMessage(new ApiError(409, "", "organization_unavailable"))).toContain("archived");
    expect(mcpTokenErrorMessage(new Error("network down"))).toBe("network down");
    for (const code of ["mcp_disabled", "permission_denied", "token_limit", "organization_unavailable"]) {
      expect(mcpTokenErrorMessage(new ApiError(409, "", code)).toLowerCase()).not.toContain("agent");
    }
  });
});

describe("MCP application selection safety", () => {
  const ready = { loading: false, error: null, data: [{ id: "example-app" }] };
  it("blocks loading, failure and uninitialized data even for an org-only choice", () => {
    for (const state of [
      { ...ready, loading: true },
      { ...ready, error: "network down" },
      { ...ready, error: "404 not found" },
      { ...ready, data: null },
    ]) {
      expect(mcpApplicationSelectionError(state, "none")).not.toBeNull();
      expect(mcpApplicationSelectionError(state, "example-app")).not.toBeNull();
    }
  });
  it("requires an explicit choice after success, including an empty list", () => {
    expect(mcpApplicationSelectionError(ready, "")).toContain("explicitly");
    expect(mcpApplicationSelectionError({ ...ready, data: [] }, "")).toContain("explicitly");
    expect(mcpApplicationSelectionError({ ...ready, data: [] }, "none")).toBeNull();
    expect(mcpApplicationSelectionError(ready, "none")).toBeNull();
    expect(mcpApplicationSelectionError(ready, "example-app")).toBeNull();
  });
  it("recovers on successful retry but never downgrades a removed application to org-only", () => {
    expect(mcpApplicationSelectionError({ ...ready, error: "503 unavailable" }, "example-app")).not.toBeNull();
    expect(mcpApplicationSelectionError({ ...ready, loading: true }, "example-app")).not.toBeNull();
    expect(mcpApplicationSelectionError(ready, "example-app")).toBeNull();
    expect(mcpApplicationSelectionError({ ...ready, data: [] }, "example-app")).toContain("no longer enabled");
  });
});

describe("mcpActorLabel", () => {
  const tokens = { principalUserId: "88", names: { "token-a": "example-app" } };
  it("tells the caller, the organization's token and a member answered through a token apart", () => {
    expect(mcpActorLabel({ actor_id: "7", grant_id: "token-a" }, "7", tokens)).toBe("You");
    expect(mcpActorLabel({ actor_id: "88", grant_id: "token-a" }, "7", tokens)).toBe("Token example-app");
    expect(mcpActorLabel({ actor_id: "88", grant_id: "revoked-long-ago" }, "7", tokens)).toBe("Organization token");
    expect(mcpActorLabel({ actor_id: "9", grant_id: "token-a" }, "7", tokens)).toBe("User 9 via token example-app");
    expect(mcpActorLabel({ actor_id: "9", grant_id: "oauth-grant" }, "7", tokens)).toBe("User 9");
    expect(mcpActorLabel({ actor_id: "9", grant_id: "" }, "7")).toBe("User 9");
  });
});
