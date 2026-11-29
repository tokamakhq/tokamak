import { create } from "zustand";
import { persist } from "zustand/middleware";
import { decodeJWT, extractUserFromTokens, isSelfIssuedSession, refreshKeycloakToken, refreshLocalToken } from "@/lib/oauth";
import { fetchJsonWithAuth, registerAuthStore } from "@/lib/api-client";
import { getAuthConfig } from "@/services/auth-config-service";
import { resetIdentityScopedStores } from "@/stores/organization-admin-reset";
import { hasSeenOrganizationWelcome, rememberOrganizationWelcome } from "@/lib/organization-welcome-memory";

declare const TOKAMAK_API_BASE_URL: string;

let refreshTimer: ReturnType<typeof setTimeout> | null = null;

/** Schedule a proactive token refresh 2 minutes before the access token expires. */
function scheduleProactiveRefresh(accessToken: string) {
  if (refreshTimer) {
    clearTimeout(refreshTimer);
    refreshTimer = null;
  }
  try {
    const claims = decodeJWT(accessToken);
    const exp = claims.exp as number | undefined;
    if (!exp) return;
    const bufferMs = 2 * 60 * 1000; // refresh 2 min before expiry
    const msUntilRefresh = exp * 1000 - Date.now() - bufferMs;
    if (msUntilRefresh <= 0) {
      // Token already close to expiry — refresh immediately
      useAuth.getState().refreshAccessToken().catch(() => {});
      return;
    }
    refreshTimer = setTimeout(() => {
      useAuth.getState().refreshAccessToken().catch(() => {});
    }, msUntilRefresh);
  } catch {
    // Ignore decode errors — reactive refresh still works as fallback
  }
}

interface OriginalAdminSession {
  user: User;
  accessToken: string;
  refreshToken: string;
}

interface AuthState {
  showOrganizationWelcome: boolean;
  dismissOrganizationWelcome: () => void;
  user: User | null;
  isAuthenticated: boolean;
  accessToken: string | null;
  refreshToken: string | null;
  isImpersonating: boolean;
  originalAdmin: OriginalAdminSession | null;
  login: (user: User) => void;
  loginWithOAuth: (tokens: OAuthTokenResponse) => void;
  logout: () => Promise<void>;
  refreshAccessToken: () => Promise<void>;
  startImpersonation: (tokens: { access_token: string; refresh_token: string }, targetUser: { id: string; email?: string; name?: string; picture?: string }) => void;
  stopImpersonation: () => void;
}

export const useAuth = create<AuthState>()(
  persist(
    (set, get) => ({
      showOrganizationWelcome: false,
      dismissOrganizationWelcome: () => {
        rememberOrganizationWelcome(get().user?.id);
        set({ showOrganizationWelcome: false });
      },
      user: null,
      isAuthenticated: false,
      accessToken: null,
      refreshToken: null,
      isImpersonating: false,
      originalAdmin: null,
      login: (user) => set({ user, isAuthenticated: true }),
      loginWithOAuth: (tokens) => {
        const userData = extractUserFromTokens(tokens);
        resetIdentityScopedStores();
        set({
          // Only the first sign-in on this device asks; afterwards the
          // remembered active organization opens directly.
          showOrganizationWelcome: !hasSeenOrganizationWelcome(userData.id),
          user: {
            id: userData.id,
            name: userData.name,
            email: userData.email,
            avatar: userData.avatar,
            pro: userData.pro,
          },
          isAuthenticated: true,
          accessToken: userData.accessToken,
          refreshToken: userData.refreshToken,
        });
        scheduleProactiveRefresh(userData.accessToken);
      },
      logout: async () => {
        set({ showOrganizationWelcome: false });
        resetIdentityScopedStores();
        try {
          const refreshToken = useAuth.getState().refreshToken;
          if (refreshToken) {
            await fetchJsonWithAuth<{ status: string }>(
              `${TOKAMAK_API_BASE_URL}auth/logout`,
              {
                method: "POST",
                body: JSON.stringify({ refresh_token: refreshToken }),
              },
            );
          }
        } catch (error) {
          // Logout failed - ignore silently
        }

        // Always clear local state, even if the API call failed
        try {
          const { useAdminStore } = await import("@/stores/admin-store");
          const { useOrganizationStore } =
            await import("@/stores/organization-store");
          useAdminStore.getState().clearAdminStatus();
          useOrganizationStore.getState().reset();
        } catch { /* ignore store cleanup errors */ }

        if (refreshTimer) {
          clearTimeout(refreshTimer);
          refreshTimer = null;
        }

        set({
          user: null,
          isAuthenticated: false,
          accessToken: null,
          refreshToken: null,
          isImpersonating: false,
          originalAdmin: null,
        });
      },
      refreshAccessToken: async () => {
        try {
          const currentRefreshToken = useAuth.getState().refreshToken;
          if (!currentRefreshToken) {
            throw new Error("No refresh token available");
          }

          // The session's own token decides where it refreshes: one
          // deployment can hold Keycloak sessions and Tokamak-issued ones
          // (emailed-code sign-in) at the same time.
          const selfIssued = isSelfIssuedSession(useAuth.getState().accessToken)
            ?? (await getAuthConfig()).auth_mode === "preview_local";
          const data = selfIssued
            ? await refreshLocalToken(currentRefreshToken)
            : await refreshKeycloakToken(currentRefreshToken);

          set({
            accessToken: data.access_token,
            refreshToken: data.refresh_token,
          });
          scheduleProactiveRefresh(data.access_token);
        } catch (error) {
          // Token refresh failed
          set({
            user: null,
            isAuthenticated: false,
            accessToken: null,
            refreshToken: null,
            isImpersonating: false,
            originalAdmin: null,
          });
          throw error;
        }
      },
      startImpersonation: (tokens, targetUser) => {
        const state = get();
        if (!state.user || !state.accessToken || !state.refreshToken) {
          return;
        }

        set({
          showOrganizationWelcome: false,
          originalAdmin: {
            user: state.user,
            accessToken: state.accessToken,
            refreshToken: state.refreshToken,
          },
          user: {
            id: targetUser.id,
            name: targetUser.name ?? "",
            email: targetUser.email ?? "",
            avatar: targetUser.picture,
            pro: false,
          },
          accessToken: tokens.access_token,
          refreshToken: tokens.refresh_token,
          isImpersonating: true,
        });
        // Identity changed without a page load: drop every cache keyed to the
        // previous one. Otherwise the org switcher lists the impersonator's
        // organizations and the Members page derives "can I edit this" from
        // their role rather than the owner's — the impersonated owner lands on
        // a read-only view of the org they own.
        void resetIdentityScopedStores();
      },
      stopImpersonation: () => {
        const state = get();
        if (!state.originalAdmin) {
          return;
        }

        set({
          user: state.originalAdmin.user,
          accessToken: state.originalAdmin.accessToken,
          refreshToken: state.originalAdmin.refreshToken,
          isImpersonating: false,
          originalAdmin: null,
        });
        // Same reason as startImpersonation, in the other direction: the
        // operator must not come back holding the impersonated org's caches.
        void resetIdentityScopedStores();
      },
    }),
    {
      name: "auth-storage",
      onRehydrateStorage: () => (state) => {
        if (state?.accessToken && state.isAuthenticated) {
          scheduleProactiveRefresh(state.accessToken);
        }
      },
    },
  ),
);

// The API client reads the session through this store; see registerAuthStore.
registerAuthStore(useAuth);
