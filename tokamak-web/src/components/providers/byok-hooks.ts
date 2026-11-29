import { useCallback, useEffect, useRef, useState } from "react";
import { toast } from "@tokamak/ui";
import { formatInt } from "@tokamak/analytics";

import { byokService, type ProviderCredential } from "@/services/byok-service";

import { ORG_FEATURE_BYOK, orgFeatureOn, useOrgFeatures, useOrgFeaturesStore } from "@/stores/org-features-store";
import { resolveActiveOrganization, useOrganizationStore } from "@/stores/organization-store";
import { PlatformPermissions, useOrgPermission, usePlatformRbacStore } from "@/stores/platform-rbac-store";

/**
 * What the active organization's BYOK surfaces may show the caller.
 *
 * Every permission is read from the ACTIVE organization's bucket (never the
 * flattened snapshot), and every answer fails closed until both the feature
 * map and the permission snapshot are in. The gateway re-authorizes each call.
 */
export function useByokAccess() {
  const organizations = useOrganizationStore((s) => s.organizations);
  const activeOrganizationId = useOrganizationStore((s) => s.activeOrganizationId);
  const activeOrg = resolveActiveOrganization(organizations, activeOrganizationId);
  const orgId = activeOrg?.id;
  const features = useOrgFeatures(orgId);
  const loadFeatures = useOrgFeaturesStore((s) => s.load);
  useEffect(() => {
    if (orgId) void loadFeatures(orgId);
  }, [orgId, loadFeatures]);
  const canManageKeys = useOrgPermission(PlatformPermissions.OrgProvidersManage, orgId);
  const canManagePrices = useOrgPermission(PlatformPermissions.OrgModels, orgId);
  const isOrgAdmin = useOrgPermission(PlatformPermissions.OrgAdmin, orgId);
  const canViewBilling = useOrgPermission(PlatformPermissions.OrgBillingView, orgId);
  const rbacChecked = usePlatformRbacStore((s) => s.lastCheckedAt !== null);
  const rbacError = usePlatformRbacStore((s) => s.lastError);
  const loadPlatformAccess = usePlatformRbacStore((s) => s.loadPlatformAccess);
  return {
    orgId,
    orgName: activeOrg?.name,
    enabled: orgFeatureOn(features.features, ORG_FEATURE_BYOK),
    featuresKnown: features.features !== undefined,
    featuresError: features.error,
    reloadFeatures: features.reload,
    canManageKeys,
    canManagePrices,
    // GET byok/usage answers org.admin or org.billing.view.
    canViewUsage: isOrgAdmin || canViewBilling,
    rbacReady: rbacChecked && rbacError === null,
    rbacError,
    retryRbac: () => void loadPlatformAccess(true),
  };
}

export interface LoadState<T> {
  data: T | undefined;
  error: unknown;
  loading: boolean;
  reload: () => void;
}

/**
 * Loads `load()` whenever `key` changes (null: nothing to load) and on
 * reload(). A response is kept WITH the key it was fetched for and shown only
 * while that key is current, so an organization switch never displays the
 * previous organization's answer, and a late response for an old key is
 * dropped.
 */
export function useByokLoad<T>(key: string | null, load: () => Promise<T>): LoadState<T> {
  const loadRef = useRef(load);
  useEffect(() => {
    loadRef.current = load;
  });
  const [nonce, setNonce] = useState(0);
  const [state, setState] = useState<{ key: string | null; nonce: number; data?: T; error?: unknown }>({ key: null, nonce: -1 });
  useEffect(() => {
    if (key === null) return;
    let cancelled = false;
    loadRef.current().then(
      (data) => {
        if (!cancelled) setState({ key, nonce, data });
      },
      (error: unknown) => {
        if (!cancelled) setState((prev) => ({ key, nonce, error, data: prev.key === key ? prev.data : undefined }));
      },
    );
    return () => {
      cancelled = true;
    };
  }, [key, nonce]);
  const reload = useCallback(() => setNonce((n) => n + 1), []);
  const current = state.key === key && key !== null;
  return {
    data: current ? state.data : undefined,
    error: current && state.nonce === nonce ? state.error : undefined,
    loading: key !== null && (!current || state.nonce !== nonce),
    reload,
  };
}

export function errorMessage(err: unknown, fallback = "Something went wrong."): string {
  return err instanceof Error && err.message ? err.message : fallback;
}

/** Runs a key's probe and reports it; the list reloads so status and last-used stay current. */
export async function runKeyTest(credential: Pick<ProviderCredential, "id" | "alias">, onDone?: () => void) {
  try {
    const result = await byokService.testCredential(credential.id);
    if (result.ok) toast.success(`${credential.alias}: key works · ${formatInt(result.latency_ms)} ms`);
    else toast.error(`${credential.alias}: ${result.reason || "the provider rejected the key"}`);
  } catch (err) {
    toast.error(errorMessage(err, "The key could not be tested."));
  } finally {
    onDone?.();
  }
}

/** GET byok/usage for the active organization, keyed so a switch never shows another org's split. */
export function useByokUsage(orgId: number | null | undefined, days: number, enabled = true) {
  return useByokLoad(enabled && orgId ? `byok-usage:${orgId}:${days}` : null, () => byokService.getUsage(days));
}
