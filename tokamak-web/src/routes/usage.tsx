import { createFileRoute, Outlet } from "@tanstack/react-router";

// Layout only — deliberately NOT a redirect.
//
// A beforeLoad redirect here runs before every child and swallows them, which
// would send /usage/limits to Activity along with the rest. That one is about
// the caller's OWN limits and belongs under Account, so each child names its
// own destination and this route just renders them.
export const Route = createFileRoute("/usage")({
  component: () => <Outlet />,
});
