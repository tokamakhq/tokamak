import { createFileRoute } from "@tanstack/react-router";
import { withBillingGate } from "@/components/admin/billing/billing-gate";
import { BillingDeposits } from "@/components/admin/billing/billing-deposits";

export const Route = createFileRoute("/billing/deposits")({ component: withBillingGate(BillingDeposits) });
