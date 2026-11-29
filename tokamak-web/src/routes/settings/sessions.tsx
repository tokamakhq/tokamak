import { createFileRoute, redirect } from "@tanstack/react-router";

// Sessions are the person's own devices, so the placeholder moved to the
// Account area.
export const Route = createFileRoute("/settings/sessions")({
  beforeLoad: () => {
    throw redirect({ to: "/account/sessions" as "/", replace: true });
  },
});
