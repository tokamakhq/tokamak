import { AlertTriangle, X } from "lucide-react";
import { Button } from "@tokamak/ui";

import { useAuth } from "@/stores/auth-store";

// The way back out of an impersonation session.
//
// Without it the console's flagship "Impersonate owner" flow is a one-way
// door: startImpersonation swaps the operator's own tokens for the org
// owner's, and the next forced admin re-check — SignInGate on mount, or the
// admin store's visibilitychange refresh — evaluates that owner's standing,
// correctly finds they are not a platform administrator, and signs the
// operator out of their own console.
//
// Rendered above the shell rather than inside a page so it is reachable from
// every route, including any that fail to load as the impersonated user.
// Styled with the semantic warning token so it follows the theme.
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
          Acting as <strong>{user?.email ?? user?.name ?? user?.id}</strong> — recorded in the audit log
        </span>
      </div>
      <Button variant="outline" size="xs" onClick={stopImpersonation} className="gap-1.5">
        <X />
        Stop impersonating
      </Button>
    </div>
  );
}
