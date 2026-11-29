import { createFileRoute } from "@tanstack/react-router";
import { PlatformSettings } from "@/components/admin/platform-settings";

export const Route = createFileRoute("/platform-settings")({
  component: PlatformSettings,
});
