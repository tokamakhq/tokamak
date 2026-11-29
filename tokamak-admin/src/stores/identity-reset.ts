// Drop every cache keyed to the signed-in identity.
//
// The customer app also resets its organization store here; this console has
// none — it never acts inside an organization, so there is no active-org or
// switcher state to invalidate.
import { useAdminStore } from "@/stores/admin-store";
import { useCatalogAdminStore } from "@/stores/catalog-admin-store";
import { usePlatformRbacStore } from "@/stores/platform-rbac-store";

export function resetIdentityScopedStores(): void {
  useAdminStore.getState().clearAdminStatus();
  usePlatformRbacStore.getState().reset();
  useCatalogAdminStore.getState().reset();
}
