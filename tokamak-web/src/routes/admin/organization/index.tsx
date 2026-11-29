import { createFileRoute, redirect } from "@tanstack/react-router";

export const Route = createFileRoute("/admin/organization/")({
  beforeLoad: () => {
    throw redirect({ to: "/admin/organization/overview" });
  },
});
