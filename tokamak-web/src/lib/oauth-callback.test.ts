import { describe, expect, it, vi } from "vitest";
import { snapshotAndCleanOAuthCallback } from "./oauth-callback";

describe("snapshotAndCleanOAuthCallback", () => {
  it("captures code/state once and removes query and fragment", () => {
    const replaceState = vi.fn();
    const history = { state: { router: "state" }, replaceState };

    const result = snapshotAndCleanOAuthCallback(
      { pathname: "/auth/callback", search: "?code=credential&state=one", hash: "#error_description=leak" },
      history,
    );

    expect(result).toEqual({ code: "credential", state: "one", hasProviderError: false });
    expect(replaceState).toHaveBeenCalledWith({ router: "state" }, "", "/auth/callback");
  });

  it("does not expose provider error details", () => {
    const replaceState = vi.fn();
    const result = snapshotAndCleanOAuthCallback(
      { pathname: "/auth/callback", search: "?error=access_denied&error_description=credential" },
      { state: null, replaceState },
    );

    expect(result).toEqual({ code: null, state: null, hasProviderError: true });
    expect(JSON.stringify(result)).not.toContain("credential");
  });
});
