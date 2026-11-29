import { createFileRoute, redirect } from "@tanstack/react-router";

// Organizations is the console's home: under the Platform -> Organization
// wall it is where a platform operator does most of their work, and where
// "Impersonate owner" lives.
export const Route = createFileRoute("/")({
  beforeLoad: () => {
    throw redirect({ to: "/organizations" });
  },
});
