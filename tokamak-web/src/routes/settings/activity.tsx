import { createFileRoute, redirect } from "@tanstack/react-router";

// The personal Activity page became the "Me" scope of the Analytics page,
// which renders the same series, filters and request listing plus the
// breakdowns and reliability figures it never had. The API-keys tab used to
// deep-link here as ?api_key_id=<uuid>; that pre-filter is carried across.
export const Route = createFileRoute("/settings/activity")({
  validateSearch: (search: Record<string, unknown>) => ({
    api_key_id: typeof search.api_key_id === "string" ? search.api_key_id : undefined,
  }),
  beforeLoad: ({ search }) => {
    const next: Record<string, string> = { scope: "me" };
    if (search.api_key_id) next.key = search.api_key_id;
    throw redirect({ to: "/analytics", search: next, replace: true });
  },
});
