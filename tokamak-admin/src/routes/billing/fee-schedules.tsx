import { createFileRoute } from "@tanstack/react-router";
import { BillingFeeSchedules } from "@/components/admin/billing/billing-fee-schedules";

export const Route = createFileRoute("/billing/fee-schedules")({ component: BillingFeeSchedules });
