import { createFileRoute } from "@tanstack/react-router";
import { withBillingGate } from "@/components/admin/billing/billing-gate";
import { BillingWallets } from "@/components/admin/billing/billing-wallets";

export const Route = createFileRoute("/billing/wallets")({ component: withBillingGate(BillingWallets) });
