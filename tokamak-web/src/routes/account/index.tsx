import { createFileRoute } from "@tanstack/react-router";
import { PageHeader } from "@tokamak/ui";

import { UserTab } from "@/components/profile/user-tab";

function ProfileRoute() {
  return (
    <div className="space-y-6">
      <PageHeader
        as="h1"
        title="Profile"
        description="The account you are signed in with."
      />
      <UserTab />
    </div>
  );
}

export const Route = createFileRoute("/account/")({
  component: ProfileRoute,
});
