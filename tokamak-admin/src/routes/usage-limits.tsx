import { createFileRoute } from "@tanstack/react-router";
import { UsageLimitsManagement } from "@/components/admin/usage-limits-management";

export const Route = createFileRoute("/usage-limits")({ component: UsageLimitsManagement });
