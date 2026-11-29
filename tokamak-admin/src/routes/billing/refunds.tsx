import { createFileRoute } from "@tanstack/react-router";
import { BillingRefunds } from "@/components/admin/billing/billing-refunds";

export const Route = createFileRoute("/billing/refunds")({ component: BillingRefunds });
