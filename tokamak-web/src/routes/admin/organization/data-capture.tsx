import { createFileRoute } from "@tanstack/react-router";
import { CaptureSettingsPage } from "@/components/capture/capture-settings-page";

// Organization settings → Data capture: what the organization records, where
// it goes and for how long (org.admin). A sibling of /admin/organization/settings,
// joined to it by the General | Data capture tabs.
export const Route = createFileRoute("/admin/organization/data-capture")({
  component: CaptureSettingsPage,
});
