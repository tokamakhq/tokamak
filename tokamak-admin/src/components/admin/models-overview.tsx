import { useEffect, useState } from "react";
import { Link } from "@tanstack/react-router";
import { ArrowRight, Database, Layers, Package } from "lucide-react";
import { Alert, AlertDescription, AlertTitle, PageHeader, StatCard } from "@tokamak/ui";

import {
  modelCatalogService,
  providerManagementService,
  providerModelService,
} from "@/services/admin-service";

interface ModelStats {
  totalProviders: number;
  activeProviders: number;
  totalModels: number;
  activeModels: number;
  totalCatalogs: number;
}

// Prices, activation and the catalog moved to the Models area, so this
// hub links only there and to the provider setup. It is no longer routed;
// /models renders the models list.
const sections = [
  {
    title: "Models",
    description: "Models, their offerings, sell prices and costs; go live and retire.",
    href: "/models",
    icon: Layers,
  },
  {
    title: "Discovery inbox",
    description: "What provider syncs listed: map it to a model, create one, or ignore it.",
    href: "/models/discovery",
    icon: Package,
  },
  {
    title: "Providers",
    description: "Upstream endpoints, their keys, and the models they expose.",
    href: "/models/providers",
    icon: Database,
  },
] as const;

// The former Models hub: three counts over the doors into the catalog.
export function ModelsOverview() {
  const [stats, setStats] = useState<ModelStats | null>(null);
  const [isLoading, setIsLoading] = useState(true);
  const [error, setError] = useState<string | null>(null);

  useEffect(() => {
    let cancelled = false;
    async function loadStats() {
      try {
        const [providersResponse, modelsResponse, catalogsResponse, activeModelsResponse] = await Promise.all([
          providerManagementService.listProviders(),
          providerModelService.listProviderModels({ limit: 1 }),
          modelCatalogService.listModelCatalogs({ limit: 1 }),
          providerModelService.listProviderModels({ active: true, limit: 1 }),
        ]);
        if (cancelled) return;
        const providersList = providersResponse.data || [];
        setStats({
          totalProviders: providersResponse.total || providersList.length || 0,
          activeProviders: providersList.filter((p) => p.active).length,
          totalModels: modelsResponse.total || 0,
          activeModels: activeModelsResponse.total || 0,
          totalCatalogs: catalogsResponse.total || 0,
        });
      } catch (err) {
        console.error("Failed to load model stats:", err);
        if (!cancelled) setError("Failed to load model statistics");
      } finally {
        if (!cancelled) setIsLoading(false);
      }
    }
    void loadStats();
    return () => {
      cancelled = true;
    };
  }, []);

  return (
    <>
      <PageHeader
        as="h1"
        title="Models"
        description="Providers, the models they expose, the canonical catalog, and pricing."
      />

      {error && (
        <Alert variant="destructive">
          <AlertTitle>Could not load statistics</AlertTitle>
          <AlertDescription>{error}</AlertDescription>
        </Alert>
      )}

      <div className="grid gap-4 sm:grid-cols-3">
        <StatCard
          label="Providers"
          value={stats?.totalProviders ?? 0}
          hint={`${stats?.activeProviders ?? 0} active`}
          icon={<Database />}
          tone="primary"
          loading={isLoading}
        />
        <StatCard
          label="Models"
          value={stats?.totalModels ?? 0}
          hint={`${stats?.activeModels ?? 0} active`}
          icon={<Package />}
          tone="info"
          loading={isLoading}
        />
        <StatCard
          label="Catalog entries"
          value={stats?.totalCatalogs ?? 0}
          hint="Canonical model ids"
          icon={<Layers />}
          loading={isLoading}
        />
      </div>

      <div className="grid gap-3 sm:grid-cols-2">
        {sections.map(({ href, icon: Icon, title, description }) => (
          <Link
            key={href}
            to={href}
            className="group flex items-start gap-3 rounded-lg border border-border bg-card px-4 py-3.5 text-card-foreground transition-colors hover:bg-muted/50 focus-visible:outline-none focus-visible:ring-2 focus-visible:ring-ring/50"
          >
            <span
              aria-hidden="true"
              className="mt-0.5 flex size-8 shrink-0 items-center justify-center rounded-md bg-primary/10 text-primary [&_svg]:size-4"
            >
              <Icon />
            </span>
            <span className="min-w-0 flex-1">
              <span className="block text-sm font-medium">{title}</span>
              <span className="mt-0.5 block text-sm text-muted-foreground">{description}</span>
            </span>
            <ArrowRight className="mt-1 size-4 shrink-0 text-muted-foreground transition-transform group-hover:translate-x-0.5" />
          </Link>
        ))}
      </div>
    </>
  );
}
