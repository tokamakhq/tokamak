import { createFileRoute, redirect } from "@tanstack/react-router";

// The API Dashboard merged into the Account area — keep old URLs working.
export const Route = createFileRoute("/dashboard/api-keys")({
  beforeLoad: () => {
    throw redirect({ to: "/account/api-keys" as "/", replace: true });
  },
});
