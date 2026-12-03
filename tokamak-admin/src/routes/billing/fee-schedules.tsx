import { createFileRoute } from "@tanstack/react-router";
import { withBillingGate } from "@/components/admin/billing/billing-gate";
import { BillingFeeSchedules } from "@/components/admin/billing/billing-fee-schedules";

export const Route = createFileRoute("/billing/fee-schedules")({ component: withBillingGate(BillingFeeSchedules) });
