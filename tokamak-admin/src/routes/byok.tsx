import { createFileRoute } from "@tanstack/react-router";
import { ByokOverviewPage } from "@/components/admin/byok-overview";

export const Route = createFileRoute("/byok")({ component: ByokOverviewPage });
