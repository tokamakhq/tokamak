import { useEffect } from "react";

import { useAdminStore } from "@/stores/admin-store";
import { usePlatformRbacStore } from "@/stores/platform-rbac-store";
import { useAuth } from "@/stores/auth-store";

// SidebarAccessLoader renders nothing. It exists to load the access state the
// rail gates on: internal-access and admin status, plus the platform RBAC
// snapshot that OrganizationNav filters its items against.
//
// Previously this was split between NavMain (internal access) and NavUser
// (admin status, platform access) — the second of which was a user MENU that
// happened to carry two unrelated loads as a side effect. Removing that menu
// would have silently taken the loads with it and left the Organization group
// gated on state nobody fetched, so they moved here, where the name says what
// the component is for.
export function SidebarAccessLoader() {
  const user = useAuth((state) => state.user);
  const isLoggedIn = !!user;

  const checkInternalAccess = useAdminStore((state) => state.checkInternalAccess);
  const checkAdminStatus = useAdminStore((state) => state.checkAdminStatus);
  const loadPlatformAccess = usePlatformRbacStore((s) => s.loadPlatformAccess);
  const resetPlatformAccess = usePlatformRbacStore((s) => s.reset);

  useEffect(() => {
    if (isLoggedIn) {
      checkInternalAccess();
      checkAdminStatus();
      void loadPlatformAccess();
    } else {
      resetPlatformAccess();
    }
  }, [
    isLoggedIn,
    checkInternalAccess,
    checkAdminStatus,
    loadPlatformAccess,
    resetPlatformAccess,
  ]);

  return null;
}
