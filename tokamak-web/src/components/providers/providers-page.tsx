import { useState, type ReactNode } from "react";
import { Activity, GitBranch, KeyRound, Plus, Tag } from "lucide-react";
import { Button, PageHeader, Tabs, TabsContent, TabsList, TabsTrigger } from "@tokamak/ui";
import { ErrorBanner } from "@tokamak/analytics";

import { byokService, isByokDisabled, type ProviderKind } from "@/services/byok-service";
import { ActivityTab } from "./activity-tab";
import { AddKeySheet } from "./add-key-sheet";
import { ByokDisabled } from "./byok-disabled";
import { errorMessage, useByokAccess, useByokLoad } from "./byok-hooks";
import { BYOK_DOCS_HREF, type ProvidersTab } from "./byok-model";
import { EmptyProviders } from "./empty-providers";
import { KeyDetailSheet } from "./key-detail-sheet";
import { KeysTab } from "./keys-tab";
import { MemberProvidersView } from "./member-view";
import { PricesTab } from "./prices-tab";
import { RoutingCard } from "./routing-card";

const DESCRIPTION = "Route requests through your own provider accounts. Your contract, your rate limits, your invoice.";

/**
 * Providers (BYOK): the organization's own provider keys. Holders of
 * org.providers.manage (owners and admins) manage keys, mappings and routing;
 * org.models.manage edits internal prices; every other member sees which
 * models the organization's keys serve. Nothing renders until the `byok`
 * feature resolves ON for the active organization.
 */
export function ProvidersPage({ tab, onTab }: { tab: ProvidersTab; onTab: (tab: ProvidersTab) => void }) {
  const access = useByokAccess();
  if (access.rbacError) {
    return (
      <Frame>
        <ErrorBanner message="Could not load your permissions, so Providers is unavailable until they are." onRetry={access.retryRbac} />
      </Frame>
    );
  }
  if (access.featuresError) {
    return (
      <Frame>
        <ErrorBanner message="Could not check whether bring your own key is enabled for this organization." onRetry={access.reloadFeatures} />
      </Frame>
    );
  }
  if (!access.orgId || !access.featuresKnown || !access.rbacReady) {
    return (
      <Frame>
        <p role="status" className="text-sm text-muted-foreground">Checking access…</p>
      </Frame>
    );
  }
  if (!access.enabled) return <ByokDisabled />;
  if (!access.canManageKeys) return <MemberProvidersView key={access.orgId} orgId={access.orgId} orgName={access.orgName} />;
  return <ManageProviders key={access.orgId} tab={tab} onTab={onTab} access={access} />;
}

function Frame({ children, description = DESCRIPTION }: { children: ReactNode; description?: string }) {
  return (
    <div className="min-w-0 space-y-6">
      <PageHeader as="h1" title="Providers" description={description} />
      {children}
    </div>
  );
}

type Access = ReturnType<typeof useByokAccess>;

