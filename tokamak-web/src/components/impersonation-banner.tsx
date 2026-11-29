import { AlertTriangle, X } from "lucide-react";
import { Button } from "@tokamak/ui";

import { useAuth } from "@/stores/auth-store";

// The way back out of an impersonation session. Rendered above the shell so it
// is reachable from every route. Styled with the semantic warning token, not a
// palette hue, so it follows the theme like everything else.
export function ImpersonationBanner() {
  const isImpersonating = useAuth((s) => s.isImpersonating);
  const user = useAuth((s) => s.user);
  const stopImpersonation = useAuth((s) => s.stopImpersonation);

  if (!isImpersonating) return null;

  return (
    <div
      role="status"
      className="sticky top-0 z-[100] flex items-center justify-between gap-3 border-b border-warning/40 bg-warning/15 px-4 py-2 text-sm"
    >
      <div className="flex items-center gap-2 font-medium">
        <AlertTriangle className="size-4 shrink-0 text-warning" />
        <span>
          Impersonating <strong>{user?.email ?? user?.name ?? user?.id}</strong>
        </span>
      </div>
      <Button variant="outline" size="xs" onClick={stopImpersonation} className="gap-1.5">
        <X />
        Stop impersonating
      </Button>
    </div>
  );
}
