import { createFileRoute } from "@tanstack/react-router";
import { PageHeader } from "@tokamak/ui";

import { CaptureNotice } from "@/components/capture/capture-notice";
import { PreferencesSettings } from "@/components/settings/preferences-settings";

function PreferencesRoute() {
  return (
    <div className="space-y-6">
      <PageHeader
        as="h1"
        title="Preferences"
        description="Choose how Tokamak looks on this device."
      />
      <CaptureNotice />
      <PreferencesSettings />
    </div>
  );
}

export const Route = createFileRoute("/account/preferences")({
  component: PreferencesRoute,
});
