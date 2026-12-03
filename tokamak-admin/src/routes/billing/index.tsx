import { createFileRoute } from "@tanstack/react-router";
import { withBillingGate } from "@/components/admin/billing/billing-gate";
import { BillingOverview } from "@/components/admin/billing/billing-overview";

export const Route = createFileRoute("/billing/")({ component: withBillingGate(BillingOverview) });
