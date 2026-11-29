import { createFileRoute, redirect } from "@tanstack/react-router";

// /profile duplicated the profile page — the same User, API keys and Usage
// panels mounted twice under two URLs. The console keeps one of each, so this
// is a redirect rather than a deletion: the page is gone, but the bookmarks are
// not.
export const Route = createFileRoute("/profile/")({
  beforeLoad: () => {
    throw redirect({ to: "/account" as "/", replace: true });
  },
});
