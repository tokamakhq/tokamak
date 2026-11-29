import { createFileRoute, redirect } from "@tanstack/react-router";

// API keys are the caller's own, so they live in the Account area. The query
// and hash ride along: #create-key and #agent-<id> open a dialog on arrival.
export const Route = createFileRoute("/settings/api-keys")({
  beforeLoad: ({ location }) => {
    throw redirect({ to: "/account/api-keys" as "/", search: location.search, hash: location.hash, replace: true });
  },
});
