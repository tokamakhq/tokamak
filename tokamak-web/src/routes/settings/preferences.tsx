import { createFileRoute, redirect } from "@tanstack/react-router";

// Preferences moved to the Account area; they are stored on this device.
export const Route = createFileRoute("/settings/preferences")({
  beforeLoad: () => {
    throw redirect({ to: "/account/preferences" as "/", replace: true });
  },
});
