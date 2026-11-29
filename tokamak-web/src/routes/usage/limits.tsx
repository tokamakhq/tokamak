import { createFileRoute, redirect } from "@tanstack/react-router";

// Not folded into Activity like its siblings: this one was always about the
// caller's OWN limits, which live in the Account group.
export const Route = createFileRoute("/usage/limits")({
  beforeLoad: () => {
    throw redirect({ to: "/settings/usage", replace: true });
  },
});
