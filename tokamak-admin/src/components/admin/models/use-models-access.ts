import { useEffect } from "react";

import { useCatalogAdminStore } from "@/stores/catalog-admin-store";
import { modelsAccess, usePlatformRbacStore, type SettingsAccess } from "@/stores/platform-rbac-store";

// Whether this operator may use the Models area. The server is the
// authority: the gateway checks admin.models.manage on every manage call.
// The permission projection answers first; when it lacks the permission, the
// manage API's own read (GET /v1/admin/models/manage/models) decides: 200
// shows the area (an operator the server admits, such as an allowlisted
// administrator whose projection has no grant yet), 403 the permission screen.
export function useModelsAccess(): { access: SettingsAccess; error: string | null; retry: () => void } {
  const loadPlatformAccess = usePlatformRbacStore((s) => s.loadPlatformAccess);
  const projected = usePlatformRbacStore(modelsAccess);
  const projectionError = usePlatformRbacStore((s) => s.lastError);
  const probe = useCatalogAdminStore((s) => s.manageProbe);
  const probeError = useCatalogAdminStore((s) => s.manageProbeError);
  const probeManageAccess = useCatalogAdminStore((s) => s.probeManageAccess);

  useEffect(() => {
    void loadPlatformAccess();
  }, [loadPlatformAccess]);

  useEffect(() => {
    if (projected === "denied" && probe === "idle") void probeManageAccess();
  }, [projected, probe, probeManageAccess]);

  if (projected !== "denied") {
    return { access: projected, error: projectionError, retry: () => void loadPlatformAccess(true) };
  }
  switch (probe) {
    case "allowed":
      return { access: "allowed", error: null, retry: () => {} };
    case "denied":
      return { access: "denied", error: null, retry: () => {} };
    case "error":
      return { access: "error", error: probeError, retry: () => void probeManageAccess() };
    default:
      return { access: "loading", error: null, retry: () => {} };
  }
}
