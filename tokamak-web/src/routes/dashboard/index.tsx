import { createFileRoute, redirect } from "@tanstack/react-router";

// The API Dashboard merged into the Account area — keep old URLs working.
export const Route = createFileRoute("/dashboard/")({
  beforeLoad: () => {
    throw redirect({ to: "/account" as "/", replace: true });
  },
});
