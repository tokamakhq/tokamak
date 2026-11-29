import { StrictMode } from "react";
import { createRoot } from "react-dom/client";
import { RouterProvider, createRouter } from "@tanstack/react-router";

import { routeTree } from "./routeTree.gen";
import { RoutePending } from "./components/route-pending";
import { installChunkReload } from "./lib/chunk-reload";
import "./index.css";

// Route components are code-split (autoCodeSplitting in vite.config.ts); a
// stale tab that asks for a chunk a newer deploy removed reloads once.
installChunkReload();

const router = createRouter({ routeTree, defaultPendingComponent: RoutePending });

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
