import { useEffect } from "react";
import { Link, useNavigate } from "@tanstack/react-router";
import { PageHeader } from "@tokamak/ui";

import { DomainMappingsManagement } from "./domain-mappings-management";

// Legacy ?tab= bookmarks for tabs that moved to their own pages: the former
// "Environment Variable" tab grew into /platform-settings (typed widgets, hot
// reload), and the per-source "Pricing" tab was retired: sell prices and
// costs are versioned per model and offering in the Models area.
const MOVED_TABS = {
  env: "/platform-settings",
  pricing: "/models",
} as const;

export function AdminSettings() {
  const navigate = useNavigate();

  useEffect(() => {
    if (typeof window === "undefined") return;
    const tab = new URLSearchParams(window.location.search).get("tab");
    if (tab === "env" || tab === "pricing") {
      navigate({ to: MOVED_TABS[tab], replace: true });
    }
  }, [navigate]);

  return (
    <div className="space-y-6">
      <PageHeader
        title="Settings"
        description={
          <>
            Email-domain mappings. Model sell prices and costs are set per model and offering in{" "}
            <Link to="/models" className="underline underline-offset-2">
              Models
            </Link>
            .
          </>
        }
      />

      <DomainMappingsManagement />
    </div>
  );
}