function ManageProviders({ tab, onTab, access }: { tab: ProvidersTab; onTab: (tab: ProvidersTab) => void; access: Access }) {
  const orgId = access.orgId!;
  const list = useByokLoad(`credentials:${orgId}`, byokService.listCredentials);
  const templates = useByokLoad(`templates:${orgId}`, byokService.listTemplates);
  const [adding, setAdding] = useState<{ kind?: ProviderKind } | null>(null);
  const [detailId, setDetailId] = useState<string | null>(null);
  const [rotateOnOpen, setRotateOnOpen] = useState(false);
  const [bulkOpen, setBulkOpen] = useState(false);

  if (isByokDisabled(list.error)) return <ByokDisabled />;

  const credentials = list.data?.credentials ?? [];
  const settings = list.data?.settings;
  const empty = list.data !== undefined && credentials.length === 0;
  const openDetail = (id: string, rotate = false) => {
    setRotateOnOpen(rotate);
    setDetailId(id);
  };

  const sheets = (
    <>
      <AddKeySheet
        open={adding !== null}
        initialKind={adding?.kind}
        onOpenChange={(open) => !open && setAdding(null)}
        orgName={access.orgName}
        settings={settings}
        templates={templates.data ?? []}
        existing={credentials}
        canManagePrices={access.canManagePrices}
        onCreated={() => {
          setAdding(null);
          list.reload();
        }}
      />
      <KeyDetailSheet
        orgId={orgId}
        credentialId={detailId}
        rotateOnOpen={rotateOnOpen}
        settings={settings}
        templates={templates.data ?? []}
        onClose={() => setDetailId(null)}
        onChanged={list.reload}
      />
    </>
  );

  if (empty && tab === "keys") {
    return (
      <div className="min-w-0 space-y-6">
        <PageHeader as="h1" title="Providers" description={DESCRIPTION} />
        <EmptyProviders settings={settings} templates={templates.data ?? []} onAdd={(kind) => setAdding({ kind })} />
        {sheets}
      </div>
    );
  }

  const actions =
    tab === "prices" ? (
      access.canManagePrices ? (
        <Button size="sm" onClick={() => setBulkOpen(true)} data-testid="byok-bulk-discount">
          <Tag aria-hidden /> Bulk discount
        </Button>
      ) : undefined
    ) : (
      <>
        <Button size="sm" variant="outline" asChild>
          <a href={BYOK_DOCS_HREF} target="_blank" rel="noopener noreferrer">Docs</a>
        </Button>
        <Button size="sm" onClick={() => setAdding({})} data-testid="byok-add-key">
          <Plus aria-hidden /> Add key
        </Button>
      </>
    );

  return (
    <div className="min-w-0 space-y-6" data-testid="byok-providers">
      <PageHeader as="h1" title="Providers" description={DESCRIPTION} actions={<div className="flex items-center gap-2">{actions}</div>} />
      <Tabs value={tab} onValueChange={(v) => onTab(v as ProvidersTab)} className="gap-6 [&>[data-slot=tabs-content]]:mt-0">
        <TabsList aria-label="Providers sections" className="h-auto w-fit max-w-full flex-wrap justify-start gap-1 p-1 [&_[data-slot=tabs-trigger]]:gap-1.5">
          <TabsTrigger value="keys"><KeyRound className="size-3.5" aria-hidden /> Keys</TabsTrigger>
          <TabsTrigger value="prices"><Tag className="size-3.5" aria-hidden /> Models &amp; prices</TabsTrigger>
          <TabsTrigger value="activity"><Activity className="size-3.5" aria-hidden /> Activity</TabsTrigger>
          <TabsTrigger value="routing"><GitBranch className="size-3.5" aria-hidden /> Routing</TabsTrigger>
        </TabsList>
        {list.error ? <ErrorBanner message={errorMessage(list.error, "Could not load your provider keys.")} onRetry={list.reload} /> : null}
        <TabsContent value="keys" className="space-y-6">
          <KeysTab
            data={list.data}
            loading={list.loading}
            onAdd={() => setAdding({})}
            onOpen={(id) => openDetail(id)}
            onRotate={(id) => openDetail(id, true)}
            onChanged={list.reload}
            onPrecedenceChanged={list.reload}
          />
        </TabsContent>
        <TabsContent value="prices" className="space-y-6">
          <PricesTab orgId={orgId} canManagePrices={access.canManagePrices} credentials={credentials} bulkOpen={bulkOpen} onBulkOpenChange={setBulkOpen} />
        </TabsContent>
        <TabsContent value="activity" className="space-y-6">
          <ActivityTab orgId={orgId} canViewUsage={access.canViewUsage} credentials={credentials} onOpenKey={(id) => openDetail(id)} />
        </TabsContent>
        <TabsContent value="routing" className="space-y-6">
          {settings ? <RoutingCard settings={settings} onChanged={list.reload} detailed /> : list.loading ? <p role="status" className="text-sm text-muted-foreground">Loading routing…</p> : null}
        </TabsContent>
      </Tabs>
      {sheets}
    </div>
  );
}
