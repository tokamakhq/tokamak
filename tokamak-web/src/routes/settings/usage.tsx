import { createFileRoute, Link } from "@tanstack/react-router";
import { PageHeader } from "@tokamak/ui";

import { MyBudgets } from "@/components/dashboard/my-budgets";

function MyUsageRoute() {
  return (
    <div className="space-y-6">
      <PageHeader
        as="h1"
        title="Your budgets"
        description="Budgets that apply to your requests, what each has left and when it frees up. Wallet credit is checked separately."
      />
      <MyBudgets />
      <Link to="/settings/economics" className="text-sm underline">Compare workload efficiency</Link>
      <p className="text-sm">
        <Link to="/analytics" search={{ scope: "me" }} className="underline">
          Open usage & spending
        </Link>{" "}
        for request history, models and time ranges. A key attributed to a team
        also uses that team’s shared allowance.
      </p>
    </div>
  );
}

export const Route = createFileRoute("/settings/usage")({
  component: MyUsageRoute,
});
