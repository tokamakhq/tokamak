declare const TOKAMAK_API_BASE_URL: string;
let isRefreshing = false;
let refreshPromise: Promise<string> | null = null;

export interface ApiErrorResponse {
  code: string;
  error: string;
  message: string;
}

export class ApiError extends Error {
  status: number;
  code: string;

  constructor(status: number, message: string, code: string = "") {
    super(message);
    this.status = status;
    this.code = code;
    this.name = "ApiError";
  }

  /**
   * Check if this error is a duplicate project name error.
   * Returns true if status is 409 (Conflict) and the error code contains a project ID.
   */
  isDuplicateProjectName(): boolean {
    return this.status === 409 && this.code.startsWith("proj_");
  }
}

async function refreshAccessToken(): Promise<string> {
  const { useAuth } = await import("@/stores/auth-store");
  await useAuth.getState().refreshAccessToken();
  return useAuth.getState().accessToken!;
}

interface FetchWithAuthOptions extends RequestInit {
  skipAuthRefresh?: boolean;
}

export async function fetchWithAuth(
  url: string,
  options: FetchWithAuthOptions = {},
): Promise<Response> {
  const { skipAuthRefresh = false, ...fetchOptions } = options;

  // Get auth store dynamically to avoid circular dependencies
  const { useAuth } = await import("@/stores/auth-store");

  // Add authorization header
  const headers = {
    "Content-Type": "application/json",
    Authorization: `Bearer ${useAuth.getState().accessToken}`,
    ...fetchOptions.headers,
  };

  // Make the request
  let response = await fetch(url, {
    ...fetchOptions,
    headers,
  });

  // Handle 401 - Unauthorized
  if (response.status === 401 && !skipAuthRefresh) {
    // If already refreshing, wait for that to complete
    if (isRefreshing && refreshPromise) {
      try {
        const newAccessToken = await refreshPromise;
        // Retry with new token
        return fetch(url, {
          ...fetchOptions,
          headers: {
            ...headers,
            Authorization: `Bearer ${newAccessToken}`,
          },
        });
      } catch (error) {
        // Refresh failed — save current path for redirect after re-login
        try { localStorage.setItem("auth-redirect", window.location.pathname + window.location.search); } catch { /* ignore */ }
        const { logout } = useAuth.getState();
        logout();
        throw new ApiError(401, "Session expired. Please login again.");
      }
    }

    // Start refresh process
    isRefreshing = true;
    refreshPromise = (async () => {
      try {
        const newAccessToken = await refreshAccessToken();
        return newAccessToken;
      } catch (error) {
        // Refresh failed — save current path for redirect after re-login
        try { localStorage.setItem("auth-redirect", window.location.pathname + window.location.search); } catch { /* ignore */ }
        const { logout } = useAuth.getState();
        logout();
        throw error;
      } finally {
        isRefreshing = false;
        refreshPromise = null;
      }
    })();

    try {
      const newAccessToken = await refreshPromise;

      // Retry the original request with new token
      response = await fetch(url, {
        ...fetchOptions,
        headers: {
          ...headers,
          Authorization: `Bearer ${newAccessToken}`,
        },
      });
    } catch (error) {
      throw new ApiError(401, "Session expired. Please login again.");
    }
  }

  return response;
}

const inflightGets = new Map<string, Promise<unknown>>();

/**
 * fetchJsonWithAuth for a GET that several components ask for at once (the
 * signed-in profile at boot): concurrent callers for the same URL under the
 * same session share one request. Nothing is kept once it settles, so a later
 * caller always reads fresh, and the key carries the bearer token, so a
 * sign-in, token refresh or impersonation never receives another session's
 * answer.
 */
export async function fetchJsonWithAuthShared<T>(url: string): Promise<T> {
  const { useAuth } = await import("@/stores/auth-store");
  const key = `${useAuth.getState().accessToken ?? ""} ${url}`;
  const existing = inflightGets.get(key);
  if (existing) return existing as Promise<T>;
  const request = fetchJsonWithAuth<T>(url).finally(() => {
    if (inflightGets.get(key) === request) inflightGets.delete(key);
  });
  inflightGets.set(key, request);
  return request;
}

export async function fetchJsonWithAuth<T>(
  url: string,
  options: FetchWithAuthOptions = {},
): Promise<T> {
  const response = await fetchWithAuth(url, options);

  if (!response.ok) {
    // Try to parse JSON error response from server
    let errorMessage = "Unknown error";
    let errorCode = "";

    try {
      const errorJson = (await response.json()) as ApiErrorResponse;
      errorMessage = errorJson.message || errorJson.error || errorMessage;
      errorCode = errorJson.code || "";
    } catch {
      // If JSON parsing fails, try to get text
      errorMessage = await response.text().catch(() => "Unknown error");
    }

    throw new ApiError(response.status, errorMessage, errorCode);
  }

  if (response.status === 204) {
    return undefined as T;
  }

  return response.json();
}

// There is no OpenAI-compatible inference client (formerly janProvider) in
// this codebase anymore — it was removed from tokamak-web along with
// server-side conversations. An administrative surface never had a reason to
// call the model API directly.

// Removed: service-token fetch helpers were never called and referenced
// secrets that must not be in the browser bundle. Provider API key
// management is handled server-side by the core service.
