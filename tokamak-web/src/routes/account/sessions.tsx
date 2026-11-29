import { createFileRoute } from "@tanstack/react-router";
import { ComingSoon } from "@/components/admin/coming-soon";

// Sessions is designed but only half-reachable: auth exposes rotate and sweep
// (revoke everything) but has no "list my sessions" read, so there is no device
// list to render. Shipping a lone "sign out everywhere" button under a heading
// that promises a session list would be worse than saying so.
function SessionsRoute() {
  return (
    <ComingSoon
      title="Sessions"
      description="Devices and browsers signed in to your account."
      detail="Signing out everywhere already works behind the scenes, but there is no way yet to list your active sessions — so we are building that first rather than showing you a button with nothing above it."
    />
  );
}

export const Route = createFileRoute("/account/sessions")({
  component: SessionsRoute,
});
