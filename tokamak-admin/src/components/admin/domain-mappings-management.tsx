import { useEffect, useState } from "react";
import { ArrowRightLeft, Plus, Loader2, Trash2 } from "lucide-react";
import { Button } from "@tokamak/ui";
import { Input } from "@tokamak/ui";
import {
  AlertDialog,
  AlertDialogAction,
  AlertDialogCancel,
  AlertDialogContent,
  AlertDialogDescription,
  AlertDialogFooter,
  AlertDialogHeader,
  AlertDialogTitle,
} from "@tokamak/ui";
import { domainMappingService, type DomainMapping } from "@/services/admin-service";

export function DomainMappingsManagement() {
  const [mappings, setMappings] = useState<DomainMapping[]>([]);
  const [isLoading, setIsLoading] = useState(true);
  const [error, setError] = useState<string | null>(null);
  const [sourceDomain, setSourceDomain] = useState("");
  const [targetDomain, setTargetDomain] = useState("");
  const [creating, setCreating] = useState(false);
  const [createError, setCreateError] = useState<string | null>(null);
  const [deleteTarget, setDeleteTarget] = useState<DomainMapping | null>(null);

  useEffect(() => {
    async function fetchMappings() {
      setIsLoading(true);
      try {
        const data = await domainMappingService.listMappings();
        setMappings(data);
      } catch (err) {
        setError(err instanceof Error ? err.message : "Failed to load domain mappings");
      } finally {
        setIsLoading(false);
      }
    }
    fetchMappings();
  }, []);

  async function handleCreate() {
    if (!sourceDomain.trim() || !targetDomain.trim()) {
      setCreateError("Both source and target domains are required");
      return;
    }
    setCreating(true);
    setCreateError(null);
    try {
      const created = await domainMappingService.createMapping({
        source_domain: sourceDomain.trim().toLowerCase(),
        target_domain: targetDomain.trim().toLowerCase(),
      });
      setMappings((prev) => [...prev, created]);
      setSourceDomain("");
      setTargetDomain("");
    } catch (err) {
      setCreateError(err instanceof Error ? err.message : "Failed to create domain mapping");
    } finally {
      setCreating(false);
    }
  }

  async function handleDelete() {
    if (!deleteTarget) return;
    try {
      await domainMappingService.deleteMapping(deleteTarget.id);
      setMappings((prev) => prev.filter((m) => m.id !== deleteTarget.id));
    } catch (err) {
      setError(err instanceof Error ? err.message : "Failed to delete domain mapping");
    } finally {
      setDeleteTarget(null);
    }
  }

  return (
    <div>
      <div className="mb-4">
        <h2 className="text-xl font-semibold tracking-tight">Domain Mapping</h2>
        <p className="text-muted-foreground mt-1">
          Map email domains to equivalent domains for identity resolution during OAuth login.
          For example, mapping <code className="font-mono text-xs bg-muted px-1 py-0.5 rounded">corp.test</code> to{" "}
          <code className="font-mono text-xs bg-muted px-1 py-0.5 rounded">example.com</code> allows users
          with either domain to be linked to the same member profile.
        </p>
      </div>

      {/* Add new mapping */}
      <div className="rounded-lg border bg-card p-6 shadow-sm mb-6">
        <h3 className="text-base font-semibold mb-3">Add Domain Mapping</h3>
        <div className="flex gap-3 items-end flex-wrap">
          <div className="flex-1 min-w-[160px]">
            <label className="text-sm font-medium text-muted-foreground">Source Domain</label>
            <Input
              value={sourceDomain}
              onChange={(e) => { setSourceDomain(e.target.value); setCreateError(null); }}
              placeholder="corp.test"
              className="mt-1"
            />
          </div>
          <ArrowRightLeft className="w-4 h-4 text-muted-foreground mb-2.5 shrink-0" />
          <div className="flex-1 min-w-[160px]">
            <label className="text-sm font-medium text-muted-foreground">Target Domain</label>
            <Input
              value={targetDomain}
              onChange={(e) => { setTargetDomain(e.target.value); setCreateError(null); }}
              placeholder="example.com"
              className="mt-1"
            />
          </div>
          <Button onClick={handleCreate} disabled={creating} className="mb-0.5">
            {creating ? (
              <Loader2 className="h-4 w-4 animate-spin mr-2" />
            ) : (
              <Plus className="h-4 w-4 mr-2" />
            )}
            Add
          </Button>
        </div>
        {createError && (
          <p className="text-sm text-destructive mt-2">{createError}</p>
        )}
      </div>

      {/* Existing mappings */}
      <div className="rounded-lg border bg-card shadow-sm">
        <div className="p-4 border-b">
          <h3 className="text-base font-semibold">Current Mappings</h3>
        </div>
        {isLoading ? (
          <div className="flex items-center justify-center p-8">
            <Loader2 className="w-6 h-6 animate-spin text-primary" />
          </div>
        ) : error ? (
          <div className="p-4">
            <p className="text-sm text-destructive">{error}</p>
          </div>
        ) : mappings.length === 0 ? (
          <div className="p-8 text-center text-sm text-muted-foreground">
            No domain mappings configured. Add one above to get started.
          </div>
        ) : (
          <table className="w-full text-sm">
            <thead>
              <tr className="border-b bg-muted/50">
                <th className="text-left p-3 font-medium text-muted-foreground">Source Domain</th>
                <th className="text-left p-3 font-medium text-muted-foreground"></th>
                <th className="text-left p-3 font-medium text-muted-foreground">Target Domain</th>
                <th className="p-3"></th>
              </tr>
            </thead>
            <tbody>
              {mappings.map((m) => (
                <tr key={m.id} className="border-b last:border-0">
                  <td className="p-3 font-mono">{m.source_domain}</td>
                  <td className="p-3 text-muted-foreground">
                    <ArrowRightLeft className="w-3.5 h-3.5" />
                  </td>
                  <td className="p-3 font-mono">{m.target_domain}</td>
                  <td className="p-3 text-right">
                    <Button
                      variant="ghost"
                      size="sm"
                      onClick={() => setDeleteTarget(m)}
                      className="text-destructive hover:text-destructive"
                    >
                      <Trash2 className="h-4 w-4" />
                    </Button>
                  </td>
                </tr>
              ))}
            </tbody>
          </table>
        )}
      </div>

      <AlertDialog open={!!deleteTarget} onOpenChange={(open) => { if (!open) setDeleteTarget(null); }}>
        <AlertDialogContent>
          <AlertDialogHeader>
            <AlertDialogTitle>Delete Domain Mapping</AlertDialogTitle>
            <AlertDialogDescription>
              Are you sure you want to delete the mapping from{" "}
              <span className="font-mono font-semibold">{deleteTarget?.source_domain}</span> to{" "}
              <span className="font-mono font-semibold">{deleteTarget?.target_domain}</span>?
              This action cannot be undone.
            </AlertDialogDescription>
          </AlertDialogHeader>
          <AlertDialogFooter>
            <AlertDialogCancel>Cancel</AlertDialogCancel>
            <AlertDialogAction onClick={handleDelete} className="bg-destructive text-destructive-foreground hover:bg-destructive/90">
              Delete
            </AlertDialogAction>
          </AlertDialogFooter>
        </AlertDialogContent>
      </AlertDialog>
    </div>
  );
}
