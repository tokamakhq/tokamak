import { createFileRoute } from "@tanstack/react-router";
import { UsageReportsPage } from "@/components/admin/usage-reports-page";

// Organization settings → Reports: the organization's monthly usage reports
// (org.admin). A sibling of /admin/organization/settings, joined to it by the
// General | Data capture | Reports tabs.
export const Route = createFileRoute("/admin/organization/reports")({
  component: UsageReportsPage,
});
