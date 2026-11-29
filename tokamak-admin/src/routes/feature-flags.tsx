import { createFileRoute } from "@tanstack/react-router";
import { FeatureFlagsManagement } from "@/components/admin/feature-flags-management";

export const Route = createFileRoute("/feature-flags")({ component: FeatureFlagsManagement });
