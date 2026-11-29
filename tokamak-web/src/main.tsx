import { StrictMode } from "react";
import { createRoot } from "react-dom/client";
import { RouterProvider, createRouter } from "@tanstack/react-router";
import "./index.css";
import { NotFoundPage } from "./components/not-found-page";
import { RoutePending } from "./components/route-pending";
import { installChunkReload } from "./lib/chunk-reload";
import { prefetchSignedInWorkspace } from "./lib/boot-prefetch";

// Import the generated route tree
import { routeTree } from "./routeTree.gen";

// Route components are code-split (autoCodeSplitting in vite.config.ts); a
// stale tab that asks for a chunk a newer deploy removed reloads once.
installChunkReload();

// A signed-in cold load starts the workspace's first reads (organizations,
// RBAC snapshot, feature switches) now, in parallel with the route chunks,
// instead of after the page has rendered. See boot-prefetch.ts.
prefetchSignedInWorkspace(window.location.pathname);

// Create a new router instance. Paths no route claims — old /admin/platform
// and /admin/members bookmarks among them — render NotFoundPage instead of the
// router's bare "Not Found". RoutePending covers a route chunk that is slow to
// arrive (after the router's default pending delay).
const router = createRouter({
  routeTree,
  defaultNotFoundComponent: NotFoundPage,
  defaultPendingComponent: RoutePending,
  // Hovering or focusing a link fetches that route's code (and runs its
  // cached access check), so the click does not start with a chunk download.
  defaultPreload: "intent",
});
// The first page's code is requested now, beside its access check. The router
// asks for a route's chunk only once that route's beforeLoad has resolved, so
// on a guarded page (People, Organization settings) the organization and RBAC
// reads and the chunk download ran one after the other. These are the chunks
// the navigation is about to request anyway; a failure here is left to it.
for (const route of router.getMatchedRoutes(window.location.pathname)[0]) {
  void router.loadRouteChunk(route)?.catch(() => {});
}
// Only a completed navigation may resume analytics suppressed by index.html.
// URL scrubbing alone leaves the document on the callback and must not resume it.
router.subscribe("onResolved", () => {
  window.dispatchEvent(new Event("tokamak:oauth-navigation-clean"));
});

// Register the router instance for type safety
declare module "@tanstack/react-router" {
  interface Register {
    router: typeof router;
  }
}

createRoot(document.getElementById("root")!).render(
  <StrictMode>
    <RouterProvider router={router} />
  </StrictMode>,
);
