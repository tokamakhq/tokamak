import { createFileRoute } from "@tanstack/react-router";
import { useSyncExternalStore } from "react";
import { useAuth } from "@/stores/auth-store";
import { AppShell } from "@/components/workspace/app-shell";
import { CustomerHome } from "@/components/workspace/customer-home";
import { LandingPage } from "@/components/landing";

function HomePage() {
  const isAuthenticated = useAuth((s) => s.isAuthenticated);
  const isHydrated = useSyncExternalStore(
    useAuth.persist.onFinishHydration,
    () => useAuth.persist.hasHydrated(),
  );

  // Wait for the persisted auth state to rehydrate before deciding what to
  // render, otherwise a signed-in user briefly flashes the landing page.
  if (!isHydrated) {
    return null;
  }

  // Signed-in users get the app home; everyone else sees the marketing landing.
  if (isAuthenticated) {
    return (
      <AppShell>
        <CustomerHome />
      </AppShell>
    );
  }

  return <LandingPage />;
}

export const Route = createFileRoute("/")({ component: HomePage });
