/* eslint-disable @typescript-eslint/no-unused-vars */
let isRefreshing = false;
let refreshPromise: Promise<string> | null = null;

// The auth store cannot be imported statically (it imports this module), so it
// REGISTERS itself here when it loads, and the lazy import is only a fallback.
// Resolving it through `import()` on every cold load cost one extra network
// round trip in front of the first API call: Vite emits that lazy edge as its
// own tiny chunk, fetched only once a request needed it.
type UseAuth = typeof import("@/stores/auth-store").useAuth;
let registeredUseAuth: UseAuth | undefined;
export function registerAuthStore(useAuth: UseAuth): void {
  registeredUseAuth = useAuth;
}
async function authStore(): Promise<{ useAuth: UseAuth }> {
  if (registeredUseAuth) return { useAuth: registeredUseAuth };
  return import("@/stores/auth-store");
}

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
  const { useAuth } = await authStore();
  await useAuth.getState().refreshAccessToken();
  return useAuth.getState().accessToken!;
}

function awaitWithAbort<T>(promise: Promise<T>, signal?: AbortSignal | null): Promise<T> {
  if (!signal) return promise;
  if (signal.aborted) return Promise.reject(signal.reason);
  return new Promise<T>((resolve, reject) => {
    const abort = () => {
      signal.removeEventListener("abort", abort);
      reject(signal.reason);
    };
    signal.addEventListener("abort", abort, { once: true });
    promise.then(
      (value) => {
        signal.removeEventListener("abort", abort);
        resolve(value);
      },
      (error) => {
        signal.removeEventListener("abort", abort);
        reject(error);
      },
    );
  });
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
  const { useAuth } = await authStore();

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
        const newAccessToken = await awaitWithAbort(refreshPromise, fetchOptions.signal);
        // Retry with new token
        return fetch(url, {
          ...fetchOptions,
          headers: {
            ...headers,
            Authorization: `Bearer ${newAccessToken}`,
          },
        });
      } catch (error) {
        if (fetchOptions.signal?.aborted) throw error;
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
      const newAccessToken = await awaitWithAbort(refreshPromise, fetchOptions.signal);

      // Retry the original request with new token
      response = await fetch(url, {
        ...fetchOptions,
        headers: {
          ...headers,
          Authorization: `Bearer ${newAccessToken}`,
        },
      });
    } catch (error) {
      if (fetchOptions.signal?.aborted) throw error;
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
  const { useAuth } = await authStore();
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

// Removed: service-token fetch helpers were never called and referenced
// secrets that must not be in the browser bundle. Provider API key
// management is handled server-side by the core service.
