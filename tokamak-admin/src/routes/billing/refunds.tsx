import { createFileRoute } from "@tanstack/react-router";
import { withBillingGate } from "@/components/admin/billing/billing-gate";
import { BillingRefunds } from "@/components/admin/billing/billing-refunds";

export const Route = createFileRoute("/billing/refunds")({ component: withBillingGate(BillingRefunds) });
