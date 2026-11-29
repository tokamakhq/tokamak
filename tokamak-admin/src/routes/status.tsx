import { createFileRoute } from "@tanstack/react-router";
import { PlatformStatus } from "@/components/admin/platform-status";

export const Route = createFileRoute("/status")({ component: PlatformStatus });
