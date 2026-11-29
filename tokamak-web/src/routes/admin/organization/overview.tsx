import { createFileRoute, redirect } from "@tanstack/react-router";
export const Route = createFileRoute("/admin/organization/overview")({
  beforeLoad: () => { throw redirect({ to: "/", replace: true }); },
});
