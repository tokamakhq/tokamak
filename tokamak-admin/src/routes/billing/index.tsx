import { createFileRoute } from "@tanstack/react-router";
import { BillingOverview } from "@/components/admin/billing/billing-overview";

export const Route = createFileRoute("/billing/")({ component: BillingOverview });
