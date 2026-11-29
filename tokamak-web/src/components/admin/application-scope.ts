import { useEffect, useRef } from "react";
import { useAuth } from "@/stores/auth-store";
import { resolveActiveOrganization, useOrganizationStore } from "@/stores/organization-store";

export const APPLICATION_SCOPE_CHANGED = "The active organization or account changed. Close this dialog and try again.";

/** A mounted view's writes/results must never escape its original tenant and identity. */
export function createApplicationScope(organizationId: number | string) {
  const userId = useAuth.getState().user?.id;
  let invalidated = false;
  const matches = () => {
    const state = useOrganizationStore.getState();
    const org = resolveActiveOrganization(state.organizations, state.activeOrganizationId);
    return !!userId && !state.isSwitching && userId === useAuth.getState().user?.id &&
      (typeof organizationId === "number" ? org?.id === organizationId : org?.public_id === organizationId);
  };
  const check = () => { if (!matches()) invalidated = true; };
  // Latch transitions, including A -> B -> A while a request is pending.
  const unsubscribeOrg = useOrganizationStore.subscribe(check);
  const unsubscribeAuth = useAuth.subscribe(check);
  check();
  return {
    current: () => { check(); return !invalidated; },
    dispose: () => { invalidated = true; unsubscribeOrg(); unsubscribeAuth(); },
  };
}

export function useApplicationScope(organizationId: number | string) {
  // Effects own subscriptions; no side effects during render (including SSR).
  const scope = useRef<(() => boolean) | null>(null);
  useEffect(() => {
    const guard = createApplicationScope(organizationId);
    scope.current = guard.current;
    return () => { guard.dispose(); scope.current = null; };
  }, [organizationId, scope]);
  return () => scope.current?.() ?? false;
}
