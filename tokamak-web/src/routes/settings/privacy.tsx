import { createFileRoute, redirect } from "@tanstack/react-router";

// Privacy was a page of static prose with no control on it. It is now a
// section at the bottom of Preferences, in the Account area.
export const Route = createFileRoute("/settings/privacy")({
  beforeLoad: () => {
    throw redirect({ to: "/account/preferences" as "/", replace: true });
  },
});
