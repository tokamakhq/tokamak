import { createFileRoute } from "@tanstack/react-router";
import { AudioSettingsPage } from "@/components/admin/audio-settings";

export const Route = createFileRoute("/audio")({ component: AudioSettingsPage });
