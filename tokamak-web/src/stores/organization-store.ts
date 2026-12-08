import { create } from "zustand";
import {
  organizationService,
  type UserOrganization,
} from "@/services/organization-service";
import { ApiError } from "@/lib/api-client";


// A freshly-created org's membership is mirrored to auth asynchronously via
// an outbox dispatcher that ticks every ~5s (services/core/internal/infra
// /jobs/auth_sync_dispatcher_job.go) — switching into it immediately can 403
// with "not a member of organization" before that mirror lands. Callers that
// just created the org can opt into retrying with backoff via
// switchOrganization's `retryOnPendingMembership` option; ordinary switches
// (e.g. the sidebar dropdown) default to no retry, since a 403 there usually
// means the caller genuinely isn't a member (stale org list, removed access)
// and retrying for 14s would only delay a correct error.
const PENDING_MEMBERSHIP_RETRY_DELAYS_MS = [2000, 2000, 4000, 6000];
let identityGeneration = 0;
let pendingOrganizations: Promise<void> | null = null;

function wait(ms: number): Promise<void> {
  return new Promise((resolve) => setTimeout(resolve, ms));
}

function isPendingMembershipError(err: unknown): boolean {
  return err instanceof ApiError && err.status === 403;
}

interface SwitchOrganizationOptions {
  retryOnPendingMembership?: boolean;
  returnTo?: string;
}

interface OrganizationState {
  organizations: UserOrganization[];
  workspaceOnly: boolean;
  activeOrganizationId: number | null;
  // True once fetchOrganizations has completed successfully at least once.
  // Distinguishes "confirmed zero organizations" from "haven't loaded yet" —
  // callers gating navigation on organizations.length === 0 (e.g. redirecting
  // to the create-organization onboarding page) must wait for this to avoid
  // firing on the initial empty state before the fetch resolves.
  organizationsLoaded: boolean;
  isLoading: boolean;
  isSwitching: boolean;
  lastError: string | null;
  fetchOrganizations: (force?: boolean, signal?: AbortSignal) => Promise<void>;
  // adoptOrganizations takes a GET /v1/me/organizations answer the caller
  // already holds (the post-login bootstrap's last read) exactly as
  // fetchOrganizations would have stored it.
  adoptOrganizations: (organizations: UserOrganization[]) => void;
  switchOrganization: (
    organizationId: number,
    options?: SwitchOrganizationOptions,
  ) => Promise<void>;
  reset: () => void;
}

// resolveActiveOrganization answers "which org am I acting in" from a loaded
// store. The `active` flag alone is not enough: GET /v1/me/organizations
// reports active=false on EVERY row for a user who has never set one — the
// impersonated-owner case, among others — so callers that only read the flag
// silently see no organization and fall back to read-only. The store's own
// fallback (first membership) is the same one the gateway applies, so this
// keeps the UI and the backend agreeing on the target org.
export function resolveActiveOrganization(
  organizations: UserOrganization[],
  activeOrganizationId: number | null,
): UserOrganization | undefined {
  return (
    organizations.find((o) => o.active) ??
    organizations.find((o) => o.id === activeOrganizationId) ??
    organizations[0]
  );
}

function loadedState(organizations: UserOrganization[]) {
  // The gateway is expected to always flag one org as active, but fall
  // back to the first org in the list if none is flagged (e.g. a stale
  // membership state) rather than leaving activeOrganizationId null,
  // which would silently break every org-scoped fetch downstream.
  const activeOrganizationId =
    organizations.find((o) => o.active)?.id ?? organizations[0]?.id ?? null;
  return {
    organizations,
    activeOrganizationId,
    organizationsLoaded: true,
    isLoading: false,
    lastError: null,
  };
}

export const useOrganizationStore = create<OrganizationState>((set, get) => ({
  organizations: [],
  workspaceOnly: false,
  activeOrganizationId: null,
  organizationsLoaded: false,
  isLoading: false,
  isSwitching: false,
  lastError: null,

  async fetchOrganizations(force = false, signal?: AbortSignal) {
    if (pendingOrganizations) return pendingOrganizations;
    if (!force && get().organizationsLoaded) return;
    const generation = identityGeneration;
    set({ isLoading: true, lastError: null });
    const request = (async () => {
    try {
      const resp = await organizationService.listMine(signal);
      if (generation !== identityGeneration) return;
      set({ ...loadedState(resp.data ?? []), workspaceOnly: resp.workspace_only === true });
    } catch (err) {
      if (generation !== identityGeneration) return;
      set({
        isLoading: false,
        lastError: err instanceof Error ? err.message : String(err),
      });
    }
    })();
    pendingOrganizations = request;
    try { await request; } finally {
      if (pendingOrganizations === request) pendingOrganizations = null;
    }
  },

  adoptOrganizations(organizations) {
    set(loadedState(organizations));
  },

  async switchOrganization(organizationId, options = {}) {
    if (organizationId === get().activeOrganizationId || get().isSwitching) return;
    set({ isSwitching: true, lastError: null });
    const generation = identityGeneration;
    const retryDelays = options.retryOnPendingMembership
      ? PENDING_MEMBERSHIP_RETRY_DELAYS_MS
      : [];
    for (let attempt = 0; ; attempt++) {
      // Wait before every attempt covered by retryDelays, including the
      // first — a fresh org's membership mirror is almost never ready
      // immediately, so an undelayed first attempt just wastes a round trip
      // on a guaranteed 403.
      if (attempt < retryDelays.length) {
        await wait(retryDelays[attempt]);
      }
      try {
        if (generation !== identityGeneration) return;
        await organizationService.setActive(organizationId);
        if (generation !== identityGeneration) return;
        // The active org scopes every downstream surface (models, usage,
        // members, ...), so hard-reload and let all data refetch under the
        // new active org. The gateway reads active_organization_id live, so
        // no token refresh is required — a reload is enough.
        const returnTo = options.returnTo;
        window.location.assign(returnTo?.startsWith("/") && !returnTo.startsWith("//") ? returnTo : "/");
        return;
      } catch (err) {
        if (generation !== identityGeneration) return;
        if (isPendingMembershipError(err) && attempt + 1 < retryDelays.length) {
          continue;
        }
        set({
          isSwitching: false,
          lastError: err instanceof Error ? err.message : String(err),
        });
        throw err;
      }
    }
  },

  reset() {
    identityGeneration += 1;
    pendingOrganizations = null;
    set({
      organizations: [],
      workspaceOnly: false,
      activeOrganizationId: null,
      organizationsLoaded: false,
      isLoading: false,
      isSwitching: false,
      lastError: null,
    });
  },
}));
