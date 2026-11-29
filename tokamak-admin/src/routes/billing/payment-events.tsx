import { createFileRoute } from "@tanstack/react-router";
import { BillingPaymentEvents } from "@/components/admin/billing/billing-payment-events";

export const Route = createFileRoute("/billing/payment-events")({ component: BillingPaymentEvents });
