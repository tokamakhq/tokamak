import { createFileRoute } from "@tanstack/react-router";
import { BillingWallets } from "@/components/admin/billing/billing-wallets";

export const Route = createFileRoute("/billing/wallets")({ component: BillingWallets });
