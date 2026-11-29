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

/** Capture the exchange inputs and scrub callback data before any async work. */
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
