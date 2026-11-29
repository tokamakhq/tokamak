import { createFileRoute, redirect } from "@tanstack/react-router";
export const Route = createFileRoute("/admin/organization/api-keys")({
  beforeLoad: ({ location }) => { throw redirect({ to: "/account/api-keys" as "/", search: location.search, hash: location.hash, replace: true }); },
});
