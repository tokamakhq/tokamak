import { describe, expect, it, vi } from "vitest";
import { snapshotAndCleanOAuthCallback } from "./oauth-callback";

describe("snapshotAndCleanOAuthCallback", () => {
  it("preserves history state while removing callback query data", () => {
    const replaceState = vi.fn();
    const history = { state: { router: "state" }, replaceState };

    expect(
      snapshotAndCleanOAuthCallback(
        { pathname: "/auth/callback", search: "?code=credential&state=one" },
        history,
      ),
    ).toEqual({ code: "credential", state: "one", hasProviderError: false });
    expect(replaceState).toHaveBeenCalledWith({ router: "state" }, "", "/auth/callback");
  });

  it("records only an opaque provider-error flag", () => {
    const result = snapshotAndCleanOAuthCallback(
      { pathname: "/auth/callback", search: "?error=access_denied&error_description=credential" },
      { state: null, replaceState: vi.fn() },
    );

    expect(result).toEqual({ code: null, state: null, hasProviderError: true });
    expect(JSON.stringify(result)).not.toContain("credential");
  });
});
