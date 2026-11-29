import { createFileRoute, redirect } from "@tanstack/react-router";

// The member roster and the invitations section moved to the People
// destination. The hash-addressed invitations tab (#invite) becomes its own
// path so the bookmark keeps opening the same section.
export const Route = createFileRoute("/admin/organization/members")({
  beforeLoad: ({ location }) => {
    if (location.hash === "invite") {
      throw redirect({ to: "/people/invitations", replace: true });
    }
    throw redirect({ to: "/people/members", replace: true });
  },
});
