import { createFileRoute } from "@tanstack/react-router";
import { withBillingGate } from "@/components/admin/billing/billing-gate";
import { BillingPaymentEvents } from "@/components/admin/billing/billing-payment-events";

export const Route = createFileRoute("/billing/payment-events")({ component: withBillingGate(BillingPaymentEvents) });
