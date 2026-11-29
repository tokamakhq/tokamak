export type OAuthCallbackSnapshot = {
  code: string | null;
  state: string | null;
  hasProviderError: boolean;
};

type CallbackLocation = {
  pathname: string;
  search: string;
  hash?: string;
};

type CallbackHistory = {
  state: unknown;
  replaceState: (state: unknown, unused: string, url?: string | null) => void;
};

/**
 * Capture only the values needed by the callback, then remove query and
 * fragment data before any validation, network work, or UI error rendering.
 * The caller supplies browser objects so this boundary stays easy to test.
 */
export function snapshotAndCleanOAuthCallback(
  location: CallbackLocation,
  history: CallbackHistory,
): OAuthCallbackSnapshot {
  const params = new URLSearchParams(location.search);
  const snapshot: OAuthCallbackSnapshot = {
    code: params.get("code"),
    state: params.get("state"),
    hasProviderError: params.has("error"),
  };

  history.replaceState(history.state, "", location.pathname);
  return snapshot;
}
