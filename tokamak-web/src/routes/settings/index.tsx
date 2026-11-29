import { createFileRoute, redirect } from "@tanstack/react-router";

// Profile moved to the Account area with the rest of the person's own pages.
// The old address still lands there.
export const Route = createFileRoute("/settings/")({
  beforeLoad: () => {
    throw redirect({ to: "/account" as "/", replace: true });
  },
});
