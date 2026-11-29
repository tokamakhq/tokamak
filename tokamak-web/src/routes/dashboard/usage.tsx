import { createFileRoute, redirect } from "@tanstack/react-router";

// The API Dashboard's usage view became Budgets & limits — keep old URLs working.
export const Route = createFileRoute("/dashboard/usage")({
  beforeLoad: () => {
    throw redirect({ to: "/settings/usage" as const, replace: true });
  },
});
