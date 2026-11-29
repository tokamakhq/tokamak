import { createFileRoute, redirect } from "@tanstack/react-router";

// The cross-org platform usage pages are gone from this application. They
// answered "across every organization", which is the Platform side of the
// Platform -> Organization wall, and that surface ships in the tokamak-admin
// console at its own origin. What is left here is per-organization: the
// Organization scope of the Analytics page.

export const Route = createFileRoute("/usage/provider/$providerName")({
  beforeLoad: () => {
    throw redirect({ to: "/analytics", search: { scope: "org" }, replace: true });
  },
});
