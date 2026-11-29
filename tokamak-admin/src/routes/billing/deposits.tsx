import { createFileRoute } from "@tanstack/react-router";
import { BillingDeposits } from "@/components/admin/billing/billing-deposits";

export const Route = createFileRoute("/billing/deposits")({ component: BillingDeposits });
